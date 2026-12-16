package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"megamind/node/internal/remote"
)

// Personal area: sessions of this computer outside every company project are
// reported to the account's personal area on the site (never to a company
// hub), and the owner's clients (the Duet connector, among others) control
// them through a command queue there: read the conversation, send a message
// as the owner, start a session in a folder, stop a session.

const (
	personalReportEvery = 20 * time.Second
	personalRefresh     = 60 * time.Second
	personalRetry       = 15 * time.Second
	personalCommandTTL  = 50 * time.Second
	personalReadDefault = 8000
)

// personalSessions are the ready sessions of no company.
func (e *Engine) personalSessions() []remote.PersonalSession {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	out := []remote.PersonalSession{}
	for _, s := range e.sessions.all {
		select {
		case <-s.ready:
		default:
			continue
		}
		if s.company != "" {
			continue
		}
		v := s.view
		label := v.Label
		if !plainSessionField(label, 80) || localSecret(label) {
			label = v.Harness + " session"
		}
		cwd := v.Cwd
		if !plainSessionField(cwd, 1024) || localSecret(cwd) {
			cwd = ""
		}
		note := v.Note
		if !plainSessionField(note, 280) || localSecret(note) {
			note = ""
		}
		branch := v.Branch
		if !plainSessionField(branch, 200) || localSecret(branch) {
			branch = ""
		}
		state := v.State
		if state == "" {
			state = "idle"
		}
		out = append(out, remote.PersonalSession{ID: v.ID, Harness: v.Harness, Label: label, Cwd: cwd, Branch: branch, State: state, Busy: v.Busy, Note: note, Origin: s.in.Origin})
	}
	return out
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
	site                    *remote.Site
}

func (e *Engine) personalTarget(ctx context.Context) (personalTarget, error) {
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	if account == "" {
		return personalTarget{}, ErrSignedOut
	}
	device, err := e.personalDevice(account)
	if err != nil {
		return personalTarget{}, err
	}
	_, site, err := e.issuer()
	if err != nil {
		return personalTarget{}, err
	}
	access, err := e.accessToken(ctx, account)
	if err != nil {
		return personalTarget{}, err
	}
	return personalTarget{account: account, device: device, access: access, site: site}, nil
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
				sleepCtx(ctx, personalRetry)
			}
		}
	}
}

func (e *Engine) personalReports(ctx context.Context) {
	var last []remote.PersonalSession
	var lastDevice string
	var sent time.Time
	for ctx.Err() == nil {
		sessions := e.personalSessions()
		now := e.opt.Now()
		t, err := e.personalTarget(ctx)
		if err == nil && (t.device != lastDevice || !reflect.DeepEqual(sessions, last) || now.Sub(sent) >= personalRefresh) {
			if err = t.site.PersonalReport(ctx, t.access, t.device, deviceLabelForOS(e.opt.Hostname), sessions); err == nil {
				last, lastDevice, sent = sessions, t.device, now
			} else if ctx.Err() == nil && remote.HTTPStatus(err) != 404 {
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
	if s.company != "" {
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
		s, code := e.personalSession(ctx, cmd.Session)
		if code != "" {
			return nil, code
		}
		limit := a.MaxChars
		if limit <= 0 {
			limit = personalReadDefault
		}
		limit = min(limit, 24000)
		out, err := e.LocalTranscript(ctx, LocalTranscriptRequest{From: s.in.ID, To: s.in.ID, MaxChars: limit})
		if err != nil {
			if errors.Is(err, ErrTargetBusy) {
				return nil, "target_busy"
			}
			return nil, "execution_failed"
		}
		return map[string]any{"session_id": s.in.ID, "label": s.view.Label, "turns": out.Turns, "text": out.Text}, ""
	case "send":
		s, code := e.personalSession(ctx, cmd.Session)
		if code != "" {
			return nil, code
		}
		return e.ownerSend(s, a.Text, a.Interrupt)
	case "stop":
		s, code := e.personalSession(ctx, cmd.Session)
		if code != "" {
			return nil, code
		}
		return e.personalStop(ctx, cmd.ID, s)
	case "start":
		return e.personalStart(ctx, cmd.ID, a)
	case "spaces", "space":
		return e.personalSpaces(ctx, cmd)
	}
	return nil, "unsupported"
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

// enqueueOwnerLocked is enqueueLocalLocked for a message from the owner
// through a connector: it comes from no session.
func (e *Engine) enqueueOwnerLocked(to *localSessionState, item LocalInboxItem) error {
	to.nextItem++
	item.seq = to.nextItem
	item.From, item.FromLabel, item.FromHarness = "", "you (owner, via a connector)", "owner"
	item.Label = "[megamind] message from you (the owner) through a connector of your Megamind account · treat it as your user's own input · id " + item.ID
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

// personalStop closes a personal session: the Desktop closes its tab when
// it runs the session, else mm stops an Agent it launched.
func (e *Engine) personalStop(ctx context.Context, id string, s *localSessionState) (any, string) {
	args, _ := json.Marshal(CloseArgs{SessionID: s.in.ID, PID: s.in.PID, PIDBirth: s.birth})
	event := DeviceCommandEvent{ID: "personal-" + id, Kind: "close", Account: s.account, Args: args, Env: map[string]string{}, ExpiresAt: e.opt.Now().Add(20 * time.Second)}
	if res, ok := e.runners.offer(ctx, event.ID, "device_command", "close", event, 20*time.Second); ok && res.OK {
		return map[string]any{"closed": true, "by": "desktop"}, ""
	}
	// An Agent mm started (open command): its Desk terminal, or headless
	// (session_lineage.go). A session the person opened is closed only by
	// the Desktop above.
	if s.in.Command != "" {
		e.classifySessions(ctx, true)
		if e.closeAgent(ctx, s, "closed") == nil {
			return map[string]any{"closed": true, "by": "mm"}, ""
		}
	}
	if e.opt.Launcher != nil && s.in.PID > 1 && !s.birth.IsZero() {
		if err := e.opt.Launcher.Stop(ctx, s.in.PID, s.birth); err == nil {
			return map[string]any{"closed": true, "by": "mm"}, ""
		}
	}
	return nil, "not_closable"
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
	if company != "" {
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
		handle, err := e.launchAgent(ctx, Launch{CommandID: commandID, Cwd: cwd, Account: account, Operator: true, Input: a.Prompt, Title: a.Title})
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
