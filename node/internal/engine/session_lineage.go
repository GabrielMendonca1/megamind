package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"megamind/node/internal/labels"
)

// Sessions opened by other sessions (start_session, hub opens) are visible
// and have a life cycle:
//
//   - mm starts them as terminals of the person's Desk (herdr-core): under the
//     terminal of the session that opened them, in a Desktop space linked to
//     their folder, or in the Desktop's Background group. Headless only when
//     there is no Desk.
//   - The task (prompt) reaches the new session as its first local message,
//     never through argv.
//   - A child that delivered (worked, then stopped) closes after it stays
//     idle for ChildIdleClose (default 30 min). When its origin session
//     closes, an idle child closes at once and a working one when it stops.
//     The person keeps a child by bringing it to a tab. The history stays in
//     the Agent (`pi --session <id>`).
//   - A session another Agent opened by itself, from its shell, closes after
//     the same idle time (session_opener.go). A session the person opened,
//     in any terminal, never closes on its own.

// DefaultChildIdleClose is how long a child that delivered may stay idle.
const DefaultChildIdleClose = 30 * time.Minute

// Visibility of a session for the person.
const (
	VisibilityDesk       = "desktop"    // a herdr-core terminal: Desktop and `hc`
	VisibilityBackground = "background" // started headless by mm
	VisibilityOther      = "other"      // another terminal app
)

// ErrNotClosable means mm cannot end that session's process itself.
var ErrNotClosable = errors.New("session is not in a Desk terminal and was not started by mm")

// ClosedSession is a child mm closed, kept so it can be resumed.
type ClosedSession struct {
	ID       string    `json:"session_id"`
	Label    string    `json:"label"`
	Cwd      string    `json:"cwd"`
	Origin   string    `json:"origin_session_id,omitempty"`
	Reason   string    `json:"reason"` // idle, origin_closed, closed
	ClosedAt time.Time `json:"closed_at"`
	Resume   []string  `json:"resume"`
}

type pendingTask struct {
	account, company, origin, text, title string
	ownerInput                            bool
	ownerName                             string
	id                                    string // of a tracked task (session_results.go)
	until                                 time.Time
}

func (e *Engine) childIdleClose() time.Duration {
	if e.opt.ChildIdleClose == 0 {
		return DefaultChildIdleClose
	}
	return e.opt.ChildIdleClose
}

// ParseChildIdleClose reads MEGAMIND_CHILD_IDLE_CLOSE: a Go duration
// ("30m"), a number of minutes, or off/0 (never close on idle).
func ParseChildIdleClose(v string) (time.Duration, bool) {
	v = strings.TrimSpace(strings.ToLower(v))
	switch v {
	case "":
		return 0, true
	case "off", "0", "never":
		return -1, true
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d, true
	}
	var minutes int
	for _, r := range v {
		if r < '0' || r > '9' || minutes > 100000 {
			return 0, false
		}
		minutes = minutes*10 + int(r-'0')
	}
	return time.Duration(minutes) * time.Minute, minutes > 0
}

// isChild reports whether another session or a hub command opened s for a task.
func (s *localSessionState) isChild() bool { return s.in.Command != "" || s.in.Origin != "" }

// shellChild reports a session outside the Desk that an Agent opened by
// itself, without mm.
func (s *localSessionState) shellChild() bool {
	return s.opener.agent && !s.isChild() && s.terminal == "" && !s.background
}

func (s *localSessionState) openedBy() string {
	switch {
	case s.in.Origin != "" || s.shellChild():
		return "session"
	case s.in.Command != "":
		return "hub"
	}
	return "person"
}

// activity is working, idle or done (a task session that worked and stopped).
func (s *localSessionState) activity() string {
	switch {
	case s.view.Busy:
		return "working"
	case (s.isChild() || s.shellChild()) && s.everBusy:
		return "done"
	}
	return "idle"
}

// The caller holds the store lock.
func (e *Engine) refreshLineageLocked(s *localSessionState) {
	v := &s.view
	v.Origin, v.Command, v.OpenedBy = s.in.Origin, s.in.Command, s.openedBy()
	if s.shellChild() {
		v.Origin = s.opener.origin
	}
	v.Terminal = s.terminal
	switch {
	case s.terminal != "":
		v.Visibility = VisibilityDesk
	case s.background:
		v.Visibility = VisibilityBackground
	default:
		v.Visibility = VisibilityOther
	}
	v.Activity = s.activity()
	v.IdleSince, v.AutoCloseAt, v.Kept = nil, nil, s.kept
	if !s.view.Busy && !s.idleSince.IsZero() {
		idle := s.idleSince.UTC()
		v.IdleSince = &idle
		if at, ok := e.autoCloseAt(s); ok {
			at = at.UTC()
			v.AutoCloseAt = &at
		}
	}
}

// autoCloseAt is when mm closes s on its own, if ever. Store lock held.
func (e *Engine) autoCloseAt(s *localSessionState) (time.Time, bool) {
	if s.shellChild() {
		// Only Pi reports when it works; another client may look idle in the
		// middle of a turn. mm gave it no task, so it need not have worked.
		idle := e.childIdleClose()
		if s.in.Harness != "pi" || s.view.Busy || s.kept || s.closing || s.idleSince.IsZero() || s.knownBirth().IsZero() || idle <= 0 {
			return time.Time{}, false
		}
		return s.idleSince.Add(idle), true
	}
	if !s.isChild() || s.view.Busy || s.kept || s.closing || s.idleSince.IsZero() || !(s.closable()) {
		return time.Time{}, false
	}
	if s.orphan && (s.everBusy || e.opt.Now().Sub(s.opening) > 10*time.Minute) {
		return s.idleSince, true
	}
	if idle := e.childIdleClose(); idle > 0 && s.everBusy {
		return s.idleSince.Add(idle), true
	}
	return time.Time{}, false
}

func (s *localSessionState) closable() bool { return s.terminal != "" || s.background }

// noteBusy records a heartbeat for the life cycle. Store lock held.
func (e *Engine) noteBusyLocked(s *localSessionState, busy bool) {
	if busy {
		s.everBusy = true
		s.idleSince = time.Time{}
	} else if s.idleSince.IsZero() {
		s.idleSince = e.opt.Now()
	}
}

// noteTranscriptLocked: an answer in the transcript means the session
// worked, even when its turn ended before mm saw it busy (a headless Agent
// answers its stdin prompt while it registers). Store lock held.
func (e *Engine) noteTranscriptLocked(s *localSessionState) {
	if s.everBusy || s.view.Busy {
		return
	}
	for _, t := range s.transcript {
		if t.Role == "assistant" {
			s.everBusy = true
			if s.idleSince.IsZero() {
				s.idleSince = e.opt.Now()
			}
			e.refreshLineageLocked(s)
			return
		}
	}
}

// rememberTask keeps a launch prompt until the launched session opens.
func (e *Engine) rememberTask(l Launch) {
	text := strings.TrimSpace(l.Input)
	if text == "" && l.Title == "" {
		return
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.tasks == nil {
		e.sessions.tasks = map[string]pendingTask{}
	}
	now := e.opt.Now()
	for k, t := range e.sessions.tasks {
		if !t.until.After(now) {
			delete(e.sessions.tasks, k)
		}
	}
	if len(e.sessions.tasks) < maxLocalSessions {
		e.sessions.tasks[l.CommandID] = pendingTask{
			account: l.Account, company: l.Company, origin: l.OriginSession,
			text: text, title: oneLine(l.Title, 80), ownerInput: l.OwnerInput, ownerName: l.OwnerName, id: l.Task, until: now.Add(30 * time.Minute),
		}
	}
}

// takeTaskLocked hands the remembered prompt to the session that opened for
// it, as its first local message. Store lock held.
func (e *Engine) takeTaskLocked(s *localSessionState) {
	if s.in.Command == "" {
		return
	}
	t, ok := e.sessions.tasks[s.in.Command]
	if !ok {
		return
	}
	delete(e.sessions.tasks, s.in.Command)
	if !t.until.After(e.opt.Now()) || t.account != s.account || t.origin != s.in.Origin {
		return
	}
	// The title the opener gave names the child unless its Agent named it.
	if t.title != "" && plainSessionField(t.title, 80) && !localSecret(t.title) && s.view.Label == defaultSessionLabel(s.in.Harness, s.project, s.in.Cwd) {
		s.view.Label = t.title
	}
	if t.text == "" {
		return
	}
	// Only personalStart creates these launches. Never promote a session's
	// or a hub's task to owner input, even if it has no live origin.
	if t.ownerInput && t.company == "" && t.origin == "" && s.company == "" {
		if err := e.enqueueOwnerLocked(s, LocalInboxItem{ID: rand.Text(), Body: t.text}); err != nil {
			e.logf("mm: session %s personal prompt: %v", s.in.ID, err)
		}
		return
	}
	// The owner opened this company session through their own agent, and the
	// server says so: it reads like any message they send to it.
	if t.ownerName != "" && t.company != "" && t.company == s.company {
		item := LocalInboxItem{ID: t.id, Body: t.text, FromLabel: t.ownerName}
		if item.ID != "" {
			item.Label = labels.OwnerTask(item.ID, t.ownerName, s.company, s.project)
		} else {
			item.ID = rand.Text()
			item.Label, _, _ = labels.Hub(map[string]any{"kind": "message", "id": item.ID, "author_kind": "person", "author_name": t.ownerName, "project_id": s.project}, s.company)
		}
		if err := e.enqueuePersonLocked(s, item); err != nil {
			e.logf("mm: session %s owner prompt: %v", s.in.ID, err)
		}
		return
	}
	item := LocalInboxItem{ID: t.id, Body: t.text, Task: &LocalTask{Company: t.company}}
	if item.ID == "" {
		item.ID = rand.Text()
	}
	if origin := e.sessions.all[t.origin]; origin != nil && t.origin != "" {
		if err := e.enqueueLocalLocked(origin, s, item); err != nil {
			e.logf("mm: session %s task: %v", s.in.ID, err)
		}
		return
	}
	s.nextItem++
	item.seq = s.nextItem
	item.From, item.CreatedAt = t.origin, e.opt.Now().UTC()
	s.inbox = append(s.inbox, item)
	if s.cursorKey == "" {
		s.cursorKey = rand.Text()
	}
	if err := e.saveLocalInbox(s, s.inbox, s.issued, s.acked); err != nil {
		s.inbox = s.inbox[:len(s.inbox)-1]
		s.nextItem--
		e.logf("mm: session %s task: %v", s.in.ID, err)
		return
	}
	s.signalInbox()
	e.Bus.Publish("local_message", LocalMessageEvent{item.ID, s.in.ID})
}

// launchTaskLabel is taskLabel for a task that goes in as the launch prompt.
func (e *Engine) launchTaskLabel(l Launch) string {
	if l.OwnerName != "" && l.Company != "" {
		_, _, project, _ := e.sessionRouting(l.Cwd)
		return labels.OwnerTask(l.Task, l.OwnerName, l.Company, project)
	}
	item := LocalInboxItem{ID: l.Task, From: l.OriginSession, Task: &LocalTask{Company: l.Company}}
	e.sessions.mu.Lock()
	if origin := e.sessions.all[l.OriginSession]; origin != nil {
		item.FromLabel, item.FromHarness = origin.in.Label, origin.in.Harness
	}
	e.sessions.mu.Unlock()
	return taskLabel(item)
}

func taskLabel(item LocalInboxItem) string {
	return labels.Task(item.ID, item.FromLabel, item.FromHarness, item.From, item.Task.Company, hubItemID.MatchString(item.ID))
}

// launchAgent is the one route for every Agent mm starts (local
// start_session, hub open, inbox_open fallback). It returns the terminal
// handle for the command result.
func (e *Engine) launchAgent(ctx context.Context, l Launch) (string, error) {
	if e.opt.Desk != nil && l.Harness() == "pi" && !e.personaRoot() {
		parent := ""
		if l.OriginSession != "" {
			parent = e.sessionTerminal(ctx, l.OriginSession)
		}
		var labels map[string]string
		if parent == "" {
			// No parent terminal: a Desktop space linked to the folder or
			// project, else the Background group.
			if space, ok := e.offerSessionOpen(ctx, l); ok {
				labels = map[string]string{"herdr.space": space, deskLabelSpace: space}
			} else {
				labels = map[string]string{deskLabelBackground: "1"}
			}
		}
		address, err := e.startInDesk(ctx, l, parent, labels)
		if err == nil {
			return "herdr-core:" + address, nil
		}
		e.logf("mm: %s: Desk launch failed, starting headless: %v", l.CommandID, err)
	}
	if e.opt.Launcher == nil {
		return "", ErrNoLauncher
	}
	e.agentPaths.Lock()
	defer e.agentPaths.Unlock()
	if l.Task != "" {
		// On stdin nothing else says that an agent wrote this, or its id.
		l.Input = e.launchTaskLabel(l) + "\n\n" + l.Input
	}
	return e.opt.Launcher.Start(l)
}

// Harness is the Agent a launch runs; mm only launches Pi.
func (l Launch) Harness() string { return "pi" }

// personaRoot reports a MEGAMIND_HOME whose Agent home is not this user's:
// its Agents stay headless, out of the person's Desk.
func (e *Engine) personaRoot() bool {
	if e.deskAnyRoot {
		return false
	}
	agentHome := e.opt.Layout.AgentHome()
	if agentHome == "" {
		return false
	}
	own, err := os.UserHomeDir()
	return err != nil || !samePath(own, agentHome)
}

func (e *Engine) startInDesk(ctx context.Context, l Launch, parent string, extra map[string]string) (string, error) {
	if !validCommandID(l.CommandID) {
		return "", errors.New("invalid command id")
	}
	exe := "pi"
	if custom := os.Getenv("MEGAMIND_AGENT_COMMAND"); custom != "" {
		exe = custom
	}
	if path, err := exec.LookPath(exe); err == nil {
		exe = path
	}
	env := map[string]string{"MEGAMIND_CONFIG": l.ConfigPath, "MEGAMIND_COMPANY": l.Company, "MEGAMIND_ACCOUNT": l.Account}
	if l.Operator {
		env["MEGAMIND_OPEN_COMMAND_ID"] = l.CommandID
		if l.OriginSession != "" {
			env["MEGAMIND_ORIGIN_SESSION"] = l.OriginSession
		}
	} else {
		env["MEGAMIND_SPAWN_COMMAND"] = l.CommandID
	}
	if home := os.Getenv("MEGAMIND_HOME"); home != "" {
		env["MEGAMIND_HOME"] = home
	}
	labels := map[string]string{deskLabelCommand: l.CommandID}
	if l.OriginSession != "" {
		labels[deskLabelOrigin] = l.OriginSession
	}
	for k, v := range extra {
		labels[k] = v
	}
	argv := []string{exe}
	if runtime.GOOS == "windows" && strings.HasSuffix(strings.ToLower(exe), ".cmd") {
		argv = []string{"cmd.exe", "/d", "/s", "/c", exe}
	}
	if l.Operator {
		// Without a launch prompt over stdin, the task arrives as the first
		// local message once the session opens.
		e.rememberTask(l)
	}
	address, err := e.opt.Desk.Run(ctx, DeskRun{Argv: argv, Cwd: l.Cwd, Env: env, Labels: labels, Parent: parent, OutliveParent: parent != ""})
	if err != nil {
		e.sessions.mu.Lock()
		delete(e.sessions.tasks, l.CommandID)
		e.sessions.mu.Unlock()
		return "", err
	}
	e.sessions.mu.Lock()
	if e.sessions.deskLaunches == nil {
		e.sessions.deskLaunches = map[string]string{}
	}
	if len(e.sessions.deskLaunches) >= maxLocalSessions {
		clear(e.sessions.deskLaunches)
	}
	e.sessions.deskLaunches[l.CommandID] = address
	for _, s := range e.sessions.all {
		if s.in.Command == l.CommandID && s.terminal == "" {
			s.terminal = address
			e.refreshLineageLocked(s)
		}
	}
	e.sessions.mu.Unlock()
	return address, nil
}

// SessionOpenEvent asks the Desktop for a space linked to the folder or
// project of a session mm is about to start without a parent. The Desktop
// answers on POST /v1/device-commands/{id}/result: ok with terminal_handle
// "herdr-space:<space id>", or not ok (no_space) for the Background group.
type SessionOpenEvent struct {
	ID      string `json:"id"`
	Company string `json:"company,omitempty"`
	Account string `json:"account,omitempty"`
	Cwd     string `json:"cwd"`
	Project string `json:"project_id,omitempty"`
	Title   string `json:"title,omitempty"`
	Origin  string `json:"origin_session_id,omitempty"`
}

// HandleSessionOpen is the App handle for SessionOpenEvent.
const HandleSessionOpen = "session_open"

func (e *Engine) offerSessionOpen(ctx context.Context, l Launch) (string, bool) {
	if e.Bus.HandlersFor(HandleSessionOpen) == 0 {
		return "", false
	}
	project := ""
	if l.Company != "" {
		_, _, project, _ = e.sessionRouting(l.Cwd)
	}
	ev := SessionOpenEvent{ID: l.CommandID, Company: l.Company, Account: l.Account, Cwd: l.Cwd, Project: project, Title: oneLine(l.Title, 80), Origin: l.OriginSession}
	res, ok := e.runners.offer(ctx, l.CommandID, HandleSessionOpen, HandleSessionOpen, ev, 5*time.Second)
	if !ok || !res.OK {
		return "", false
	}
	space, found := strings.CutPrefix(res.Terminal, "herdr-space:")
	if !found || space == "" || len(space) > 128 || !plainSessionField(space, 128) {
		return "", false
	}
	return space, true
}

// sessionTerminal is the Desk terminal of a session, found now if needed.
func (e *Engine) sessionTerminal(ctx context.Context, id string) string {
	e.sessions.mu.Lock()
	s := e.sessions.all[strings.ToLower(id)]
	var address string
	if s != nil {
		address = s.terminal
	}
	e.sessions.mu.Unlock()
	if s == nil || address != "" {
		return address
	}
	e.resolveTerminals(ctx, true)
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	return s.terminal
}

// classifySessions marks the children mm started headless (the host record
// may appear just after the Agent registers), resolves Desk terminals and
// finds who opened the rest.
func (e *Engine) classifySessions(ctx context.Context, now bool) {
	if owner, ok := e.opt.Launcher.(launchOwner); ok {
		type check struct {
			s     *localSessionState
			pid   int
			birth time.Time
		}
		var todo []check
		e.sessions.mu.Lock()
		for _, s := range e.sessions.all {
			if s.in.Command != "" && !s.background && s.terminal == "" && !s.knownBirth().IsZero() {
				todo = append(todo, check{s, s.in.PID, s.knownBirth()})
			}
		}
		e.sessions.mu.Unlock()
		for _, c := range todo {
			if e.ownsProcess(ctx, owner, c.pid, c.birth) {
				e.sessions.mu.Lock()
				c.s.background = true
				e.refreshLineageLocked(c.s)
				e.sessions.mu.Unlock()
			}
		}
	}
	e.resolveTerminals(ctx, now)
	e.findOpeners(ctx)
}

// ownsProcess: the launcher started pid or one of its parents (the Agent's
// launcher process runs the session in a child process).
func (e *Engine) ownsProcess(ctx context.Context, owner launchOwner, pid int, birth time.Time) bool {
	for range 4 {
		if pid <= 1 || birth.IsZero() {
			return false
		}
		if owner.Owns(ctx, pid, birth) {
			return true
		}
		if e.opt.ProcessParent != nil {
			pid, birth = e.opt.ProcessParent(pid), time.Time{}
			if e.opt.SessionProcessBirth != nil {
				birth, _ = e.opt.SessionProcessBirth(ctx, pid)
			}
			continue
		}
		check, cancel := context.WithTimeout(ctx, time.Second)
		p, err := lookupProcess(check, pid)
		cancel()
		if err != nil || p.parent <= 1 {
			return false
		}
		check, cancel = context.WithTimeout(ctx, time.Second)
		parent, err := lookupProcess(check, p.parent)
		cancel()
		if err != nil {
			return false
		}
		pid, birth = p.parent, parent.birth
	}
	return false
}

// resolveTerminals finds the Desk terminal of each session that has none:
// the terminal mm started for its command, its client's hint, or the
// terminal whose program is the session's process or one of its parents.
// Unresolved sessions are retried at most once a minute unless now is set.
func (e *Engine) resolveTerminals(ctx context.Context, now bool) {
	if e.opt.Desk == nil {
		return
	}
	type pending struct {
		s       *localSessionState
		pid     int
		hint    string
		command string
	}
	var todo []pending
	e.sessions.mu.Lock()
	for _, s := range e.sessions.all {
		select {
		case <-s.ready:
		default:
			continue
		}
		if s.terminal != "" || (!now && e.opt.Now().Sub(s.deskChecked) < time.Minute) {
			continue
		}
		s.deskChecked = e.opt.Now()
		todo = append(todo, pending{s, s.in.PID, s.in.Terminal, s.in.Command})
	}
	e.sessions.mu.Unlock()
	if len(todo) == 0 {
		return
	}
	list, err := e.opt.Desk.List(ctx)
	if err != nil {
		return
	}
	byPID := map[int]string{}
	byAddress := map[string]DeskTerminal{}
	byCommand := map[string]string{}
	for _, t := range list {
		if t.State != "live" || !deskAddress.MatchString(t.Address) {
			continue
		}
		byAddress[t.Address] = t
		if t.PID > 0 {
			byPID[t.PID] = t.Address
		}
		if t.Foreground != nil && t.Foreground.PID > 0 {
			if _, taken := byPID[t.Foreground.PID]; !taken {
				byPID[t.Foreground.PID] = t.Address
			}
		}
		if c := t.Labels[deskLabelCommand]; c != "" {
			byCommand[c] = t.Address
		}
	}
	for _, p := range todo {
		address := byCommand[p.command]
		if address == "" || p.command == "" {
			address = e.terminalOfProcess(ctx, p.pid, byPID, e.otherAgents(p.s))
		}
		if address == "" {
			continue
		}
		e.sessions.mu.Lock()
		if e.sessions.all[p.s.in.ID] == p.s && p.s.terminal == "" {
			p.s.terminal = address
			p.s.kept = deskKept(byAddress[address])
			e.refreshLineageLocked(p.s)
		}
		e.sessions.mu.Unlock()
	}
}

// terminalOfProcess walks up from pid (at most 8 parents) to a terminal's
// program. It stops at another session's Agent: a session that Agent runs from
// its shell is not in its terminal, and closing one must not end the other.
func (e *Engine) terminalOfProcess(ctx context.Context, pid int, byPID map[int]string, agents map[int]string) string {
	for range 8 {
		if pid <= 1 || agents[pid] != "" {
			return ""
		}
		if address, ok := byPID[pid]; ok {
			return address
		}
		if e.opt.ProcessParent == nil {
			check, cancel := context.WithTimeout(ctx, time.Second)
			p, err := lookupProcess(check, pid)
			cancel()
			if err != nil {
				return ""
			}
			pid = p.parent
		} else {
			pid = e.opt.ProcessParent(pid)
		}
	}
	return ""
}

// deskKept: the person kept the terminal as a tab (keep as tab, or moved it
// to another space), or marked it to keep.
func deskKept(t DeskTerminal) bool {
	space := t.Labels["herdr.space"]
	return t.Labels[deskLabelKeep] != "" || (space != "" && space != t.Labels[deskLabelSpace])
}

// refreshKept reads which Desk terminals the person kept (brought to a tab).
func (e *Engine) refreshKept(ctx context.Context) {
	if e.opt.Desk == nil {
		return
	}
	any := false
	e.sessions.mu.Lock()
	for _, s := range e.sessions.all {
		if s.terminal != "" && s.isChild() {
			any = true
			break
		}
	}
	e.sessions.mu.Unlock()
	if !any {
		return
	}
	list, err := e.opt.Desk.List(ctx)
	if err != nil {
		return
	}
	byAddress := map[string]DeskTerminal{}
	for _, t := range list {
		byAddress[t.Address] = t
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	for _, s := range e.sessions.all {
		if s.terminal == "" {
			continue
		}
		if t, ok := byAddress[s.terminal]; ok {
			s.kept = deskKept(t)
			e.refreshLineageLocked(s)
		}
	}
}

// sweepChildren closes the children whose time came. Called by the sweep.
func (e *Engine) sweepChildren(ctx context.Context) {
	now := e.opt.Now()
	var due []*localSessionState
	reasons := map[*localSessionState]string{}
	e.sessions.mu.Lock()
	for _, s := range e.sessions.all {
		select {
		case <-s.ready:
		default:
			continue
		}
		if s.in.Origin != "" && !s.orphan && e.sessions.all[s.in.Origin] == nil && now.Sub(s.opening) > 5*time.Second {
			s.orphan = true
		}
		e.refreshLineageLocked(s)
		if at, ok := e.autoCloseAt(s); ok && !now.Before(at) {
			s.closing = true
			due = append(due, s)
			reasons[s] = "idle"
			if s.orphan {
				reasons[s] = "origin_closed"
			}
		}
	}
	e.sessions.mu.Unlock()
	for _, s := range due {
		if err := e.closeChild(ctx, s, reasons[s]); err != nil {
			e.logf("mm: close child session %s: %v", s.in.ID, err)
			e.sessions.mu.Lock()
			s.closing = false
			s.kept = true // do not retry every sweep; the person can still close it
			e.sessions.mu.Unlock()
		}
	}
}

// errSeenByPerson: the person attached to a session an Agent opened.
var errSeenByPerson = errors.New("someone attached to its tmux session, or mm could not check")

// closeChild closes a session whose time came.
func (e *Engine) closeChild(ctx context.Context, s *localSessionState, reason string) error {
	if !e.stillUnseen(ctx, s) {
		return errSeenByPerson
	}
	return e.closeOpened(ctx, s, reason)
}

// closeOpened is closeAgent, and for a session an Agent opened from its shell
// it ends the Agent's process: no terminal of the person shows it.
func (e *Engine) closeOpened(ctx context.Context, s *localSessionState, reason string) error {
	err := e.closeAgent(ctx, s, reason)
	e.sessions.mu.Lock()
	shell := s.shellChild()
	e.sessions.mu.Unlock()
	if !errors.Is(err, ErrNotClosable) || !shell {
		return err
	}
	if err := e.terminateSession(ctx, s); err != nil {
		return err
	}
	e.Bus.Publish("local_session_closed", e.recordClosed(s, reason))
	e.removeSession(ctx, s)
	return nil
}

// markOrphansLocked flags the children of a closing session. Store lock held.
func (e *Engine) markOrphansLocked(parent string) {
	for _, s := range e.sessions.all {
		if s.in.Origin == parent {
			s.orphan = true
		}
	}
}

// closeAgent ends a session's Agent: its Desk terminal, or the headless
// Agent mm started. The history stays resumable.
func (e *Engine) closeAgent(ctx context.Context, s *localSessionState, reason string) error {
	e.sessions.mu.Lock()
	terminal, background := s.terminal, s.background
	e.sessions.mu.Unlock()
	switch {
	case terminal != "" && e.opt.Desk != nil:
		if err := e.opt.Desk.Kill(ctx, terminal); err != nil && !errors.Is(err, ErrDeskNotFound) {
			return err
		}
	case background && e.opt.Launcher != nil:
		if err := e.opt.Launcher.Stop(ctx, s.in.PID, s.knownBirth()); err != nil {
			return err
		}
	default:
		return ErrNotClosable
	}
	e.Bus.Publish("local_session_closed", e.recordClosed(s, reason))
	e.removeSession(ctx, s)
	return nil
}

func resumeArgv(s *localSessionState) []string {
	if s.in.Harness == "pi" {
		return []string{"pi", "--session", s.in.ID}
	}
	return nil
}

// ErrNotYourChild refuses an agent closing a session it did not open.
var ErrNotYourChild = errors.New("a session closes only the sessions it opened")

// CloseLocalSession closes a session on the person's request (the Desktop's
// close button) or its origin's (stop_session with from set).
func (e *Engine) CloseLocalSession(ctx context.Context, id, from string) (ClosedSession, error) {
	s, err := e.findSession(ctx, strings.ToLower(id))
	if err != nil {
		return ClosedSession{}, err
	}
	if from != "" {
		if e.otherOwner(s, strings.ToLower(from)) {
			return ClosedSession{}, ErrNotYourSession
		}
		e.sessions.mu.Lock()
		e.refreshLineageLocked(s)
		origin := s.view.Origin
		e.sessions.mu.Unlock()
		if !strings.EqualFold(origin, from) {
			return ClosedSession{}, ErrNotYourChild
		}
	}
	e.resolveTerminals(ctx, true)
	if from != "" {
		e.sessions.mu.Lock()
		s.gone = goneStopped
		e.sessions.mu.Unlock()
	}
	if err := e.closeOpened(ctx, s, "closed"); err != nil {
		e.sessions.mu.Lock()
		s.gone = ""
		e.sessions.mu.Unlock()
		return ClosedSession{}, err
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	for _, c := range e.sessions.closed {
		if c.ID == s.in.ID {
			return c, nil
		}
	}
	return ClosedSession{}, nil
}

// SurfacedSession is what the Desktop opens in a tab for a background session.
type SurfacedSession struct {
	ID   string   `json:"session_id"`
	Cwd  string   `json:"cwd"`
	Argv []string `json:"argv"`
}

// SurfaceLocalSession stops a headless session so the Desktop can resume it
// in a normal tab with the returned argv.
func (e *Engine) SurfaceLocalSession(ctx context.Context, id string) (SurfacedSession, error) {
	s, err := e.findSession(ctx, strings.ToLower(id))
	if err != nil {
		return SurfacedSession{}, err
	}
	e.sessions.mu.Lock()
	background, terminal := s.background, s.terminal
	e.sessions.mu.Unlock()
	if !background || terminal != "" || s.in.Harness != "pi" {
		return SurfacedSession{}, ErrNotClosable
	}
	if err := e.closeAgent(ctx, s, "surfaced"); err != nil {
		return SurfacedSession{}, err
	}
	return SurfacedSession{ID: s.in.ID, Cwd: s.in.Cwd, Argv: resumeArgv(s)}, nil
}

// LocalSessionList is GET /v1/local/sessions.
type LocalSessionList struct {
	Items  []LocalSession  `json:"items"`
	Closed []ClosedSession `json:"recently_closed"`
}

func (e *Engine) LocalSessionList() LocalSessionList {
	return e.localSessionList(nil)
}

// LocalSessionListFor is the list as the session viewer sees it: sessions of
// another account carry other_account.
func (e *Engine) LocalSessionListFor(ctx context.Context, viewer string) (LocalSessionList, error) {
	s, err := e.findSession(ctx, strings.ToLower(viewer))
	if err != nil {
		return LocalSessionList{}, err
	}
	return e.localSessionList(s), nil
}

func (e *Engine) localSessionList(viewer *localSessionState) LocalSessionList {
	out := LocalSessionList{Items: e.localSessionsFor(viewer)}
	e.sessions.mu.Lock()
	out.Closed = append([]ClosedSession{}, e.sessions.closed...)
	e.sessions.mu.Unlock()
	return out
}

// sortChildrenAfterParents orders sessions as a tree: each child right after
// its origin (stable by id otherwise).
func sortChildrenAfterParents(list []LocalSession) []LocalSession {
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	present := map[string]bool{}
	for _, s := range list {
		present[s.ID] = true
	}
	children := map[string][]LocalSession{}
	var roots []LocalSession
	for _, s := range list {
		if s.Origin != "" && present[s.Origin] && s.Origin != s.ID {
			children[s.Origin] = append(children[s.Origin], s)
		} else {
			roots = append(roots, s)
		}
	}
	out := make([]LocalSession, 0, len(list))
	seen := map[string]bool{}
	var walk func(LocalSession, int)
	walk = func(s LocalSession, depth int) {
		if seen[s.ID] {
			return
		}
		seen[s.ID] = true
		s.Depth = depth
		out = append(out, s)
		for _, c := range children[s.ID] {
			walk(c, depth+1)
		}
	}
	for _, r := range roots {
		walk(r, 0)
	}
	for _, s := range list { // cycles
		walk(s, 0)
	}
	return out
}
