package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"megamind/node/internal/remote"
)

// Inbox loop timings.
const (
	presenceEvery  = 60 * time.Second // hub presence window is 120 s
	pollFallback   = 15 * time.Second // while SSE is down
	pollSafety     = 60 * time.Second // while SSE is up
	maxBackoff     = 60 * time.Second
	appResultLimit = 2 * time.Minute
)

// runners keeps one inbox runner per enrolled company of the active account.
type runners struct {
	e       *Engine
	mu      sync.Mutex
	enabled bool
	active  map[string]*runner
	results map[string]chan remote.Result
}

type runner struct {
	account, slug, bearer string
	company               remote.Company
	session               string
	cancel                context.CancelFunc
	wake                  chan struct{}
	present               chan struct{} // map changed: say hello now
	mu                    sync.Mutex
	state                 string
	seen                  map[string]time.Time
}

func newRunners(e *Engine) *runners {
	return &runners{e: e, active: map[string]*runner{}, results: map[string]chan remote.Result{}}
}

func (rs *runners) enable() {
	rs.mu.Lock()
	rs.enabled = true
	rs.mu.Unlock()
	rs.reconcile()
}

// reconcile starts runners for enrolled devices and stops the others. A
// changed bearer (rotation, re-enrollment) restarts the runner. Bearers are
// read between two bindingLocked checks and runners are installed under
// rs.mu, which removal takes after retiring the device; a slug whose binding
// changed meanwhile is left to the transition that changed it.
func (rs *runners) reconcile() {
	rs.mu.Lock()
	enabled := rs.enabled
	rs.mu.Unlock()
	if !enabled {
		return
	}
	e := rs.e
	type want struct {
		b       binding
		company remote.Company
		session string
		bearer  string
	}
	wanted := map[string]want{}
	e.mu.Lock()
	account := e.st.Active
	if a := e.st.Accounts[account]; a != nil {
		for slug := range a.Devices {
			if b, err := e.bindingLocked(account, slug); err == nil {
				wanted[slug] = want{b: b, company: b.dev.Company, session: b.dev.Session}
			}
		}
	}
	e.mu.Unlock()
	for slug, w := range wanted {
		bearer, err := e.opt.Vault.Get(deviceKey(account, slug))
		if err != nil {
			delete(wanted, slug)
			continue
		}
		w.bearer = bearer
		wanted[slug] = w
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	changed := map[string]bool{}
	e.mu.Lock()
	for slug, w := range wanted {
		if b, err := e.bindingLocked(account, slug); err != nil || b != w.b {
			changed[slug] = true
			delete(wanted, slug)
		}
	}
	e.mu.Unlock()
	for slug, r := range rs.active {
		if changed[slug] {
			continue
		}
		w, ok := wanted[slug]
		if !ok || r.account != account || r.bearer != w.bearer || r.company != w.company {
			r.cancel()
			delete(rs.active, slug)
		}
	}
	for slug, w := range wanted {
		if _, ok := rs.active[slug]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		r := &runner{account: account, slug: slug, bearer: w.bearer, company: w.company, session: w.session,
			cancel: cancel, wake: make(chan struct{}, 1), present: make(chan struct{}, 1), state: "starting", seen: map[string]time.Time{}}
		rs.active[slug] = r
		rs.e.bg.Add(1)
		go func() {
			defer rs.e.bg.Done()
			rs.run(ctx, r)
		}()
	}
}

func (rs *runners) stop(account, slug string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.active[slug]; r != nil && r.account == account {
		r.cancel()
		delete(rs.active, slug)
	}
}

func (rs *runners) stopAccount(account string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for slug, r := range rs.active {
		if r.account == account {
			r.cancel()
			delete(rs.active, slug)
		}
	}
}

func (rs *runners) stopAll() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.enabled = false
	for slug, r := range rs.active {
		r.cancel()
		delete(rs.active, slug)
	}
}

func (rs *runners) states() map[string]string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := map[string]string{}
	for slug, r := range rs.active {
		r.mu.Lock()
		out[slug] = r.state
		r.mu.Unlock()
	}
	return out
}

func (r *runner) setState(s string) {
	r.mu.Lock()
	r.state = s
	r.mu.Unlock()
}

// presenceNow wakes only the runner for the account whose map changed.
func (rs *runners) presenceNow(account, slug string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if r := rs.active[slug]; r != nil && r.account == account {
		select {
		case r.present <- struct{}{}:
		default:
		}
	}
}

func (r *runner) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// run is the per-company loop: presence, SSE with reconnect backoff, and a
// polling loop that is fast while SSE is down.
func (rs *runners) run(ctx context.Context, r *runner) {
	e := rs.e
	denied := func(err error) bool {
		if remote.Denied(err) {
			r.setState("denied")
			e.hubDenied(r.account, r.slug, r.bearer)
			return true
		}
		return false
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(2)
	go func() { // presence
		defer wg.Done()
		for {
			payload, err := e.hub.CallTool(ctx, r.company, r.bearer, "hello", map[string]any{
				"session_id": r.session, "project_id": "desktop", "harness": "desktop",
				"label": deviceLabel(runtime.GOOS, e.opt.Hostname), "note": "Desktop inbox; no agent execution",
				"features":        []string{"inbox_open_v2", OpenProjectFeature, OpenWorktreeFeature, OpenOriginFeature, SessionResultsFeature, TeamsFeature},
				"mapped_projects": e.MappedProjects(r.account, r.slug),
			})
			if ctx.Err() != nil || denied(err) {
				return
			}
			if err != nil {
				e.logf("mm: %s hello: %v", r.slug, err)
			} else {
				e.features.set(r.account, r.slug, payload)
			}
			select {
			case <-ctx.Done():
				return
			case <-r.present:
			case <-time.After(presenceEvery):
			}
		}
	}()
	go func() { // polling
		defer wg.Done()
		for {
			r.mu.Lock()
			every := pollFallback
			if r.state == "sse" {
				every = pollSafety
			}
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-r.wake:
			case <-time.After(every):
			}
			cmds, err := e.hub.Commands(ctx, r.company, r.bearer)
			if ctx.Err() != nil || denied(err) {
				return
			}
			if err != nil {
				continue
			}
			now := e.opt.Now()
			r.mu.Lock()
			for id, until := range r.seen {
				if until.Before(now) {
					delete(r.seen, id)
				}
			}
			r.mu.Unlock()
			for _, cmd := range cmds {
				r.mu.Lock()
				_, dup := r.seen[cmd.ID]
				deadline, ok := parseHubTime(cmd.ExpiresAt)
				if !dup && ok {
					r.seen[cmd.ID] = deadline
				}
				r.mu.Unlock()
				if dup || !ok || !deadline.After(now) {
					continue
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					rs.handle(ctx, r, cmd, deadline, denied)
				}()
			}
		}
	}()
	backoff := time.Second
	for ctx.Err() == nil {
		r.setState("connecting")
		err := e.hub.Events(ctx, r.company, r.bearer, func() {
			r.setState("sse")
			backoff = time.Second
			r.poke()
		}, func(ev remote.Event) {
			if ev.Kind == "person_chat" && ctx.Err() == nil {
				e.Bus.Publish("chat", map[string]string{"company": r.slug, "account": r.account})
			}
			if ev.Kind == "board" && ctx.Err() == nil {
				e.Bus.Publish("board", boardEvent(r.account, r.slug, ev.Data))
			}
			// The hub announces inbox_open as "control" and other commands
			// as "command"; like the App, poll on any event.
			r.poke()
			// Inbox events wake the delivery waiters of this company's
			// sessions at once instead of their next 10 s hub read (§10 push).
			switch ev.Kind {
			case "message", "request", "request_update", "task", "chat", "channel", "control":
				e.pokeDeliveries(r.slug)
			}
		})
		if ctx.Err() != nil || denied(err) {
			return
		}
		r.setState("polling")
		r.poke()
		wait := backoff + time.Duration(rand.Int64N(int64(backoff/2)+1))
		backoff = min(backoff*2, maxBackoff)
		if remote.HTTPStatus(err) == http.StatusTooManyRequests {
			wait = maxBackoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (rs *runners) handle(ctx context.Context, r *runner, cmd remote.Command, deadline time.Time, denied func(error) bool) {
	rs.e.commands.Add(1)
	defer rs.e.commands.Add(-1)
	result := rs.execute(ctx, r, cmd, deadline)
	if !result.OK && cmd.Task != "" {
		rs.e.dropTask(cmd.Task) // the server answers for a session that never opened
	}
	if !rs.e.opt.Now().Before(deadline) || ctx.Err() != nil {
		return
	}
	err := rs.e.hub.CommandResult(ctx, r.company, r.bearer, cmd.ID, result)
	if err != nil && !denied(err) {
		rs.e.logf("mm: %s result for %s: %v", r.slug, cmd.ID, err)
	}
}

var inboxTarget = regexp.MustCompile(`^(?:home|project:[A-Za-z0-9][A-Za-z0-9._-]{0,63})$`)

// InboxArgs is the §8 payload. Unknown fields make the command invalid.
type InboxArgs struct {
	V         int    `json:"v"`
	Harness   string `json:"harness"`
	Target    string `json:"target"`
	Title     string `json:"title"`
	InboxItem string `json:"inbox_item"`
}

// ParseInboxArgs validates the strict v2 payload.
func ParseInboxArgs(raw json.RawMessage) (InboxArgs, bool) {
	var a InboxArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&a) != nil || a.V != 2 || a.Harness != "pi" || !inboxTarget.MatchString(a.Target) ||
		utf8.RuneCountInString(a.Title) > 256 || a.InboxItem == "" {
		return a, false
	}
	return a, true
}

// InboxOpenEvent is sent to the App on the local event stream.
type InboxOpenEvent struct {
	ID         string            `json:"id"`
	Company    string            `json:"company"`
	Account    string            `json:"account"`
	Target     string            `json:"target"`
	Title      string            `json:"title"`
	InboxItem  string            `json:"inbox_item"`
	Cwd        string            `json:"cwd"`
	ConfigPath string            `json:"config_path"`
	Env        map[string]string `json:"env"`
	ExpiresAt  time.Time         `json:"expires_at"`
}

func fail(code string) remote.Result { return remote.Result{OK: false, Code: code} }

func (rs *runners) execute(ctx context.Context, r *runner, cmd remote.Command, deadline time.Time) remote.Result {
	if cmd.Kind != "inbox_open" {
		return rs.executeOperator(ctx, r, cmd, deadline)
	}
	args, ok := ParseInboxArgs(cmd.Args)
	if !ok {
		return fail("invalid_request")
	}
	e := rs.e
	cwd, code := e.InboxFolder(r.account, r.slug, args.Target)
	if code != "" {
		return fail(code)
	}
	config := e.files.ConfigPath(r.account, r.slug)
	event := InboxOpenEvent{ID: cmd.ID, Company: r.slug, Account: r.account, Target: args.Target, Title: args.Title,
		InboxItem: args.InboxItem, Cwd: cwd, ConfigPath: config, ExpiresAt: deadline,
		Env: map[string]string{"MEGAMIND_CONFIG": config, "MEGAMIND_SPAWN_COMMAND": cmd.ID, "MEGAMIND_COMPANY": r.slug, "MEGAMIND_ACCOUNT": r.account}}
	if res, ok := rs.offer(ctx, cmd.ID, "inbox_open", "inbox_open", event, min(time.Until(deadline), appResultLimit)); ok {
		return res
	}
	if e.opt.Launcher == nil && e.opt.Desk == nil {
		return fail("execution_failed")
	}
	return rs.launch(r, Launch{CommandID: cmd.ID, Cwd: cwd, ConfigPath: config, Company: r.slug, Account: r.account})
}

// offer hands a device command to the App subscribers that take its kind
// and waits for their result. ok is false when no subscriber took it.
func (rs *runners) offer(ctx context.Context, id, event, kind string, data any, wait time.Duration) (remote.Result, bool) {
	e := rs.e
	if ctx.Err() != nil || e.Bus.HandlersFor(kind) == 0 {
		return remote.Result{}, false
	}
	ch := make(chan remote.Result, 1)
	rs.mu.Lock()
	rs.results[id] = ch
	rs.mu.Unlock()
	defer func() {
		rs.mu.Lock()
		delete(rs.results, id)
		rs.mu.Unlock()
	}()
	if ctx.Err() != nil || e.Bus.publish(event, data, kind) == 0 {
		return remote.Result{}, false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res, true
	case <-timer.C:
	case <-ctx.Done():
	}
	return fail("execution_failed"), true
}

func (rs *runners) launch(r *runner, l Launch) remote.Result {
	e := rs.e
	handle, err := e.launchAgent(context.Background(), l)
	if err != nil {
		e.logf("mm: %s headless Agent: %v", r.slug, err)
		return fail("execution_failed")
	}
	e.Bus.Publish("agent_launched", map[string]string{"id": l.CommandID, "company": r.slug, "cwd": l.Cwd, "terminal_handle": handle})
	return remote.Result{OK: true, Terminal: handle}
}

// DeviceCommandEvent is an operator device command (open, close and any
// kind other than inbox_open) sent to the App on the local event stream.
// Args are the hub's args unchanged.
type DeviceCommandEvent struct {
	ID         string            `json:"id"`
	Kind       string            `json:"kind"`
	Company    string            `json:"company"`
	Account    string            `json:"account"`
	Args       json.RawMessage   `json:"args"`
	ConfigPath string            `json:"config_path"`
	Env        map[string]string `json:"env"`
	ExpiresAt  time.Time         `json:"expires_at"`
}

// OpenArgs are the operator `open` args (session_open).
type OpenArgs struct {
	Harness       string        `json:"harness"`
	Cwd           string        `json:"cwd"`
	ProjectID     string        `json:"project_id"`
	Prompt        string        `json:"prompt"`
	Skill         string        `json:"skill"`
	Title         string        `json:"title"`
	OriginSession string        `json:"origin_session_id"`
	Worktree      *WorktreeArgs `json:"-"`
}

// OpenProjectFeature tells the hub this desktop resolves an `open` with
// project_id through its own map. Only project ids go to the hub.
const OpenProjectFeature = "operator_open_project"
const OpenWorktreeFeature = "operator_open_worktree"
const OpenOriginFeature = "operator_open_origin"

// maxMappedProjects matches the hub's limit for mapped_projects.
const maxMappedProjects = 256

var skillName = regexp.MustCompile(`^[\w-]{1,128}$`)
var originSessionID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// ParseOpenArgs validates the App's open args and mm's project extensions.
func ParseOpenArgs(raw json.RawMessage) (OpenArgs, bool) {
	var a OpenArgs
	var payload struct {
		*OpenArgs
		Worktree json.RawMessage `json:"worktree"`
		Origin   json.RawMessage `json:"origin_session_id"`
	}
	payload.OpenArgs = &a
	if json.Unmarshal(raw, &payload) != nil {
		return a, false
	}
	if payload.Worktree != nil {
		a.Worktree = new(WorktreeArgs)
		if a.ProjectID == "" || json.Unmarshal(payload.Worktree, a.Worktree) != nil {
			return a, false
		}
	}
	if payload.Origin != nil && (json.Unmarshal(payload.Origin, &a.OriginSession) != nil || !originSessionID.MatchString(a.OriginSession)) {
		return a, false
	}
	switch a.Harness {
	case "pi", "claude", "codex":
	default:
		return a, false
	}
	if (a.Cwd == "") == (a.ProjectID == "") || (a.ProjectID != "" && !remote.ProjectID.MatchString(a.ProjectID)) || utf8.RuneCountInString(a.Prompt) > 64000 || (a.Skill != "" && !skillName.MatchString(a.Skill)) ||
		utf8.RuneCountInString(a.Title) > 256 {
		return a, false
	}
	return a, true
}

// CloseArgs are the operator `close` fallback args.
type CloseArgs struct {
	SessionID string    `json:"session_id"`
	PID       int       `json:"pid"`
	PIDBirth  time.Time `json:"pid_birth"`
}

func (rs *runners) executeOperator(ctx context.Context, r *runner, cmd remote.Command, deadline time.Time) remote.Result {
	if cmd.Kind == "close" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
		if ctx.Err() != nil {
			return fail("execution_failed")
		}
	}
	e := rs.e
	if res, ok := rs.openTeam(ctx, r, cmd); ok {
		return res
	}
	config := e.files.ConfigPath(r.account, r.slug)
	env := map[string]string{"MEGAMIND_CONFIG": config}
	args := cmd.Args
	if len(args) == 0 {
		args = json.RawMessage("null")
	}
	var open OpenArgs
	owner := ""
	if o := cmd.OwnerInput; o != nil && o.Account == e.accountAt(r.account, r.company) && plainSessionField(o.Name, 80) {
		owner = o.Name
	}
	if cmd.Kind == "open" {
		var ok bool
		if open, ok = ParseOpenArgs(args); !ok {
			return fail("invalid_request")
		}
		env["MEGAMIND_OPEN_COMMAND_ID"] = cmd.ID
		env["MEGAMIND_COMPANY"], env["MEGAMIND_ACCOUNT"] = r.slug, r.account
		if open.OriginSession != "" {
			env["MEGAMIND_ORIGIN_SESSION"] = open.OriginSession
		}
		if open.ProjectID != "" {
			cwd, code := e.projectFolder(r.account, r.slug, open.ProjectID)
			if code == "" && open.Worktree != nil {
				gitCtx, cancel := context.WithDeadline(ctx, deadline)
				cwd, code = e.openWorktree(gitCtx, r.account, r.slug, cwd, cmd.ID, *open.Worktree)
				cancel()
			}
			if code != "" {
				return fail(code)
			}
			open.Cwd = cwd
		}
		if hubItemID.MatchString(cmd.Task) {
			if err := e.addTask(startedTask{TaskView: TaskView{ID: cmd.Task}, Command: cmd.ID, Account: r.account, Company: r.slug}); err != nil {
				return fail("local_capacity")
			}
		} else {
			cmd.Task = ""
		}
		e.rememberSessionLaunch(r.account, r.slug, cmd.ID, open, deadline)
		// The frozen App sees only its original open args. mm consumes the
		// project/worktree fields and passes the origin via env.
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(args, &fields) // validated above
		delete(fields, "project_id")
		delete(fields, "worktree")
		delete(fields, "origin_session_id")
		fields["cwd"], _ = json.Marshal(open.Cwd)
		args, _ = json.Marshal(fields)
	}
	event := DeviceCommandEvent{ID: cmd.ID, Kind: cmd.Kind, Company: r.slug, Account: r.account, Args: args,
		ConfigPath: config, Env: env, ExpiresAt: deadline}
	if res, ok := rs.offer(ctx, cmd.ID, "device_command", cmd.Kind, event, time.Until(deadline)); ok {
		return res
	}
	if e.opt.Launcher == nil && e.opt.Desk == nil {
		return fail("unsupported")
	}
	switch cmd.Kind {
	case "open":
		a := open
		if a.Harness != "pi" {
			return fail("unsupported") // only Pi runs headless
		}
		cwd, ok := e.OperatorFolder(r.account, r.slug, a.Cwd)
		if !ok {
			return fail("cwd_not_registered")
		}
		input := a.Prompt
		if a.Skill != "" {
			input = "/skill:" + a.Skill
			if a.Prompt != "" {
				input += " " + a.Prompt
			}
		}
		return rs.launch(r, Launch{CommandID: cmd.ID, Cwd: cwd, ConfigPath: config, Company: r.slug, Account: r.account, Operator: true, Input: input, OriginSession: a.OriginSession, Title: a.Title, OwnerName: owner, Task: cmd.Task})
	case "close":
		var a CloseArgs
		if json.Unmarshal(cmd.Args, &a) != nil || a.SessionID == "" || a.PID < 2 || a.PIDBirth.IsZero() {
			return fail("not_found")
		}
		// The owner's close: whatever opened the session and wherever it
		// runs, when this daemon knows it by the same process.
		if s, err := e.findSession(ctx, strings.ToLower(a.SessionID)); err == nil && s.in.PID == a.PID && s.account == r.account {
			if !e.inReach(s, r.company) {
				return fail("not_found")
			}
			if _, err := e.ownerClose(ctx, s, "hub close", false); err == nil {
				return remote.Result{OK: true}
			}
			return fail("not_closable")
		}
		if e.opt.Launcher == nil {
			return fail("not_found")
		}
		if err := e.opt.Launcher.Stop(ctx, a.PID, a.PIDBirth); err != nil {
			return fail("not_found")
		}
		return remote.Result{OK: true}
	}
	return fail("unsupported")
}

// ErrUnknownCommand is returned for a result nobody waits for.
var ErrUnknownCommand = errors.New("no pending device command with that id")

// AppResult delivers the App's outcome for a device command it handled.
func (e *Engine) AppResult(id string, res remote.Result) error {
	if !res.OK && res.Code == "" {
		res.Code = "execution_failed"
	}
	if res.OK {
		res.Code = ""
	}
	if len(res.Terminal) > 200 || len(res.Code) > 100 {
		return errors.New("result too long")
	}
	e.runners.mu.Lock()
	ch := e.runners.results[id]
	e.runners.mu.Unlock()
	if ch == nil {
		return ErrUnknownCommand
	}
	select {
	case ch <- res:
		return nil
	default:
		return ErrUnknownCommand
	}
}

// InboxFolder resolves an inbox_open target through the local map, with the
// App's gate (inbox-open-target.ts) and canonicalization. It returns the
// folder or a §8 error code.
func (e *Engine) InboxFolder(account, slug, target string) (string, string) {
	e.mu.Lock()
	a := e.st.Accounts[account]
	if a == nil || e.st.Active != account {
		e.mu.Unlock()
		return "", "workspace_profile_mismatch"
	}
	p := a.Prefs[slug]
	var stored string
	code := ""
	switch {
	case p == nil || p.AutoOpen == "off":
		code = "auto_open_off"
	case target == "home" && p.AutoOpen != "all" && p.BaseFolder != "":
		code = "auto_open_off"
	case target == "home":
		stored = p.BaseFolder
		if stored == "" {
			code = "home_not_set"
		}
	default:
		stored = p.Projects[target[len("project:"):]]
		if stored == "" {
			code = "project_not_mapped"
		}
	}
	other := stored != "" && belongsToOther(a, slug, stored)
	e.mu.Unlock()
	if code != "" {
		return "", code
	}
	if other {
		return "", "path_rejected"
	}
	real, err := CanonicalFolder(stored)
	if err != nil || !samePath(real, stored) {
		return "", "path_rejected"
	}
	return real, ""
}

// MappedProjects lists the project ids this company maps to local folders on
// this computer (sorted, capped). The folders themselves never leave it.
func (e *Engine) MappedProjects(account, slug string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []string{}
	a := e.st.Accounts[account]
	if a == nil || e.st.Active != account || a.Prefs[slug] == nil {
		return out
	}
	for id, folder := range a.Prefs[slug].Projects {
		if folder != "" && remote.ProjectID.MatchString(id) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	if len(out) > maxMappedProjects {
		out = out[:maxMappedProjects]
	}
	return out
}

// projectFolder resolves a mapped project folder without the auto-open gate.
func (e *Engine) projectFolder(account, slug, project string) (string, string) {
	e.mu.Lock()
	a := e.st.Accounts[account]
	if a == nil || e.st.Active != account {
		e.mu.Unlock()
		return "", "workspace_profile_mismatch"
	}
	stored := ""
	if p := a.Prefs[slug]; p != nil {
		stored = p.Projects[project]
	}
	other := stored != "" && belongsToOther(a, slug, stored)
	e.mu.Unlock()
	if stored == "" {
		return "", "project_not_mapped"
	}
	real, err := CanonicalFolder(stored)
	if other || err != nil || !samePath(real, stored) {
		return "", "path_rejected"
	}
	return real, ""
}

// OperatorFolder accepts the cwd of an operator `open` only inside a folder
// this company has on this computer (its base folder or a mapped project),
// and not inside another company's folder. It returns the canonical path.
func (e *Engine) OperatorFolder(account, slug, cwd string) (string, bool) {
	real, err := CanonicalFolder(cwd)
	if err != nil {
		return "", false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.st.Accounts[account]
	if a == nil || e.st.Active != account {
		return "", false
	}
	own := false
	for other, p := range a.Prefs {
		for _, f := range append([]string{p.BaseFolder}, mapValues(p.Projects)...) {
			if !within(real, f) {
				continue
			}
			if other != slug {
				return "", false
			}
			own = true
		}
	}
	return real, own
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// within reports path == dir or path inside dir. Like samePath it folds
// case on macOS and Windows.
func within(path, dir string) bool {
	if dir == "" || path == "" {
		return false
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		path, dir = strings.ToLower(path), strings.ToLower(dir)
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func parseHubTime(s string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02 15:04:05.000Z", "2006-01-02 15:04:05Z07:00", time.RFC3339Nano} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
