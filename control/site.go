package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

const timestamp = "2006-01-02T15:04:05.000Z"
const appClient = "megamind-app"

var raw64 = base64.RawURLEncoding

type mailer interface {
	Send(to, subject, body string) error
}
type retiredKey struct {
	key     ed25519.PublicKey
	retired time.Time
}
type site struct {
	loginBusy                              *sync.Map // in-flight requests per browser challenge; no DB lock during mail delivery
	registrations                          *sync.Map // transient hub observations by slug
	events                                 *eventSink
	mailHookKey                            []byte
	db, readDB                             *sql.DB
	requestSlots, tokenSlots, webhookSlots chan struct{}
	tokenRate                              *tokenRate
	issuer                                 string
	key, syncKey                           ed25519.PrivateKey
	previous                               []retiredKey
	founders                               map[string]bool
	mail                                   mailer
	hub                                    *http.Client
	github                                 *githubApp
	wake                                   chan struct{}
	now                                    func() time.Time
}

func openSite(path string, s site) (*site, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // serialize writes (including owner checks) within the process
	if err = checkGitHubBindings(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if err = migrateRefreshSpentAt(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err = db.Exec(legacySchema); err != nil {
		db.Close()
		return nil, err
	}
	s.db = db
	s.registrations = new(sync.Map)
	s.loginBusy = new(sync.Map)
	s.readDB, err = sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(250)&_pragma=query_only(1)")
	if err != nil {
		db.Close()
		return nil, err
	}
	s.readDB.SetMaxOpenConns(4)
	s.readDB.SetMaxIdleConns(4)
	if err = s.readDB.Ping(); err != nil {
		s.close()
		return nil, err
	}
	s.requestSlots = make(chan struct{}, 24)
	s.tokenSlots = make(chan struct{}, 4)
	s.webhookSlots = make(chan struct{}, 8)
	s.tokenRate = &tokenRate{}
	if s.now == nil {
		s.now = time.Now
	}
	if s.hub == nil {
		s.hub = externalClient(nil, nil)
	}
	s.wake = make(chan struct{}, 1)
	return &s, nil
}

func (s *site) close() {
	s.readDB.Close()
	s.db.Close()
}

// A bounded fixed-window limiter. Sources consume a map entry only if the
// global budget admits them. ipOf trusts only the private frontend or TCP peer.
type tokenRate struct {
	mu      sync.Mutex
	minute  int64
	total   int
	sources map[string]int
}

func (b *tokenRate) allow(minute int64, source string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sources == nil || b.minute != minute {
		b.minute, b.total, b.sources = minute, 0, make(map[string]int)
	}
	if b.total >= 600 || b.sources[source] >= 120 {
		return false
	}
	b.total++
	b.sources[source]++
	return true
}

func admit(slots chan struct{}) func() {
	select {
	case slots <- struct{}{}:
		return func() { <-slots }
	default:
		fail(503, "temporarily_unavailable", "Server busy; try again shortly")
	}
	return nil
}

func (s *site) writeRequest(ctx context.Context, fn func(*sql.Tx)) {
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			if err, ok := p.(error); ok && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx.Err() != nil && errors.Is(err, sql.ErrTxDone))) {
				fail(503, "temporarily_unavailable", "Server busy; try again shortly")
			}
			panic(p)
		}
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	must(err)
	defer tx.Rollback()
	fn(tx)
	must(tx.Commit())
}

type queryer interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// A request either returns normally or aborts with an error. The transaction
// always rolls back on abort; only successful callbacks commit.
func (s *site) write(fn func(*sql.Tx)) {
	tx, err := s.db.Begin()
	must(err)
	defer tx.Rollback()
	fn(tx)
	must(tx.Commit())
}

// Related authorization checks and reads share one WAL snapshot without
// acquiring the single writer connection.
func (s *site) read(fn func(*sql.Tx)) {
	tx, err := s.readDB.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	must(err)
	defer tx.Rollback()
	fn(tx)
}

// checkGitHubBindings reports companies that share a GitHub org or
// installation. The schema's unique indexes on company_github cannot be built
// while such rows exist, so start-up stops with the names instead of a raw
// SQLite error. Rows are never changed here.
func checkGitHubBindings(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='company_github'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	var problems []string
	for _, c := range []struct{ column, label string }{{"org_id", "org"}, {"installation_id", "installation"}} {
		rs, err := db.Query(`SELECT ` + c.column + `, group_concat(org, ', '), group_concat(company, ', ') FROM (SELECT * FROM company_github ORDER BY company) GROUP BY ` + c.column + ` HAVING count(*) > 1 ORDER BY ` + c.column)
		if err != nil {
			return err
		}
		for rs.Next() {
			var id int64
			var orgs, companies string
			if err = rs.Scan(&id, &orgs, &companies); err != nil {
				rs.Close()
				return err
			}
			problems = append(problems, fmt.Sprintf("companies %s share GitHub %s %d (org %s)", companies, c.label, id, orgs))
		}
		err = rs.Err()
		rs.Close()
		if err != nil {
			return err
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("duplicate GitHub bindings: %s; disconnect GitHub from all but one of each group with the previous version before upgrading", strings.Join(problems, "; "))
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
func exec(q queryer, text string, args ...any) int64 {
	r, err := q.Exec(text, args...)
	must(err)
	n, err := r.RowsAffected()
	must(err)
	return n
}
func scan(row interface{ Scan(...any) error }, values ...any) bool {
	err := row.Scan(values...)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	must(err)
	return true
}
func rows(q queryer, visit func(*sql.Rows), text string, args ...any) {
	rs, err := q.Query(text, args...)
	must(err)
	defer rs.Close()
	for rs.Next() {
		visit(rs)
	}
	must(rs.Err())
}
func count(q queryer, text string, args ...any) (n int) { scan(q.QueryRow(text, args...), &n); return }
func (s *site) unix() int64                             { return s.now().Unix() }
func date(t int64) string                               { return time.Unix(t, 0).UTC().Format(timestamp) }
func secret(n int) string                               { return raw64.EncodeToString(randBytes(n)) }
func randBytes(n int) []byte                            { b := make([]byte, n); rand.Read(b); return b }
func accountID() string {
	return "acc_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(randBytes(13))[:20])
}
func hash(v string) string  { h := sha256.Sum256([]byte(v)); return hex.EncodeToString(h[:]) }
func jsonText(v any) string { b, err := json.Marshal(v); must(err); return string(b) }
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, jsonText(v)+"\n")
}
func decode(r *http.Request, v any) {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		fail(400, "invalid_request", "Invalid JSON body")
	}
}

type fault struct {
	status        int
	code, message string
}

func (f fault) Error() string               { return f.code + ": " + f.message }
func fail(status int, code, message string) { panic(fault{status, code, message}) }
func forbidden()                            { fail(403, "forbidden", "This operation is not allowed") }
func notFound()                             { fail(404, "not_found", "Not found") }
func oauthFail(w http.ResponseWriter, status int, code, message string) {
	respond(w, status, map[string]string{"error": code, "error_description": message})
}
func (s *site) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 250*time.Millisecond)
		defer cancel()
		var ok int
		if err := s.readDB.QueryRowContext(ctx, "SELECT 1 FROM sqlite_schema LIMIT 1").Scan(&ok); err != nil {
			fail(503, "temporarily_unavailable", "Database unavailable")
		}
		respond(w, 200, map[string]string{"status": "ok"})
	})
	mmReleaseRoutes(mux)
	appReleaseRoutes(mux)
	s.downloadRoutes(mux)
	s.setupRoutes(mux)
	if len(s.mailHookKey) > 0 {
		mux.HandleFunc("POST /webhooks/resend", s.receiveMailEvent)
	}
	s.identityRoutes(mux)
	s.directoryRoutes(mux)
	s.personalRoutes(mux)
	s.webRoutes(mux)
	s.syncRoutes(mux)
	s.legacyRoutes(mux)
	if s.github != nil {
		s.githubRoutes(mux)
	}
	cop := http.NewCrossOriginProtection()
	return cop.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		// mm 0.4+ sends Megamind-Mm-Version and updates itself at once
		// when its version is below this (node/cmd/mm/update.go).
		if min := env("MM_MIN_VERSION", ""); mmVersion.MatchString(min) {
			w.Header().Set("Megamind-Min-Mm", min)
		}
		limit := int64(32 << 10)
		if s.github != nil && r.Method == http.MethodPost && r.URL.Path == "/github/webhook" {
			limit = 4 << 20
		}
		if r.Method == http.MethodPost && personalPath(r.URL.Path) && strings.HasSuffix(r.URL.Path, "/result") {
			limit = personalMaxResult + 64<<10
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		defer func() {
			if p := recover(); p != nil {
				if f, ok := p.(fault); ok {
					if s.webError(w, r, f) {
						return
					}
					if r.URL.Path == "/token" {
						oauthFail(w, f.status, f.code, f.message)
					} else {
						respond(w, f.status, map[string]string{"error": f.code, "message": f.message})
					}
					return
				}
				log.Printf("request failed: %v", p)
				respond(w, 500, map[string]string{"error": "internal_error", "message": "Internal server error"})
			}
		}()
		// Personal routes may wait; they take a request slot only around their
		// own database work.
		if (r.URL.Path != "/health" || (r.Method != "GET" && r.Method != "HEAD")) && !personalPath(r.URL.Path) {
			defer admit(s.requestSlots)()
		}
		if badMMReleasePath(r.URL.Path) || badAppReleasePath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		// The browser gets a way back; leave API and installer errors alone.
		if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
			if _, pattern := mux.Handler(r); pattern == "" {
				htmlHeaders(w)
				w.WriteHeader(http.StatusNotFound)
				render(w, "missing", nil)
				return
			}
		}
		mux.ServeHTTP(w, r)
	}))
}

func siteOrigin(v string) (*url.URL, error) {
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(v, "#") || u.String() != v {
		return nil, fmt.Errorf("expected a bare HTTPS origin")
	}
	return u, nil
}

// migrateRefreshSpentAt adds refresh_tokens.spent_at (rotation time, used by
// the lost-response grace window) to databases created before it existed.
func migrateRefreshSpentAt(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('refresh_tokens') WHERE name='spent_at'`).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := db.Exec(`ALTER TABLE refresh_tokens ADD COLUMN spent_at INTEGER NOT NULL DEFAULT 0`)
	return err
}
