package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"megamind/node/internal/remote"
)

var (
	ErrSessionInput    = errors.New("invalid session request")
	ErrSessionNotFound = errors.New("session not found")
	ErrSessionCapacity = errors.New("local session or inbox capacity reached")
	ErrLocalSecret     = errors.New("remove the credential from the text")
	ErrTargetBusy      = errors.New("target did not return a transcript")
	// ErrNotYourSession refuses a steer, a stop, a transcript read or an
	// ended-session send aimed at a session of another account (sameOwner).
	ErrNotYourSession = errors.New("that session belongs to another account on this computer")
)

// sameOwner reports whether two local sessions have the same owner: both are
// bound to the same account (two sessions with no account count as the
// same). A session binds to the active account when it opens and keeps it.
func sameOwner(a, b *localSessionState) bool { return a.account == b.account }

const maxLocalSessions = 256

type SessionOpen struct {
	ID          string  `json:"session_id"`
	Harness     string  `json:"harness"`
	Cwd         string  `json:"cwd"`
	PID         int     `json:"pid"`
	Label       string  `json:"label,omitempty"`
	Origin      string  `json:"origin_session_id,omitempty"`
	Command     string  `json:"open_command_id,omitempty"`
	HubPresence *string `json:"hub_presence,omitempty"`
	// Space is the launch hint "<company>:<space_id>" (MEGAMIND_SPACE). It
	// never fails the registration; see SessionOpened.Space.
	Space string `json:"space,omitempty"`
	// Terminal is the client's HC_TERMINAL_ID, a hint mm checks against the
	// Desk before trusting it.
	Terminal string `json:"terminal,omitempty"`
	// Results: the client sends POST /v1/sessions/{id}/result when its Agent
	// stops working, so mm does not guess it from the heartbeat.
	Results bool `json:"results,omitempty"`
}

type ContextText struct {
	Hash string `json:"hash"`
	Text string `json:"text"`
}

type SessionHubState struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

type SessionOpened struct {
	Hub     SessionHubState `json:"hub"`
	ID      string          `json:"session_id"`
	Company string          `json:"company,omitempty"`
	Project string          `json:"project_id,omitempty"`
	Context struct {
		Static ContextText `json:"static"`
	} `json:"context"`
	// Space is present when the open carried a space hint.
	Space *SessionSpace `json:"space,omitempty"`
}

type SessionHeartbeat struct {
	Busy      *bool      `json:"busy"`
	Note      string     `json:"note,omitempty"`
	LastInput *time.Time `json:"last_input_at,omitempty"`
}

type LocalSession struct {
	ID       string    `json:"session_id"`
	Harness  string    `json:"harness"`
	Label    string    `json:"label"`
	Cwd      string    `json:"cwd"`
	Project  string    `json:"project_id,omitempty"`
	Branch   string    `json:"branch,omitempty"`
	Busy     bool      `json:"busy"`
	State    string    `json:"state"`
	Note     string    `json:"note,omitempty"`
	LastSeen time.Time `json:"last_seen"`
	// Lineage and life cycle (session_lineage.go).
	Origin      string     `json:"origin_session_id,omitempty"`
	Command     string     `json:"open_command_id,omitempty"`
	OpenedBy    string     `json:"opened_by"`  // person, session or hub
	Visibility  string     `json:"visibility"` // desktop, background or other
	Terminal    string     `json:"terminal,omitempty"`
	Activity    string     `json:"activity"` // working, idle or done
	IdleSince   *time.Time `json:"idle_since,omitempty"`
	AutoCloseAt *time.Time `json:"auto_close_at,omitempty"`
	Kept        bool       `json:"kept,omitempty"`
	Depth       int        `json:"depth"`
	// OtherAccount marks, in a list read for a session (from_session_id),
	// a session bound to another account than that session's.
	OtherAccount bool `json:"other_account,omitempty"`
}

type sessionCredential struct {
	device *Device
	hash   string
}

type localSessionState struct {
	credentials map[string]sessionCredential
	// op orders hello/heartbeat/bye without holding the inbox/store lock over network I/O.
	op                        sync.Mutex
	ready                     chan struct{}
	in                        SessionOpen
	account, company, project string
	birth                     time.Time
	opening                   time.Time
	inboxBirth                time.Time
	opened                    SessionOpened
	handoff                   string // guarded by the store lock
	handoffHashes             []string
	view                      LocalSession
	git                       sessionGit
	lastInput                 *time.Time
	hubs                      map[string]sessionHubRegistration // guarded by op
	personalHubs              map[string]bool                   // hubs a personal session called; guarded by op
	space                     SessionSpace                      // guarded by op
	changed                   chan struct{}
	inbox                     []LocalInboxItem
	cursorKey                 string
	nextItem, issued, acked   uint64
	waiting                   int
	transcript                []TranscriptTurn
	// settling: the client said its turn ended and mm waits for the turn's
	// text before it shows that. textSince: a snapshot came since the turn
	// began. settle numbers the waits, so an old timer ends no later turn.
	settling, textSince bool
	settle              uint64
	received            []receivedTurn // what mm delivered to it (transcript_merge.go)
	// Life cycle, guarded by the store lock (session_lineage.go).
	terminal                  string
	background, kept          bool
	everBusy, orphan, closing bool
	idleSince, deskChecked    time.Time
	gone                      string // why it ends, for its task (session_results.go)
	unbound                   bool   // mm let it go; its process still runs
	// Who opened it, for a session that names no opener (session_opener.go).
	openerChecked bool
	opener        shellOpener
}

func (s *localSessionState) knownBirth() time.Time {
	if !s.birth.IsZero() {
		return s.birth
	}
	return s.inboxBirth
}

type sessionStore struct {
	waiting        int
	mu             sync.Mutex
	all            map[string]*localSessionState
	company        map[sessionCompanyKey]sessionCompanyBlock
	launches       map[string]sessionLaunch
	onboardMissing map[string]map[string]map[string]bool
	transcripts    map[string]*localTranscript
	ended          map[string]endedLocalSession // see local_heir.go
	tasks          map[string]pendingTask
	started        map[string]*startedTask // see session_results.go
	deskLaunches   map[string]string       // command id -> Desk terminal
	closed         []ClosedSession
}

func (e *Engine) findSession(ctx context.Context, id string) (*localSessionState, error) {
	e.sessions.mu.Lock()
	s := e.sessions.all[id]
	e.sessions.mu.Unlock()
	if s == nil {
		return nil, ErrSessionNotFound
	}
	select {
	case <-s.ready:
		return s, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *Engine) OpenSession(ctx context.Context, in SessionOpen) (SessionOpened, error) {
	// Resolve the folder before taking e.op: a folder the OS holds (a macOS
	// privacy prompt for ~/Documents after an upgrade, a stalled mount) must
	// not stop every other session from opening.
	canonical, canonicalErr := e.boundedCanonicalFolder(ctx, in.Cwd)
	e.op.Lock()
	defer e.op.Unlock()
	if in.HubPresence != nil && *in.HubPresence != "mm" && *in.HubPresence != "self" {
		return SessionOpened{}, ErrSessionInput
	}
	in.ID = strings.ToLower(in.ID)
	in.Origin = strings.ToLower(in.Origin)
	if !originSessionID.MatchString(in.ID) || (in.Origin != "" && !originSessionID.MatchString(in.Origin)) || in.PID < 1 || in.PID > math.MaxInt32 || !plainSessionField(in.Cwd, 4096) || !plainSessionField(in.Label, 80) || !plainSessionField(in.Command, 128) {
		return SessionOpened{}, ErrSessionInput
	}
	switch in.Harness {
	case "pi", "claude-code", "codex", "gemini", "antigravity", "muse":
	default:
		return SessionOpened{}, ErrSessionInput
	}
	if !deskAddress.MatchString(in.Terminal) {
		in.Terminal = "" // only a hint
	}
	e.sessions.mu.Lock()
	existing := e.sessions.all[in.ID]
	e.sessions.mu.Unlock()
	if existing != nil {
		return awaitOpen(ctx, existing)
	}
	if canonicalErr != nil {
		return SessionOpened{}, ErrSessionInput
	}
	cwd := canonical
	in.Cwd = cwd
	in.Label = strings.TrimSpace(in.Label)
	birthCtx, birthCancel := context.WithTimeout(ctx, time.Second)
	birth, birthErr := e.sessionProcessBirth(birthCtx, in.PID)
	if birthErr != nil {
		birth = time.Time{}
	}
	birthCancel()
	account, company, project, snapshot := e.sessionRouting(cwd)
	if in.Label == "" {
		in.Label = defaultSessionLabel(in.Harness, project, cwd)
	}
	credentials := make(map[string]sessionCredential, len(snapshot))
	for _, m := range snapshot {
		if lease, err := e.OpenHubProxy(ctx, account, m.slug); err == nil {
			credentials[m.slug] = sessionCredential{lease.dev, remote.CredentialHash(lease.bearer)}
			lease.Close()
		}
	}
	e.sessions.mu.Lock()
	inherited := e.inheritedLaunchLocked(in, birth)
	e.sessions.mu.Unlock()
	if inherited {
		in.Command, in.Origin = "", ""
	}
	s := &localSessionState{credentials: credentials, birth: birth, opening: e.opt.Now(), account: account, company: company, project: project, ready: make(chan struct{}), in: in, changed: make(chan struct{})}
	s.space = e.sessionSpaceFor(in.Space, account, company)
	s.idleSince = s.opening
	if in.Command != "" && !birth.IsZero() {
		if owner, ok := e.opt.Launcher.(launchOwner); ok {
			s.background = e.ownsProcess(ctx, owner, in.PID, birth)
		}
	}
	if s.space.State == spaceRejected {
		e.logf("mm: session %s space hint refused: %s", in.ID, s.space.Reason)
	}
	s.op.Lock()
	defer s.op.Unlock()
	e.sessions.mu.Lock()
	if existing = e.sessions.all[in.ID]; existing != nil {
		e.sessions.mu.Unlock()
		return awaitOpen(ctx, existing)
	}
	if len(e.sessions.all) >= maxLocalSessions {
		e.sessions.mu.Unlock()
		return SessionOpened{}, ErrSessionCapacity
	}
	if e.sessions.all == nil {
		e.sessions.all = make(map[string]*localSessionState)
	}
	if err := e.loadLocalInbox(s, birthErr); err != nil {
		e.sessions.mu.Unlock()
		return SessionOpened{}, err
	}
	e.sessions.all[in.ID] = s
	if address := e.sessions.deskLaunches[in.Command]; address != "" && in.Command != "" {
		s.terminal, s.background = address, false
	}
	e.sessions.mu.Unlock()

	// Once accepted, finish the bounded initialization even if the caller retries.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	defer close(s.ready)

	s.git = e.readSessionGit(ctx, cwd)
	s.view = LocalSession{ID: in.ID, Harness: in.Harness, Label: in.Label, Cwd: cwd, Project: s.project, Branch: s.git.branch, State: "idle", LastSeen: e.opt.Now().UTC()}
	s.opened = SessionOpened{ID: in.ID, Company: s.company, Project: s.project}
	if in.Space != "" {
		s.opened.Space = &SessionSpace{}
	}
	s.opened.Context.Static = e.buildStaticContext(ctx, s, snapshot)
	s.handoff = e.takeSessionLaunch(s)
	if s.handoff == "" && in.Command != "" {
		s.handoff = "Open command " + in.Command
		if in.Origin != "" {
			s.handoff += " from session " + in.Origin
		}
	}
	// The opener's title names the session before its first hello.
	e.sessions.mu.Lock()
	e.refreshLineageLocked(s)
	e.takeTaskLocked(s)
	e.bindTasksLocked(s)
	e.sessions.mu.Unlock()
	e.refreshSessionHubs(ctx, s, false)
	s.syncOpenedSpace()
	if s.terminal == "" {
		// Not tracked in e.bg: it only reads the Desk, host records and the
		// process table, and must not hold up a daemon shutdown.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			<-s.ready
			e.classifySessions(ctx, true)
			if s.in.Command != "" {
				select { // a headless host publishes its record just after start
				case <-time.After(3 * time.Second):
					e.classifySessions(ctx, true)
				case <-ctx.Done():
				}
			}
		}()
	}
	return s.opened, nil
}

// syncOpenedSpace mirrors the current Space state into the open response.
// The caller holds s.op.
func (s *localSessionState) syncOpenedSpace() {
	if s.opened.Space != nil {
		space := s.space
		s.opened.Space = &space
	}
}

func awaitOpen(ctx context.Context, s *localSessionState) (SessionOpened, error) {
	select {
	case <-s.ready:
		s.op.Lock()
		defer s.op.Unlock()
		return s.opened, nil
	case <-ctx.Done():
		return SessionOpened{}, ctx.Err()
	}
}

func plainSessionField(s string, max int) bool {
	if utf8.RuneCountInString(s) > max {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf) }) < 0
}

type SessionIdentity struct {
	Hub     SessionHubState            `json:"hub"`
	Hubs    map[string]SessionHubState `json:"hubs"`
	ID      string                     `json:"session_id"`
	Company string                     `json:"company,omitempty"`
	Project string                     `json:"project_id,omitempty"`
	Space   SessionSpace               `json:"space"`
}

func (e *Engine) SessionIdentity(ctx context.Context, id string) (SessionIdentity, error) {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return SessionIdentity{}, err
	}
	s.op.Lock()
	defer s.op.Unlock()
	states := make(map[string]SessionHubState, len(s.hubs))
	for slug, registration := range s.hubs {
		states[slug] = registration.state
	}
	return SessionIdentity{Hub: s.opened.Hub, Hubs: states, ID: s.in.ID, Company: s.company, Project: s.project, Space: s.space}, nil
}

func (e *Engine) HeartbeatSession(ctx context.Context, id string, h SessionHeartbeat) error {
	if h.Busy == nil || !plainSessionField(h.Note, 120) {
		return ErrSessionInput
	}
	s, err := e.findSession(ctx, id)
	if err != nil {
		return err
	}
	s.op.Lock()
	defer s.op.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	git := e.readSessionGit(ctx, s.in.Cwd)
	e.sessions.mu.Lock()
	if e.sessions.all[id] != s {
		e.sessions.mu.Unlock()
		return ErrSessionNotFound
	}
	s.git = git
	s.view.Branch = git.branch
	s.view.LastSeen = e.opt.Now().UTC()
	// A personal session that starts or ends a turn is reported now, not at
	// the next periodic report: MCP Events wake subscribers on turn ends.
	busy := *h.Busy
	if busy {
		if !s.view.Busy || s.settling {
			s.textSince = false
			e.resumeTasksLocked(s.in.ID)
		}
		s.settling = false
	} else if s.view.Busy && (s.settling || e.waitForText(s)) {
		busy = true
	}
	personalTurn := s.company == "" && s.view.Busy != busy
	s.view.Busy = busy
	s.view.State = "idle"
	if s.view.Busy {
		s.view.State = "busy"
	}
	s.view.Note = h.Note
	e.noteBusyLocked(s, s.view.Busy)
	e.refreshLineageLocked(s)
	if h.LastInput != nil {
		s.lastInput = h.LastInput
	}
	e.sessions.mu.Unlock()
	if personalTurn {
		e.personalChanged()
	}
	e.refreshSessionHubs(ctx, s, false)
	s.syncOpenedSpace()
	return nil
}

// waitForText holds the end of a turn until its text is here: Pi's Agent says
// it is idle and publishes the transcript after that, and a reader told of the
// end in between finds no answer. Bounded by Options.TurnTextWait, because an
// unchanged transcript is not sent again. Store lock held.
func (e *Engine) waitForText(s *localSessionState) bool {
	if e.opt.TurnTextWait <= 0 || s.in.Harness != "pi" || s.textSince {
		return false
	}
	s.settling = true
	s.settle++
	wait := s.settle
	time.AfterFunc(e.opt.TurnTextWait, func() {
		e.sessions.mu.Lock()
		defer e.sessions.mu.Unlock()
		if s.settling && s.settle == wait && e.sessions.all[s.in.ID] == s {
			e.finishTurn(s)
		}
	})
	return true
}

// finishTurn shows the end of a turn waitForText held. Store lock held.
func (e *Engine) finishTurn(s *localSessionState) {
	s.settling = false
	s.view.Busy, s.view.State = false, "idle"
	e.noteBusyLocked(s, false)
	e.refreshLineageLocked(s)
	if s.company == "" {
		e.personalChanged()
		return
	}
	// The company's server learns it now, not at the next heartbeat.
	e.bg.Add(1)
	go func() {
		defer e.bg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		s.op.Lock()
		defer s.op.Unlock()
		e.sessions.mu.Lock()
		live := e.sessions.all[s.in.ID] == s
		e.sessions.mu.Unlock()
		if live {
			e.refreshSessionHubs(ctx, s, false)
		}
	}()
}

func (e *Engine) CloseSession(ctx context.Context, id string) error {
	s, err := e.findSession(ctx, id)
	if errors.Is(err, ErrSessionNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	e.removeSession(ctx, s)
	return nil
}

func (e *Engine) removeSession(ctx context.Context, s *localSessionState) {
	s.op.Lock()
	defer s.op.Unlock()
	e.sessions.mu.Lock()
	if e.sessions.all[s.in.ID] != s {
		e.sessions.mu.Unlock()
		return
	}
	// Keep the binding reserved until bye completes: a new hello for the same
	// UUID must not be closed by an old bye.
	e.sessions.mu.Unlock()
	e.refreshSessionHubs(ctx, s, true)
	e.personalBye(ctx, s)
	e.sessions.mu.Lock()
	if err := e.deleteLocalInbox(s.in.ID); err != nil {
		e.logf("mm: local inbox cleanup: %v", err)
	}
	e.recordEndedLocked(s)
	e.logf("mm: session %s ended (%s)", s.in.ID, s.view.Label)
	if s.company == "" {
		defer e.personalChanged()
	}
	delete(e.sessions.all, s.in.ID)
	e.loseTasksLocked(s)
	e.markOrphansLocked(s.in.ID)
	close(s.changed)
	for _, req := range e.sessions.transcripts {
		if req.target == s || req.from == s {
			e.finishTranscriptLocked(req, transcriptResult{err: ErrTargetBusy})
		}
	}
	e.sessions.mu.Unlock()
}

func (e *Engine) sessionProcessBirth(ctx context.Context, pid int) (time.Time, error) {
	if e.opt.SessionProcessBirth != nil {
		return e.opt.SessionProcessBirth(ctx, pid)
	}
	p, err := lookupProcess(ctx, pid)
	return p.birth, err
}

// op is held by the caller so no open can race account or device replacement.
func (e *Engine) closeBoundSessions(ctx context.Context, match func(*localSessionState) bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	var workers sync.WaitGroup
	slots := make(chan struct{}, 16)
	for _, s := range e.readySessions() {
		if !match(s) {
			continue
		}
		slots <- struct{}{}
		e.sessions.mu.Lock()
		s.unbound = true
		e.sessions.mu.Unlock()
		workers.Go(func() { defer func() { <-slots }(); e.removeSession(ctx, s) })
	}
	workers.Wait()
}

// Sweep only on confirmed death or PID reuse, not on a transient lookup failure.
func (e *Engine) runSessionSweep(ctx context.Context) {
	timer := time.NewTicker(2 * time.Second)
	defer timer.Stop()
	for tick := 0; ; tick++ {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if tick%15 == 0 {
			e.classifySessions(ctx, false)
			e.refreshKept(ctx)
		}
		e.sweepChildren(ctx)
		e.sweepResults()
		e.bg.Go(func() { e.sweepTeams(ctx) }) // one at a time; it may wait for Git
		e.bg.Go(func() { e.sendTeamActs(ctx) })
		if e.sendingResults.CompareAndSwap(false, true) {
			e.bg.Add(1)
			go func() {
				defer e.bg.Done()
				defer e.sendingResults.Store(false)
				e.sendTaskResults(ctx)
			}()
		}
		type processCheck struct {
			birth time.Time
			err   error
		}
		checked := map[int]processCheck{}
		for _, s := range e.readySessions() {
			result, found := checked[s.in.PID]
			if !found {
				check, cancel := context.WithTimeout(ctx, time.Second)
				result.birth, result.err = e.sessionProcessBirth(check, s.in.PID)
				cancel()
				checked[s.in.PID] = result
			}
			birth := s.knownBirth()
			if errors.Is(result.err, os.ErrProcessDone) || (result.err == nil && !birth.IsZero() && !result.birth.IsZero() && !birth.Equal(result.birth)) {
				e.sessions.mu.Lock()
				s.gone = endedCrashed
				e.sessions.mu.Unlock()
				e.removeSession(ctx, s)
			}
		}
	}
}

func (e *Engine) readySessions() []*localSessionState {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	out := make([]*localSessionState, 0, len(e.sessions.all))
	for _, s := range e.sessions.all {
		select {
		case <-s.ready:
			out = append(out, s)
		default:
		}
	}
	return out
}

func (e *Engine) LocalSessions() []LocalSession { return e.localSessionsFor(nil) }

// localSessionsFor lists the sessions; with a viewer, those of another
// account are marked OtherAccount.
func (e *Engine) localSessionsFor(viewer *localSessionState) []LocalSession {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	out := make([]LocalSession, 0, len(e.sessions.all))
	for _, s := range e.sessions.all {
		select {
		case <-s.ready:
			e.refreshLineageLocked(s)
			view := s.view
			view.OtherAccount = viewer != nil && !sameOwner(viewer, s)
			out = append(out, view)
		default:
		}
	}
	return sortChildrenAfterParents(out)
}

// byeCredential returns the credential a session was bound to for slug, for
// its bye. It never switches a session to a new bearer.
func (e *Engine) byeCredential(s *localSessionState, slug string) (deviceCred, bool) {
	generation, ok := s.credentials[slug]
	if !ok {
		return deviceCred{}, false
	}
	cred, err := e.byeDevice(slug)
	if err != nil || !generation.matches(s.account, cred) {
		return deviceCred{}, false
	}
	return cred, true
}

// sessionLease leases the credential a session was bound to for slug. It
// never switches a session to a new bearer.
func (e *Engine) sessionLease(ctx context.Context, s *localSessionState, slug string) (*HubProxy, bool) {
	generation, ok := s.credentials[slug]
	if !ok {
		return nil, false
	}
	lease, err := e.OpenHubProxy(ctx, s.account, slug)
	if err != nil {
		return nil, false
	}
	if !generation.matches(s.account, lease.credential()) {
		lease.Close()
		return nil, false
	}
	return lease, true
}

// matches reports whether cred is the credential generation the session
// was bound to.
func (g sessionCredential) matches(account string, cred deviceCred) bool {
	return cred.account == account && cred.dev == g.device && remote.CredentialHash(cred.bearer) == g.hash
}

type sessionHubRegistration struct {
	state              SessionHubState
	registered         bool
	possiblyRegistered bool // the hub may have committed a hello whose response was lost
}

func (r sessionHubRegistration) needsBye() bool {
	return r.registered || r.possiblyRegistered
}

func helloOutcomeUncertain(err error) bool {
	var toolErr *remote.ToolError
	if errors.As(err, &toolErr) {
		switch toolErr.Code {
		case "upstream_unavailable", "invalid_hub_response":
			return true
		case "rpc_error":
			return len(toolErr.RPCError) == 0
		default:
			return false
		}
	}
	if status := remote.HTTPStatus(err); status != 0 {
		return status >= 500 || status == http.StatusRequestTimeout || status == 499
	}
	// Transport failure, cancellation, or an unreadable response cannot prove
	// that the hub did not commit.
	return true
}

func (s *localSessionState) selfPresence() bool {
	return s.in.HubPresence != nil && *s.in.HubPresence == "self"
}

func (s *localSessionState) usesHub(slug string) bool {
	s.op.Lock()
	defer s.op.Unlock()
	return s.company == slug || s.hubs[slug].needsBye() || s.personalHubs[slug]
}

func (s *localSessionState) recordHello(slug string, err error) {
	if s.hubs == nil {
		s.hubs = map[string]sessionHubRegistration{}
	}
	reg := s.hubs[slug]
	if err != nil {
		reg.possiblyRegistered = reg.possiblyRegistered || helloOutcomeUncertain(err)
		var toolErr *remote.ToolError
		code := "hub_unavailable"
		if errors.As(err, &toolErr) && plainSessionField(toolErr.Code, 64) && !localSecret(toolErr.Code) {
			code = toolErr.Code
		}
		reg.state = SessionHubState{State: "failed", Error: code}
	} else {
		reg.registered = true
		reg.possiblyRegistered = false
		reg.state = SessionHubState{State: "mirrored"}
	}
	s.hubs[slug] = reg
	if slug == s.company {
		s.opened.Hub = reg.state
	}
}

// The caller holds s.op while snapshotting registrations and sending presence.
func (e *Engine) refreshSessionHubs(ctx context.Context, s *localSessionState, bye bool) {
	if !bye && s.opened.Hub.State == "" {
		s.opened.Hub = SessionHubState{State: "local_only"}
	}
	if s.selfPresence() {
		return
	}
	type update struct {
		slug       string
		registered bool
		err        error
	}
	changes := make([]update, 0, len(s.hubs)+1)
	for slug, reg := range s.hubs {
		if reg.registered || (bye && reg.needsBye()) {
			changes = append(changes, update{slug: slug, registered: reg.registered})
		}
	}
	if !bye && s.company != "" && !s.hubs[s.company].registered {
		changes = append(changes, update{slug: s.company})
	}
	var wg sync.WaitGroup
	for i := range changes {
		wg.Go(func() {
			c := &changes[i]
			if bye {
				cred, ok := e.byeCredential(s, c.slug)
				if !ok {
					c.err = &remote.ToolError{Code: "device_unavailable"}
					return
				}
				c.err = e.sendSessionPresence(ctx, s, c.slug, cred, bye, c.registered)
				return
			}
			lease, ok := e.sessionLease(ctx, s, c.slug)
			if !ok {
				c.err = &remote.ToolError{Code: "device_unavailable"}
				return
			}
			defer lease.Close()
			c.err = e.sendSessionPresence(lease.ctx, s, c.slug, lease.credential(), bye, c.registered)
		})
	}
	wg.Wait()
	if !bye {
		for _, c := range changes {
			s.recordHello(c.slug, c.err)
		}
	}
}

func (e *Engine) sendSessionPresence(ctx context.Context, s *localSessionState, slug string, cred deviceCred, bye, registered bool) error {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	args := map[string]any{"session_id": s.in.ID}
	tool := "hello"
	if bye {
		tool = "bye"
		args["summary"] = "Local client session ended."
	} else {
		args["harness"], args["agent_protocol"] = s.in.Harness, "v7"
		if slug == s.company && s.project != "" {
			args["project_id"] = s.project
		}
		// The view's label: a title the opener gave replaces the default one.
		e.sessions.mu.Lock()
		label, busy, note := s.view.Label, s.view.Busy, s.view.Note
		e.sessions.mu.Unlock()
		if label == "" {
			label = s.in.Label
		}
		if utf8.RuneCountInString(label) < 8 || !strings.ContainsFunc(label, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) || localSecret(label) {
			label = fmt.Sprintf("%s session", s.in.Harness)
		}
		args["label"], args["idle"] = label, !busy
		if note != "" && !localSecret(note) {
			args["note"] = note
		}
		if plainSessionField(s.in.Cwd, 512) && !localSecret(s.in.Cwd) {
			args["cwd"] = s.in.Cwd
		}
		if s.git.branch != "" && plainSessionField(s.git.branch, 120) && !localSecret(s.git.branch) {
			args["branch"] = s.git.branch
		}
		if !s.birth.IsZero() {
			args["pid"], args["pid_birth"] = s.in.PID, s.birth.UTC().Format(time.RFC3339Nano)
		}
		if s.lastInput != nil {
			args["last_input_at"] = s.lastInput.UTC().Format(time.RFC3339Nano)
		}
		// The hub gets origin_session_id from its linked open command, not a hello argument.
		if slug == s.company && s.in.Command != "" && !registered {
			args["open_command_id"] = s.in.Command
		}
	}
	if bye {
		_, err := e.hub.CallGuardedTool(ctx, cred.company, cred.bearer, tool, args)
		if remote.Denied(err) {
			e.hubDenied(s.account, slug, cred.bearer)
		}
		return err
	}
	return e.sendSessionHello(ctx, s, slug, cred, args)
}

// sendSessionHello sends hello and links the session's Space on its own
// company: space_id goes only to a hub that announced space_sessions_v1, on
// every hello until the hub refuses it. A refusal never costs the
// registration: mm records the reason and repeats the hello without it.
func (e *Engine) sendSessionHello(ctx context.Context, s *localSessionState, slug string, cred deviceCred, args map[string]any) error {
	wantSpace := slug == s.company && s.space.Company == slug && (s.space.State == spacePending || s.space.State == spaceLinked)
	call := func() (map[string]any, error) {
		payload, err := e.hub.CallGuardedTool(ctx, cred.company, cred.bearer, "hello", args)
		if remote.Denied(err) {
			e.hubDenied(s.account, slug, cred.bearer)
		}
		if err == nil {
			e.features.set(s.account, slug, payload)
		}
		return payload, err
	}
	supported := func() (bool, bool) {
		features, seen := e.features.get(s.account, slug)
		return slices.Contains(features, SpaceSessionsFeature), seen
	}
	if wantSpace {
		if ok, _ := supported(); ok {
			args["space_id"] = s.space.SpaceID
		}
	}
	payload, err := call()
	if !wantSpace {
		return err
	}
	if _, sent := args["space_id"]; !sent && err == nil {
		// First contact with this hub: learn its features, then link.
		ok, seen := supported()
		if !ok {
			if seen {
				s.space = SessionSpace{State: spaceRejected, Company: s.space.Company, SpaceID: s.space.SpaceID, Reason: "unsupported"}
				e.logf("mm: session %s space: %s hub does not support Space sessions", s.in.ID, slug)
			}
			return nil
		}
		args["space_id"] = s.space.SpaceID
		payload, err = call()
	}
	if _, sent := args["space_id"]; !sent {
		return err
	}
	if err == nil {
		session, _ := payload["session"].(map[string]any)
		if linked, _ := session["space_id"].(string); linked == s.space.SpaceID {
			s.space.State, s.space.Reason = spaceLinked, ""
		}
		return nil
	}
	reason, refused := spaceHubReason(err)
	if !refused {
		return err // the outcome is unknown; keep the state and retry on the next hello
	}
	s.space = SessionSpace{State: spaceRejected, Company: s.space.Company, SpaceID: s.space.SpaceID, Reason: reason}
	e.logf("mm: session %s space refused by %s: %s", s.in.ID, slug, reason)
	delete(args, "space_id")
	_, err = call()
	return err
}

func pathWithin(root, dir string) bool {
	// Walking the parents also honors samePath's case policy on Mac/Windows.
	for dir = filepath.Clean(dir); ; {
		if samePath(root, dir) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// defaultSessionLabel names a session that sent no label: the harness plus
// the mapped project, or the folder name when the cwd is not mapped.
func defaultSessionLabel(harness, project, cwd string) string {
	where := project
	if where == "" {
		where = filepath.Base(cwd)
	}
	if where == "" || where == "." || where == string(filepath.Separator) {
		return harness
	}
	label := harness + " · " + where
	if len([]rune(label)) > 80 {
		label = string([]rune(label)[:80])
	}
	return label
}

// SessionAttach finds the open session of a client process, or opens it.
// The client's MCP server (mm mcp) and its hooks (mm deliver) are separate
// processes of the same client; attaching by harness and client pid gives
// both the same session, so a reply goes out from the session that received
// the item.
type SessionAttach struct {
	ID      string `json:"session_id,omitempty"`
	Harness string `json:"harness"`
	Cwd     string `json:"cwd"`
	PID     int    `json:"pid"`
	Label   string `json:"label,omitempty"`
	Space   string `json:"space,omitempty"`
}

func (e *Engine) AttachSession(ctx context.Context, in SessionAttach) (SessionOpened, error) {
	in.ID = strings.ToLower(in.ID)
	if in.PID < 2 {
		return SessionOpened{}, ErrSessionInput
	}
	var found *localSessionState
	e.sessions.mu.Lock()
	if s := e.sessions.all[in.ID]; s != nil && in.ID != "" {
		found = s
	} else {
		for _, s := range e.sessions.all {
			if s.in.PID == in.PID && s.in.Harness == in.Harness && (found == nil || s.opening.After(found.opening)) {
				found = s
			}
		}
	}
	e.sessions.mu.Unlock()
	if found != nil {
		return awaitOpen(ctx, found)
	}
	if in.ID == "" {
		in.ID = uuid4()
	}
	return e.OpenSession(ctx, SessionOpen{ID: in.ID, Harness: in.Harness, Cwd: in.Cwd, PID: in.PID, Label: in.Label, Space: in.Space})
}

// canonicalWait bounds how long opening a session waits for its folder.
var canonicalWait = 3 * time.Second

// resolveFolder is CanonicalFolder; tests replace it to hold a folder.
var resolveFolder = CanonicalFolder

// boundedCanonicalFolder is CanonicalFolder with a deadline. When the OS
// does not answer in time, the cleaned absolute path stands in (only the
// letter case may differ) and the lookup finishes in the background.
func (e *Engine) boundedCanonicalFolder(ctx context.Context, cwd string) (string, error) {
	type result struct {
		path string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		path, err := resolveFolder(cwd)
		done <- result{path, err}
	}()
	timer := time.NewTimer(canonicalWait)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.path, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	case <-timer.C:
		if !filepath.IsAbs(cwd) {
			return "", ErrSessionInput
		}
		e.logf("mm: folder %s did not answer in %s (macOS privacy prompt?); using it as given", filepath.Base(cwd), canonicalWait)
		return filepath.Clean(cwd), nil
	}
}
