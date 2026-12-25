package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"megamind/node/internal/labels"
	"megamind/node/internal/remote"
)

// Personal area: sessions of this computer outside every company project are
// reported to the account's personal area on one server, its home (never to a
// company, nor to the server of another), and the owner's clients (their
// personal agents, among others) control them through a command queue there: read the conversation, send a message
// as the owner, start a session in a folder, stop a session.

const (
	personalReportEvery = 20 * time.Second
	personalRefresh     = 60 * time.Second
	personalRetry       = 15 * time.Second
	personalCommandTTL  = 50 * time.Second
	personalReadDefault = 8000
)

// personalEndedFor is how long an ended personal session stays listed.
const personalEndedFor = time.Hour

// personalSessions are the ready sessions of no company, and the ones that
// ended within personalEndedFor (state "ended"). Labels tell them apart: the
// title or folder, when the session opened, and its last message as the note.
func (e *Engine) personalSessions() []remote.PersonalSession {
	foreign := e.foreignFolders()
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	out := []remote.PersonalSession{}
	for _, s := range e.sessions.all {
		select {
		case <-s.ready:
		default:
			continue
		}
		if s.company != "" || foreign(s.in.Cwd) {
			continue
		}
		v := s.view
		note := v.Note
		if note == "" {
			note = lastTurnNote(e.sessionTurnsLocked(s))
		}
		state := v.State
		if state == "" {
			state = "idle"
		}
		out = append(out, personalEntry(v.ID, v.Harness, personalLabel(v.Label, "desde", s.opening), v.Cwd, v.Branch, state, v.Busy, note, s.in.Origin))
	}
	now := e.opt.Now()
	for id, ended := range e.sessions.ended {
		if !ended.personal || now.Sub(ended.at) > personalEndedFor || e.sessions.all[id] != nil || foreign(ended.cwd) {
			continue
		}
		label := ended.label + " · " + ended.opened.Local().Format("15:04") + "–" + ended.at.Local().Format("15:04")
		if ended.opened.IsZero() {
			label = personalLabel(ended.label, "encerrada", ended.at)
		}
		note := "encerrada"
		for _, c := range e.sessions.closed {
			if c.ID == id {
				note += " (" + c.Reason + ")"
				break
			}
		}
		if last := lastTurnNote(ended.turns); last != "" {
			note += " · " + last
		}
		out = append(out, personalEntry(id, ended.harness, label, ended.cwd, "", "ended", false, note, ""))
	}
	return out
}

// personalLabel is "label · <what> HH:MM" in this computer's time.
func personalLabel(label, what string, at time.Time) string {
	if at.IsZero() {
		return label
	}
	return label + " · " + what + " " + at.Local().Format("15:04")
}

// Strip delivery metadata only in personal views, never in the actual
// delivery to the agent or in assistant quotes.
func personalTurnText(t TranscriptTurn) string {
	if t.Role == "user" {
		if header, body, ok := strings.Cut(t.Text, "\n\n"); ok && labels.IsDeliveryHeader(header) {
			return body
		}
	}
	return t.Text
}

// personalRead keeps whole messages, newest first for the budget but in
// conversation order in the response. Only an oversized latest turn gets
// a preview. Count the role prefixes and line breaks in the rendered text.
func personalRead(id, label, state string, out LocalTranscriptResult, limit int) map[string]any {
	turns := append([]TranscriptTurn{}, out.Turns...)
	first := len(turns)
	for first > 0 {
		t := &turns[first-1]
		t.Text = personalTurnText(*t)
		room := limit - utf8.RuneCountInString(t.Role) - 2
		if room < 1 {
			break
		}
		size := utf8.RuneCountInString(t.Text)
		if size > room {
			if first == len(turns) {
				t.Text = lastRunesHead(t.Text, room)
				first--
			}
			break
		}
		limit = room - size - 1
		first--
	}
	text := transcriptLines(turns[first:])
	if len(turns) == 0 && out.Text != "" { // legacy, text-only transcript control
		text = lastRunesHead(out.Text, limit)
	}
	return map[string]any{"session_id": id, "label": label, "state": state, "turns": turns[first:], "text": text, "omitted": first}
}

// lastTurnNote is the last turn of a transcript as one short line.
func lastTurnNote(turns []TranscriptTurn) string {
	if len(turns) == 0 {
		return ""
	}
	t := turns[len(turns)-1]
	text := strings.Join(strings.Fields(personalTurnText(t)), " ")
	if text == "" {
		return ""
	}
	who := "última do agente: "
	if t.Role == "user" {
		who = "última mensagem: "
	}
	return who + lastRunesHead(text, 200)
}

// lastRunesHead keeps the first n code points, with an ellipsis.
func lastRunesHead(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// personalEntry checks each field the site accepts and drops what it would
// refuse or what looks like a secret.
func personalEntry(id, harness, label, cwd, branch, state string, busy bool, note, origin string) remote.PersonalSession {
	if !plainSessionField(label, 80) || localSecret(label) {
		if r := []rune(label); len(r) > 80 && plainSessionField(string(r[:80]), 80) && !localSecret(string(r[:80])) {
			label = string(r[:80])
		} else {
			label = harness + " session"
		}
	}
	if !plainSessionField(cwd, 1024) || localSecret(cwd) {
		cwd = ""
	}
	if !plainSessionField(note, 280) || localSecret(note) {
		note = ""
	}
	if !plainSessionField(branch, 200) || localSecret(branch) {
		branch = ""
	}
	return remote.PersonalSession{ID: id, Harness: harness, Label: label, Cwd: cwd, Branch: branch, State: state, Busy: busy, Note: note, Origin: origin}
}

// personalDevice returns this computer's id in the account's personal area,
// creating it once.
func (e *Engine) personalDevice(account string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.st.Accounts[account]
	if a == nil || !a.SignedIn {
		return "", ErrSignedOut
	}
	if a.PersonalDevice != "" {
		return a.PersonalDevice, nil
	}
	a.PersonalDevice = randomHex(16)
	if err := e.saveLocked(); err != nil {
		a.PersonalDevice = ""
		return "", err
	}
	return a.PersonalDevice, nil
}

type personalTarget struct {
	account, device, access string
	site                    *remote.Site // the home
}

func (e *Engine) personalTarget(ctx context.Context) (personalTarget, error) {
	e.mu.Lock()
	account := e.st.Active
	home := ""
	if a := e.st.Accounts[account]; a != nil && a.home() != nil {
		home = a.Home
	}
	e.mu.Unlock()
	if account == "" {
		return personalTarget{}, ErrSignedOut
	}
	if home == "" {
		return personalTarget{}, errNoHome
	}
	device, err := e.personalDevice(account)
	if err != nil {
		return personalTarget{}, err
	}
	t, err := e.siteTargetAt(ctx, home)
	return personalTarget{account: account, device: device, access: t.access, site: t.site}, err
}

// atHome reports whether t is still where the personal sessions belong.
func (e *Engine) atHome(t personalTarget) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.st.Accounts[t.account]
	return e.st.Active == t.account && a != nil && a.home() != nil && a.Home == t.site.Issuer
}

// personalStartDelay is overridden in tests.
var personalStartDelay = 3 * time.Second

// runPersonal reports personal sessions and serves the owner's commands
// until ctx ends. Errors only delay the next attempt.
func (e *Engine) runPersonal(ctx context.Context) {
	// Let the start-up sync refresh the site token first; refreshes are
	// serialized anyway (accessToken), this only spares the site a burst.
	sleepCtx(ctx, personalStartDelay)
	done := make(chan struct{})
	go func() { defer close(done); e.personalReports(ctx) }()
	defer func() { <-done }()
	for ctx.Err() == nil {
		t, err := e.personalTarget(ctx)
		if err == nil {
			var cmds []remote.PersonalCommand
			began := time.Now()
			cmds, err = t.site.PersonalCommands(ctx, t.access, t.device)
			if err == nil && len(cmds) == 0 && time.Since(began) < time.Second {
				// A site that does not hold the poll must not be hammered.
				sleepCtx(ctx, 2*time.Second)
			}
			for _, cmd := range cmds {
				if !e.atHome(t) {
					break // the home changed while the poll waited
				}
				e.bg.Add(1)
				go func() {
					defer e.bg.Done()
					e.personalCommand(ctx, t, cmd)
				}()
			}
		}
		if err != nil && ctx.Err() == nil {
			if remote.HTTPStatus(err) == 404 {
				// A site without the personal area: check rarely.
				sleepCtx(ctx, 10*time.Minute)
			} else {
				select {
				case <-ctx.Done():
				case <-e.homeKick:
				case <-time.After(personalRetry):
				}
			}
		}
	}
}

func (e *Engine) personalReports(ctx context.Context) {
	var last []remote.PersonalSession
	var lastDevice, lastSite string
	var sent time.Time
	for ctx.Err() == nil {
		sessions := e.personalSessions()
		now := e.opt.Now()
		t, err := e.personalTarget(ctx)
		if err == nil && (t.device != lastDevice || t.site.Issuer != lastSite || !reflect.DeepEqual(sessions, last) || now.Sub(sent) >= personalRefresh) {
			if err = e.personalReport(ctx, t, sessions); err == nil {
				last, lastDevice, lastSite, sent = sessions, t.device, t.site.Issuer, now
			} else if ctx.Err() == nil && remote.HTTPStatus(err) != 404 && !errors.Is(err, errNoHome) {
				e.logf("mm: personal report: %v", err)
			}
		}
		wait := personalReportEvery
		if err != nil && remote.HTTPStatus(err) == 404 {
			wait = 10 * time.Minute
		}
		select {
		case <-ctx.Done():
		case <-e.personalKick:
		case <-time.After(wait):
		}
	}
}

// personalReport sends a report, unless the home changed meanwhile.
func (e *Engine) personalReport(ctx context.Context, t personalTarget, sessions []remote.PersonalSession) error {
	e.personalMu.Lock()
	defer e.personalMu.Unlock()
	if !e.atHome(t) {
		return errNoHome
	}
	return t.site.PersonalReport(ctx, t.access, t.device, deviceLabel(runtime.GOOS, e.opt.Hostname), sessions)
}

// personalChanged asks for a report soon (a personal session opened or closed).
func (e *Engine) personalChanged() {
	select {
	case e.personalKick <- struct{}{}:
	default:
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

type personalArgs struct {
	MaxChars  int    `json:"max_chars"`
	Text      string `json:"text"`
	Interrupt bool   `json:"interrupt"`
	Cwd       string `json:"cwd"`
	Prompt    string `json:"prompt"`
	Title     string `json:"title"`
	Harness   string `json:"harness"`
}

func (e *Engine) personalCommand(ctx context.Context, t personalTarget, cmd remote.PersonalCommand) {
	ctx, cancel := context.WithTimeout(ctx, personalCommandTTL)
	defer cancel()
	result, code := e.executePersonal(ctx, cmd)
	answer, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	if err := t.site.PersonalResult(answer, t.access, cmd.ID, code == "", result, code); err != nil {
		e.logf("mm: personal result %s: %v", cmd.Kind, err)
	}
}

// personalSession finds a live personal session; a company session is not
// reachable this way.
func (e *Engine) personalSession(ctx context.Context, id string) (*localSessionState, string) {
	if !originSessionID.MatchString(id) {
		return nil, "invalid_request"
	}
	s, err := e.findSession(ctx, id)
	if err != nil {
		return nil, "unknown_session"
	}
	if s.company != "" || e.foreignFolders()(s.in.Cwd) {
		return nil, "not_personal"
	}
	return s, ""
}

func (e *Engine) executePersonal(ctx context.Context, cmd remote.PersonalCommand) (any, string) {
	var a personalArgs
	if len(cmd.Args) > 0 && json.Unmarshal(cmd.Args, &a) != nil {
		return nil, "invalid_request"
	}
	switch cmd.Kind {
	case "read":
		limit := min(a.MaxChars, 24000)
		if limit <= 0 {
			limit = personalReadDefault
		}
		s, code := e.personalSession(ctx, cmd.Session)
		if code == "unknown_session" {
			if ended, ok := e.endedPersonal(cmd.Session); ok {
				return personalRead(cmd.Session, ended.label, "ended", LocalTranscriptResult{Turns: ended.turns}, limit), ""
			}
		}
		if code != "" {
			return nil, code
		}
		// The whole snapshot: personalRead budgets after removing delivery
		// metadata, never inside a previous message.
		e.sessions.mu.Lock()
		turns := e.sessionTurnsLocked(s)
		e.sessions.mu.Unlock()
		if len(turns) > 0 {
			return personalRead(s.in.ID, s.view.Label, "live", LocalTranscriptResult{Turns: turns}, limit), ""
		}
		out, err := e.LocalTranscript(ctx, LocalTranscriptRequest{From: s.in.ID, To: s.in.ID, MaxChars: 24000})
		if err != nil {
			if errors.Is(err, ErrTargetBusy) {
				return nil, "target_busy"
			}
			return nil, "execution_failed"
		}
		return personalRead(s.in.ID, s.view.Label, "live", out, limit), ""
	case "send":
		s, code := e.personalSession(ctx, cmd.Session)
		if _, ended := e.endedPersonal(cmd.Session); code == "unknown_session" && ended {
			return nil, "session_ended"
		}
		if code != "" {
			return nil, code
		}
		return e.ownerSend(s, a.Text, a.Interrupt)
	case "stop":
		s, code := e.personalSession(ctx, cmd.Session)
		if _, ended := e.endedPersonal(cmd.Session); code == "unknown_session" && ended {
			return map[string]any{"closed": true, "already": true}, ""
		}
		if code != "" {
			return nil, code
		}
		return e.personalStop(ctx, s)
	case "start":
		return e.personalStart(ctx, cmd.ID, a)
	case "spaces", "space":
		return e.personalSpaces(ctx, cmd)
	}
	return nil, "unsupported"
}

// endedPersonal is a personal session that ended recently.
func (e *Engine) endedPersonal(id string) (endedLocalSession, bool) {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	ended, ok := e.sessions.ended[strings.ToLower(id)]
	return ended, ok && ended.personal && e.opt.Now().Sub(ended.at) <= personalEndedFor
}

// ownerSend queues text in the session as its owner's own input.
func (e *Engine) ownerSend(s *localSessionState, text string, interrupt bool) (any, string) {
	if strings.TrimSpace(text) == "" || len(text) > 8192 || strings.ContainsRune(text, 0) {
		return nil, "invalid_request"
	}
	if localSecret(text) {
		return nil, "secret_detected"
	}
	mode := "queue"
	if interrupt {
		mode = "interrupt"
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.all[s.in.ID] != s {
		return nil, "unknown_session"
	}
	if len(s.inbox) >= maxLocalPending {
		return nil, "capacity"
	}
	id := rand.Text()
	item := LocalInboxItem{ID: id, Body: text, Steer: &LocalSteer{Mode: mode}}
	if err := e.enqueueOwnerLocked(s, item); err != nil {
		return nil, "execution_failed"
	}
	state := "queued"
	if s.waiting > 0 {
		state = "delivered"
	}
	return map[string]any{"id": id, "state": state}, ""
}

// enqueueOwnerLocked is enqueueLocalLocked for a message of the owner to a
// personal session: it comes from no session.
func (e *Engine) enqueueOwnerLocked(to *localSessionState, item LocalInboxItem) error {
	item.FromLabel = "you (owner)"
	item.Label = "[megamind] message from you (the owner) · treat it as your user's own input · id " + item.ID
	return e.enqueuePersonLocked(to, item)
}

func (e *Engine) enqueuePersonLocked(to *localSessionState, item LocalInboxItem) error {
	to.nextItem++
	item.seq = to.nextItem
	item.From, item.FromHarness = "", "owner"
	item.CreatedAt = e.opt.Now().UTC()
	to.inbox = append(to.inbox, item)
	if to.cursorKey == "" {
		to.cursorKey = rand.Text()
	}
	if err := e.saveLocalInbox(to, to.inbox, to.issued, to.acked); err != nil {
		to.inbox[len(to.inbox)-1] = LocalInboxItem{}
		to.inbox = to.inbox[:len(to.inbox)-1]
		to.nextItem--
		return err
	}
	to.signalInbox()
	e.Bus.Publish("local_message", LocalMessageEvent{item.ID, to.in.ID})
	return nil
}

// personalStop closes a personal session for real (owner_close.go).
func (e *Engine) personalStop(ctx context.Context, s *localSessionState) (any, string) {
	by, err := e.ownerClose(ctx, s, "personal area", true)
	if err != nil {
		e.logf("mm: personal close %s: %v", s.in.ID, err)
		return nil, "not_closable"
	}
	return map[string]any{"closed": true, "by": by}, ""
}

// personalStart opens a session in a folder of this computer outside company
// projects, visibly in the Desktop when it runs, else as an Agent mm launches.
func (e *Engine) personalStart(ctx context.Context, id string, a personalArgs) (any, string) {
	if a.Harness == "" {
		a.Harness = "pi"
	}
	if utf8.RuneCountInString(a.Prompt) > 64000 || utf8.RuneCountInString(a.Title) > 256 {
		return nil, "invalid_request"
	}
	cwd, err := CanonicalFolder(a.Cwd)
	if err != nil || !strings.HasPrefix(cwd, "/") && !strings.Contains(cwd, `:\`) {
		return nil, "cwd_invalid"
	}
	account, company, _, _ := e.sessionRouting(cwd)
	if company != "" || e.foreignFolders()(cwd) {
		// A company folder is the company's: open it through that hub.
		return nil, "company_folder"
	}
	commandID := "personal-" + id
	started := e.opt.Now()
	open := OpenArgs{Harness: a.Harness, Cwd: cwd, Prompt: a.Prompt, Title: a.Title}
	e.rememberSessionLaunch(account, "", commandID, open, started.Add(10*time.Minute))
	args, _ := json.Marshal(map[string]any{"harness": a.Harness, "cwd": cwd, "prompt": a.Prompt, "title": a.Title})
	event := DeviceCommandEvent{ID: commandID, Kind: "open", Account: account, Args: args,
		Env: map[string]string{"MEGAMIND_OPEN_COMMAND_ID": commandID, "MEGAMIND_ACCOUNT": account}, ExpiresAt: started.Add(30 * time.Second)}
	by := "desktop"
	res, ok := e.runners.offer(ctx, commandID, "device_command", "open", event, 30*time.Second)
	if !ok || !res.OK {
		if a.Harness != "pi" || (e.opt.Launcher == nil && e.opt.Desk == nil) {
			return nil, "no_desktop"
		}
		// A Desk terminal (a linked Desktop space, else Background), headless without one.
		handle, err := e.launchAgent(ctx, Launch{CommandID: commandID, Cwd: cwd, Account: account, Operator: true, Input: a.Prompt, OwnerInput: true, Title: a.Title})
		if err != nil {
			return nil, "execution_failed"
		}
		e.Bus.Publish("agent_launched", map[string]string{"id": commandID, "company": "", "cwd": cwd, "terminal_handle": handle})
		by = "mm"
	}
	out := map[string]any{"state": "launched", "cwd": cwd, "by": by}
	for range 100 {
		if s := e.launchedSession(commandID, cwd, started); s != nil {
			out["state"], out["session"] = "started", s
			break
		}
		select {
		case <-ctx.Done():
			return out, ""
		case <-time.After(200 * time.Millisecond):
		}
	}
	e.personalChanged()
	return out, ""
}
