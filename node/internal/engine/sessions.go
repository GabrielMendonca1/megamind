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

	"megamind/node/internal/mcp"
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
	// Terminal is the client's HC_TERMINAL_ID. mm takes the field but finds
	// the terminal in the Desk by itself.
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
	// Fixed once ready is closed.
	ready                     chan struct{}
	in                        SessionOpen
	account, company, project string
	credentials               map[string]sessionCredential
	birth, inboxBirth         time.Time
	opening                   time.Time
	static                    ContextText

	// op orders hello/heartbeat/bye without holding the inbox/store lock over
	// network I/O. It guards these.
	op           sync.Mutex
	git          sessionGit
	hubs         map[string]sessionHubRegistration
	personalHubs map[string]bool // hubs a personal session called
	space        SessionSpace

	// The store lock guards the rest.
	label, note, branch string
	busy                bool
	lastSeen            time.Time
	lastInput           *time.Time
	handoff             string
	handoffHashes       []string
	// The inbox (local_presence.go).
	changed                 chan struct{}
	inbox                   []LocalInboxItem
	cursorKey               string
	nextItem, issued, acked uint64
	waiting                 int
	channelPrivate          bool // this session read an outside quote (channels.go)
	transcript              []TranscriptTurn
	received                []receivedTurn // what mm delivered to it (transcript_merge.go)
	// settling: the client said its turn ended and mm waits for the turn's
	// text before it shows that. textSince: a snapshot came since the turn
	// began. settle numbers the waits, so an old timer ends no later turn.
	settling, textSince bool
	settle              uint64
	// Life cycle (session_lineage.go).
	terminal                  string
	background, kept          bool
	everBusy, orphan, closing bool
	idleSince, deskChecked    time.Time
	gone                      string // why it ends, for its task (session_results.go)
	unbound                   bool   // mm let it go; its process still runs
	inherited                 bool   // announced itself with another session's open command; fixed once ready
	// Who opened it, for a session that names no opener (session_opener.go).
	openerChecked bool
	opener        shellOpener
}

func (s *localSessionState) isReady() bool {
	select {
	case <-s.ready:
		return true
	default:
		return false
	}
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
	launched       map[string]*launched // by command id, see session_lineage.go
	onboardMissing map[onboardCompanyKey]map[string]bool
	transcripts    map[string]*localTranscript
	ended          map[string]endedLocalSession // see local_heir.go
	started        map[string]*startedTask      // see session_results.go
	closed         []ClosedSession
}

func newSessionStore() sessionStore {
	return sessionStore{all: map[string]*localSessionState{}, company: map[sessionCompanyKey]sessionCompanyBlock{}, launched: map[string]*launched{},
		onboardMissing: map[onboardCompanyKey]map[string]bool{}, transcripts: map[string]*localTranscript{}, ended: map[string]endedLocalSession{}, started: map[string]*startedTask{}}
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
	// Only OpenSession inserts sessions, and e.op serializes opens.
	e.sessions.mu.Lock()
	existing := e.sessions.all[in.ID]
	e.sessions.mu.Unlock()
	if existing != nil {
		return awaitOpen(ctx, existing)
	}
	if canonicalErr != nil {
		return SessionOpened{}, ErrSessionInput
	}
	in.Cwd = canonical
	in.Label = strings.TrimSpace(in.Label)
	process, birthErr := e.process(ctx, in.PID)
	birth := process.birth
	if birthErr != nil {
		birth = time.Time{}
	}
	account, company, project, snapshot := e.sessionRouting(in.Cwd)
	if in.Label == "" {
		in.Label = defaultSessionLabel(in.Harness, project, in.Cwd)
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
	now := e.opt.Now()
	s := &localSessionState{inherited: inherited, credentials: credentials, birth: birth, opening: now, account: account, company: company, project: project, ready: make(chan struct{}), in: in, changed: make(chan struct{}),
		label: in.Label, lastSeen: now, idleSince: now, space: e.sessionSpaceFor(in.Space, account, company)}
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
	if len(e.sessions.all) >= maxLocalSessions {
		e.sessions.mu.Unlock()
		return SessionOpened{}, ErrSessionCapacity
	}
	if err := e.loadLocalInbox(s, birthErr); err != nil {
		e.sessions.mu.Unlock()
		return SessionOpened{}, err
	}
	if err := e.restoreChannelPrivacy(s); err != nil {
		e.sessions.mu.Unlock()
		return SessionOpened{}, err
	}
	e.sessions.all[in.ID] = s
	if l := e.sessions.launched[in.Command]; l != nil && l.terminal != "" {
		s.terminal, s.background = l.terminal, false
	}
	e.sessions.mu.Unlock()

	// Once accepted, finish the bounded initialization even if the caller retries.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	defer close(s.ready)

	s.git = e.readSessionGit(ctx, in.Cwd)
	s.static = e.buildStaticContext(ctx, s, snapshot)
	// The opener's title names the session before its first hello.
	e.sessions.mu.Lock()
	s.branch = s.git.branch
	e.takeLaunchedLocked(s)
	e.bindTasksLocked(s)
	e.sessions.mu.Unlock()
	e.refreshSessionHubs(ctx, s, false)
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
	return s.opened(), nil
}

// opened is the answer to an open as the session is now. The caller holds s.op.
func (s *localSessionState) opened() SessionOpened {
	out := SessionOpened{ID: s.in.ID, Company: s.company, Project: s.project, Hub: s.hubState()}
	out.Context.Static = s.static
	if s.in.Space != "" {
		space := s.space
		out.Space = &space
	}
	return out
}

// hubState is the session on its own company's server. The caller holds s.op.
func (s *localSessionState) hubState() SessionHubState {
	if reg := s.hubs[s.company]; reg.state.State != "" {
		return reg.state
	}
	return SessionHubState{State: "local_only"}
}

func awaitOpen(ctx context.Context, s *localSessionState) (SessionOpened, error) {
	select {
	case <-s.ready:
		s.op.Lock()
		defer s.op.Unlock()
		return s.opened(), nil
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
	return SessionIdentity{Hub: s.hubState(), Hubs: states, ID: s.in.ID, Company: s.company, Project: s.project, Space: s.space}, nil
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
	if h.Note != "" && !s.channelPrivate {
		if err := e.checkPiHistoryLocked(s, []TranscriptTurn{{Text: h.Note}}); err != nil {
			e.sessions.mu.Unlock()
			return err
		}
	}
	if s.channelPrivate {
		h.Note = ""
	}
	s.branch, s.note, s.lastSeen = git.branch, h.Note, e.opt.Now()
	busy := *h.Busy
	if busy {
		if !s.busy || s.settling {
			s.textSince = false
			e.resumeTasksLocked(s.in.ID)
		}
		s.settling = false
	} else if s.busy && (s.settling || e.waitForText(s)) {
		busy = true
	}
	// A personal session that starts or ends a turn is reported now, not at
	// the next periodic report: MCP Events wake subscribers on turn ends.
	personalTurn := s.company == "" && s.busy != busy
	e.noteBusyLocked(s, busy)
	if h.LastInput != nil {
		s.lastInput = h.LastInput
	}
	e.sessions.mu.Unlock()
	if personalTurn {
		e.personalChanged()
	}
	e.refreshSessionHubs(ctx, s, false)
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
	e.noteBusyLocked(s, false)
	if s.company == "" {
		e.personalChanged()
		return
	}
	// The company's server learns it now, not at the next heartbeat.
	e.bg.Go(func() {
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
	})
}

func (e *Engine) CloseSession(ctx context.Context, id string) error {
	s, err := e.findSession(ctx, id)
	if err == nil {
		e.removeSession(ctx, s)
	} else if errors.Is(err, ErrSessionNotFound) {
		return nil
	}
	return err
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
	e.logf("mm: session %s ended (%s)", s.in.ID, s.label)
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

// process reads one process of the system within a second.
func (e *Engine) process(ctx context.Context, pid int) (processInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return e.lookupProcess(ctx, pid)
}

// lookupProcess is what the system, or a test, says of one process.
func (e *Engine) lookupProcess(ctx context.Context, pid int) (p processInfo, err error) {
	birth, parent := e.opt.SessionProcessBirth, e.opt.ProcessParent
	if birth == nil || parent == nil {
		p, err = lookupProcess(ctx, pid)
	}
	if birth != nil {
		p.birth, err = birth(ctx, pid)
	}
	if parent != nil {
		p.parent = parent(pid)
	}
	return p, err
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

// Only confirmed death or PID reuse ends a session or discards an inbox.
// A transient lookup failure or an unknown birth is not enough.
func processEnded(known, current time.Time, err error) bool {
	return errors.Is(err, os.ErrProcessDone) || (err == nil && !known.IsZero() && !current.IsZero() && !known.Equal(current))
}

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
			e.bg.Go(func() {
				defer e.sendingResults.Store(false)
				e.sendTaskResults(ctx)
			})
		}
		type processCheck struct {
			processInfo
			err error
		}
		checked := map[int]processCheck{}
		for _, s := range e.readySessions() {
			result, found := checked[s.in.PID]
			if !found {
				result.processInfo, result.err = e.process(ctx, s.in.PID)
				checked[s.in.PID] = result
			}
			if processEnded(s.knownBirth(), result.birth, result.err) {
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
	return e.readyLocked()
}

// readyLocked are the sessions whose opening finished, by id. Store lock held.
func (e *Engine) readyLocked() []*localSessionState {
	out := make([]*localSessionState, 0, len(e.sessions.all))
	for _, s := range e.sessions.all {
		if s.isReady() {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b *localSessionState) int { return strings.Compare(a.in.ID, b.in.ID) })
	return out
}

// localSessionsFor lists ready sessions by id. Store lock held.
func (e *Engine) localSessionsFor(viewer *localSessionState) []LocalSession {
	out := make([]LocalSession, 0, len(e.sessions.all))
	for _, s := range e.readyLocked() {
		view := e.viewLocked(s)
		view.OtherAccount = viewer != nil && !sameOwner(viewer, s)
		out = append(out, view)
	}
	return out
}

// sessionLease leases the credential a session was bound to for slug. It
// never switches a session to a new bearer.
func (e *Engine) sessionLease(ctx context.Context, s *localSessionState, slug string) (*HubProxy, bool) {
	credential, ok := s.credentials[slug]
	if !ok {
		return nil, false
	}
	lease, err := e.OpenHubProxy(ctx, s.account, slug)
	if err != nil {
		return nil, false
	}
	if !credential.matches(s.account, lease) {
		lease.Close()
		return nil, false
	}
	lease.speakFor(s.in.ID)
	return lease, true
}

// matches reports whether lease is of the credential generation the session
// was bound to.
func (g sessionCredential) matches(account string, lease *HubProxy) bool {
	return g.device != nil && lease.account == account && lease.dev == g.device && remote.CredentialHash(lease.bearer) == g.hash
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
	if toolErr, ok := errors.AsType[*remote.ToolError](err); ok {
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
		code := "hub_unavailable"
		if toolErr, ok := errors.AsType[*remote.ToolError](err); ok && plainSessionField(toolErr.Code, 64) && !localSecret(toolErr.Code) {
			code = toolErr.Code
		}
		reg.state = SessionHubState{State: "failed", Error: code}
	} else {
		reg.registered = true
		reg.possiblyRegistered = false
		reg.state = SessionHubState{State: "mirrored"}
	}
	s.hubs[slug] = reg
}

// The caller holds s.op while snapshotting registrations and sending presence.
func (e *Engine) refreshSessionHubs(ctx context.Context, s *localSessionState, bye bool) {
	if s.selfPresence() {
		return
	}
	var slugs []string
	for slug, reg := range s.hubs {
		if reg.registered || (bye && reg.needsBye()) {
			slugs = append(slugs, slug)
		}
	}
	if !bye && s.company != "" && !s.hubs[s.company].registered {
		slugs = append(slugs, s.company)
	}
	results := gather(slugs, func(slug string) error {
		if bye {
			// Ordinary leases may have ended. Never say bye with a new bearer.
			lease, err := e.byeDevice(ctx, slug)
			if err != nil || !s.credentials[slug].matches(s.account, lease) {
				return &remote.ToolError{Code: "device_unavailable"}
			}
			return e.sendSessionPresence(lease.ctx, s, lease, true, false)
		}
		lease, ok := e.sessionLease(ctx, s, slug)
		if !ok {
			return &remote.ToolError{Code: "device_unavailable"}
		}
		defer lease.Close()
		return e.sendSessionPresence(lease.ctx, s, lease, false, s.hubs[slug].registered)
	})
	if !bye {
		for i, slug := range slugs {
			s.recordHello(slug, results[i])
		}
	}
}

func (e *Engine) sendSessionPresence(ctx context.Context, s *localSessionState, lease *HubProxy, bye, registered bool) error {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	args := map[string]any{"session_id": s.in.ID}
	if bye {
		args["summary"] = "Local client session ended."
		_, err := e.hub.CallGuardedTool(ctx, lease.Company, lease.bearer, "bye", args)
		if remote.Denied(err) {
			e.hubDenied(s.account, lease.slug, lease.bearer)
		}
		return err
	}
	args["harness"], args["agent_protocol"] = s.in.Harness, "v7"
	if lease.slug == s.company && s.project != "" {
		args["project_id"] = s.project
	}
	// Not in.Label: a title the opener gave replaces the default one.
	e.sessions.mu.Lock()
	label, busy, note, branch := s.label, s.busy, s.note, s.git.branch
	if s.channelPrivate {
		branch = "" // the Agent may name one after what it read
	}
	e.sessions.mu.Unlock()
	if utf8.RuneCountInString(label) < 8 || !strings.ContainsFunc(label, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) || localSecret(label) {
		label = fmt.Sprintf("%s session", s.in.Harness)
	}
	args["label"], args["idle"] = label, !busy
	if note = showable(note, 120); note != "" {
		args["note"] = note
	}
	if cwd := showable(s.in.Cwd, 512); cwd != "" {
		args["cwd"] = cwd
	}
	if branch = showable(branch, 120); branch != "" {
		args["branch"] = branch
	}
	if !s.birth.IsZero() {
		args["pid"], args["pid_birth"] = s.in.PID, s.birth.UTC().Format(time.RFC3339Nano)
	}
	if s.lastInput != nil {
		args["last_input_at"] = s.lastInput.UTC().Format(time.RFC3339Nano)
	}
	// The hub gets origin_session_id from its linked open command, not a hello argument.
	if lease.slug == s.company && s.in.Command != "" && !registered {
		args["open_command_id"] = s.in.Command
	}
	return e.sendSessionHello(ctx, s, lease, args)
}

// sendSessionHello sends hello and links the session's Space on its own
// company: space_id goes only to a hub that announced space_sessions_v1, on
// every hello until the hub refuses it. A refusal never costs the
// registration: mm records the reason and repeats the hello without it.
func (e *Engine) sendSessionHello(ctx context.Context, s *localSessionState, lease *HubProxy, args map[string]any) error {
	call := func() (map[string]any, error) {
		payload, err := e.hub.CallGuardedTool(ctx, lease.Company, lease.bearer, "hello", args)
		if remote.Denied(err) {
			e.hubDenied(s.account, lease.slug, lease.bearer)
		}
		if err == nil {
			e.noteFeatures(s.account, lease.slug, payload)
		}
		return payload, err
	}
	if lease.slug != s.company || s.space.Company != lease.slug || (s.space.State != spacePending && s.space.State != spaceLinked) {
		_, err := call()
		return err
	}
	supported := func() (bool, bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		status := e.statusLocked(s.account, lease.slug)
		return slices.Contains(status.features, SpaceSessionsFeature), status.greeted
	}
	reject := func(reason string) {
		s.space.State, s.space.Reason = spaceRejected, reason
		e.logf("mm: session %s space refused by %s: %s", s.in.ID, lease.slug, reason)
	}
	if ok, _ := supported(); !ok {
		// First contact with this hub: learn its features, then link.
		if _, err := call(); err != nil {
			return err
		}
		if ok, seen := supported(); !ok {
			if seen {
				reject("unsupported")
			}
			return nil
		}
	}
	args["space_id"] = s.space.SpaceID
	payload, err := call()
	if err == nil {
		session, _ := payload["session"].(map[string]any)
		if str(session["space_id"]) == s.space.SpaceID {
			s.space.State, s.space.Reason = spaceLinked, ""
		}
		return nil
	}
	reason, refused := spaceHubReason(err)
	if !refused {
		return err // the outcome is unknown; keep the state and retry on the next hello
	}
	reject(reason)
	delete(args, "space_id")
	_, err = call()
	return err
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
	if utf8.RuneCountInString(label) > 80 {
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
	e.sessions.mu.Lock()
	found := e.sessions.all[in.ID]
	if found == nil {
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
		in.ID = mcp.NewUUID()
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
	select {
	case r := <-done:
		return r.path, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(canonicalWait):
		if !filepath.IsAbs(cwd) {
			return "", ErrSessionInput
		}
		e.logf("mm: folder %s did not answer in %s (macOS privacy prompt?); using it as given", filepath.Base(cwd), canonicalWait)
		return filepath.Clean(cwd), nil
	}
}
