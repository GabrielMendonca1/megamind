// Package megamind is one company of a Megamind server: its messages,
// sessions, projects, computers and MCP endpoint, in a database file of its
// own. The server (internal/account) holds the accounts and memberships, opens
// a Company for each company and calls it directly.
package megamind

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

// Settings is what the server tells a company about itself.
type Settings struct {
	Slug, Name string
	// URL is the public address of the server, without a path.
	URL string
	// GitHub is the company's connected GitHub organization; nil for none.
	GitHub GitHub
	// Machines are the ones members operate through the server's connector.
	Machines []Machine
}

// Machine is a machine of the company; its ID is <company>:<name>.
type Machine struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Company is one open company. Its routes are under /api/<slug>.
type Company struct {
	app      core.App
	handler  http.Handler
	use      sync.RWMutex // held for reading by each request
	events   *omniEvents
	devices  *omniDevices
	projects *companyProjects
}

// companyState is what the code of one company shares in memory. It lives in
// the app's store, which transactions share with their app.
type companyState struct {
	Settings
	ctx         context.Context // until the company closes
	stop        context.CancelFunc
	workMu      sync.Mutex // guards starting work against Close
	work        sync.WaitGroup
	wakeMu      sync.Mutex
	wake        chan struct{} // closed and replaced on every event
	downMu      sync.Mutex
	down        map[string]string // sessions the sweep marked stalled or lost
	orgSync     atomic.Bool
	contextPass atomic.Bool
	aliases     omniAliasHits
}

const companyKey = "megamind.company"

func stateOf(app core.App) *companyState {
	return app.Store().Get(companyKey).(*companyState)
}

func newState(settings Settings) *companyState {
	s := &companyState{Settings: settings, wake: make(chan struct{}), down: map[string]string{}}
	s.ctx, s.stop = context.WithCancel(context.Background())
	return s
}

// begin admits work that uses the database outside a request; Close waits for
// its end. It is false once the company is closing.
func (s *companyState) begin() (end func(), ok bool) {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.ctx.Err() != nil {
		return nil, false
	}
	s.work.Add(1)
	return s.work.Done, true
}

// background runs fn in a goroutine while the company is open.
func background(app core.App, fn func(ctx context.Context)) {
	s := stateOf(app)
	if end, ok := s.begin(); ok {
		go func() { defer end(); fn(s.ctx) }()
	}
}

// every runs fn on a cron schedule.
func every(app core.App, id, schedule string, fn func()) {
	app.Cron().MustAdd(id, schedule, func() {
		if end, ok := stateOf(app).begin(); ok {
			defer end()
			fn()
		}
	})
}

// openDB bootstraps and migrates the database without routes or background
// work. Admin and Smoke can run beside the server.
func openDB(dir string, settings Settings) (core.App, error) {
	app := core.NewBaseApp(core.BaseAppConfig{DataDir: dir, DBConnect: connect})
	app.Store().Set(companyKey, newState(settings))
	err := app.Bootstrap()
	if err == nil {
		err = app.RunAllMigrations()
	}
	if err != nil {
		discardApp(app)
		return nil, err
	}
	return app, nil
}

func discardApp(app core.App) {
	s := stateOf(app)
	s.stop()
	s.work.Wait()
	_ = app.ResetBootstrapState()
}

// connect is PocketBase's own, except that a transaction takes the write lock
// when it begins. Another process may write to the same file (megamind admin):
// one that reads first and writes later would fail with "database is locked"
// (SQLITE_BUSY_SNAPSHOT) instead of waiting for its turn.
func connect(path string) (*dbx.DB, error) {
	return dbx.Open("sqlite", path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=journal_size_limit(200000000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-32000)&_txlock=immediate")
}

// Open opens the company stored in dir, creating or migrating its database.
func Open(dir string, settings Settings) (*Company, error) {
	app, err := openDB(dir, settings)
	if err != nil {
		return nil, err
	}
	c := &Company{app: app}
	if err := c.start(); err != nil {
		discardApp(app)
		return nil, err
	}
	return c, nil
}

func (c *Company) start() error {
	// Only the company's own routes: PocketBase's API and admin are not served.
	r := router.NewRouter(func(w http.ResponseWriter, r *http.Request) (*core.RequestEvent, router.EventCleanupFunc) {
		e := &core.RequestEvent{App: c.app}
		e.Response, e.Request = w, r
		return e, nil
	})
	c.registerRoutes(&core.ServeEvent{App: c.app, Router: r})
	directoryBackfillHandles(c.app)
	var err error
	if c.handler, err = r.BuildMux(); err != nil {
		return err
	}
	c.app.Cron().Start()
	return nil
}

// enter admits a request or a direct call; Close ends its context and waits for
// leave.
func (c *Company) enter(ctx context.Context) (_ context.Context, leave func(), ok bool) {
	c.use.RLock()
	open := stateOf(c.app).ctx
	if open.Err() != nil {
		c.use.RUnlock()
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(open, cancel)
	return ctx, func() { stop(); cancel(); c.use.RUnlock() }, true
}

func (c *Company) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, leave, ok := c.enter(r.Context())
	if !ok {
		http.Error(w, "company closed", http.StatusServiceUnavailable)
		return
	}
	defer leave()
	c.handler.ServeHTTP(w, r.WithContext(ctx))
}

// Close ends the requests and the work in progress and closes the database.
func (c *Company) Close() error {
	s := stateOf(c.app)
	s.workMu.Lock()
	s.stop()
	s.workMu.Unlock()
	c.events.disable()
	c.use.Lock()
	defer c.use.Unlock()
	c.app.Cron().Stop()
	s.work.Wait()
	return c.app.OnTerminate().Trigger(&core.TerminateEvent{App: c.app}, func(*core.TerminateEvent) error {
		return c.app.ResetBootstrapState()
	})
}

// GitHubChanged reads the repositories of the connected organization again.
func (c *Company) GitHubChanged() { c.projects.queueSync(c.app) }

// Browser is the signed-in browser of a request, set by the server.
type Browser struct {
	Account string
	// Valid reports whether that browser session still exists. Writes ask
	// again inside their transaction.
	Valid func() bool
}

type browserKey struct{}

func WithBrowser(ctx context.Context, b Browser) context.Context {
	return context.WithValue(ctx, browserKey{}, b)
}

// omniBrowserUser is the member behind the browser session of the request. A
// request with a bearer never falls back to the session.
func omniBrowserUser(e *core.RequestEvent) (*core.Record, *omniFailure) {
	b, ok := e.Request.Context().Value(browserKey{}).(Browser)
	if !ok || e.Request.Header.Get("Authorization") != "" {
		return nil, omniFail("unauthenticated")
	}
	member, err := memberFind(e.App, "account", b.Account)
	if err != nil {
		return nil, omniFail("not_a_member")
	}
	return omniCurrentUser(e.App, member.GetString("user"))
}

// checkBrowserWrite repeats the authorization of a browser inside a write.
func checkBrowserWrite(e *core.RequestEvent, tx core.App, user *core.Record) *omniFailure {
	b, ok := e.Request.Context().Value(browserKey{}).(Browser)
	if !ok || !b.Valid() {
		return omniFail("unauthenticated")
	}
	return memberCheck(tx, user.Id)
}

// Failure is an error with a code of the HTTP contract.
type Failure = omniFailure

// Status is the HTTP status of the failure.
func (f *omniFailure) Status() int {
	if status := omniStatuses[f.Code]; status != 0 {
		return status
	}
	return http.StatusServiceUnavailable
}

// GitHub is the company's connection to a GitHub organization.
type GitHub interface {
	// Connection is the connected organization, if any.
	Connection() (GitHubConnection, bool)
	// Token is an installation token and its expiry.
	Token(context.Context) (string, time.Time, error)
}

type GitHubConnection struct {
	Org                 string
	OrgID, Installation int64
	// Rev changes with every connect and disconnect.
	Rev int64
}
