package engine

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"megamind/node/internal/fsx"
	"megamind/node/internal/labels"
	"megamind/node/internal/redact"
	"megamind/node/internal/remote"
)

// A session opened with a task (start_session) always answers its opener
// (docs/design/cooperation-board.md, slice 1). The child reports with
// reply_request; when it does not, mm sends its last message and says why it
// did. Only the child's own report is a success. A turn that ended may be a
// question and one that ended with an error may be tried again, so the task
// stays open; a child that is gone has failed.
//
// A task given through a company's server (Company) is answered there, as the
// child: its opener may be on another computer, or be a personal agent.
//
// Tasks are kept on disk: a restart of mm neither loses nor repeats an answer.

// SessionResultsFeature announces POST /v1/sessions/{id}/result and the
// results field of POST /v1/sessions.
const SessionResultsFeature = "session_results_v1"

// How a task ended (TaskView.EndedBy). Empty while the child works.
const (
	endedReported     = "reported"
	endedTurn         = "turn_ended"
	endedError        = "error"
	endedClosed       = "closed"
	endedCrashed      = "crashed"
	endedNeverStarted = "never_started"
	// goneStopped: the opener itself stopped the child (not shown).
	goneStopped = "stopped"
)

const (
	taskOpen       = "open" // no session has opened for it yet
	taskInProgress = "in_progress"
	taskDone       = "done"
	taskFailed     = "failed"
)

const (
	maxResultBytes = 8 << 10
	// A child that starts for a task registers well before this.
	taskStartLimit = 10 * time.Minute
	// Pi closes and opens the same session on /reload.
	taskGoneGrace = 15 * time.Second
	// After a restart of mm, or a change of account or credential, its clients
	// register again by themselves, at their next heartbeat (30 s).
	taskRestartGrace = 2 * time.Minute
	// A client that does not send results may look idle between two runs.
	taskQuiet        = time.Minute
	taskKeepFinished = time.Hour
	taskKeepUnread   = 24 * time.Hour
)

const (
	resultCut      = "\n\n[cut by mm: the message is longer than 8 KiB; read the rest with read_session]"
	resultWithheld = "[withheld by mm: the message contains a credential]"
	resultPrivate  = "[withheld by mm: the session read messages that stay on its computer]"
)

// TaskView is a task as its opener sees it.
type TaskView struct {
	ID          string `json:"task_id"`
	Child       string `json:"session_id,omitempty"`
	Label       string `json:"label,omitempty"`
	State       string `json:"state"`
	EndedBy     string `json:"ended_by,omitempty"`
	Interrupted bool   `json:"interrupted,omitempty"`
	// Excerpt: the client sent no result; Text is from its short transcript.
	Excerpt bool   `json:"excerpt,omitempty"`
	Text    string `json:"text,omitempty"`
}

type startedTask struct {
	TaskView
	Command       string `json:"command"`
	Account       string `json:"account"` // of the child
	Origin        string `json:"origin"`
	OriginAccount string `json:"origin_account"`
	// Unsent: the answer has not reached the opener's inbox yet.
	Unsent bool `json:"unsent,omitempty"`
	// Company gave the task: its server gets the answers, not Origin.
	Company string `json:"company,omitempty"`
	// Seq grows with what the server must hear: it drops one it already has.
	Seq      int       `json:"seq,omitempty"`
	Created  time.Time `json:"created"`
	Finished time.Time `json:"finished,omitzero"`
	// Gone is why the child is not registered now, GoneAt since when.
	Gone   string    `json:"gone,omitempty"`
	GoneAt time.Time `json:"gone_at,omitzero"`
	// A server that is away is asked again, later each time.
	tries int
	retry time.Time
}

// tell marks a change that whoever gave the task must hear.
func (t *startedTask) tell() {
	t.Unsent, t.tries, t.retry = true, 0, time.Time{}
	if t.Company != "" {
		t.Seq++
	}
}

// Ids of a company's server, as in its records.
var hubItemID = regexp.MustCompile(`^[a-z0-9]{15}$`)

func validTaskID(id string) bool { return localMessageID.MatchString(id) || hubItemID.MatchString(id) }

// stopped: the child stopped working and its task is still open.
func (t *startedTask) stopped() bool {
	return !t.final() && (t.EndedBy == endedTurn || t.EndedBy == endedError)
}

// lost: the task failed only because the child was gone. A child that comes
// back (the Mac slept, its app restarted) may still report.
func (t *startedTask) lost() bool {
	return t.State == taskFailed && t.Gone != goneStopped && (t.EndedBy == endedClosed || t.EndedBy == endedCrashed)
}

func (t *startedTask) final() bool { return t.State == taskDone || t.State == taskFailed }

func (e *Engine) startedTasksPath() string {
	return filepath.Join(e.opt.Layout.State, "started-tasks.json")
}

// loadStartedTasks runs once, before any session registers.
func (e *Engine) loadStartedTasks() {
	raw, err := os.ReadFile(e.startedTasksPath())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var list []*startedTask
	if err == nil {
		err = json.Unmarshal(raw, &list)
	}
	if err != nil {
		e.logf("mm: started tasks: %v", err)
		return
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	e.sessions.started = map[string]*startedTask{}
	for _, t := range list {
		if t == nil || !validTaskID(t.ID) {
			continue
		}
		if t.Child != "" && !t.final() && t.Gone == "" {
			t.Gone, t.GoneAt = endedClosed, e.opt.Now().Add(taskRestartGrace-taskGoneGrace)
		}
		t.Text = resultText(t.Text) // written by an older mm
		e.sessions.started[t.ID] = t
	}
}

// The store lock is held in every function below named ...Locked.

func (e *Engine) saveStartedLocked() {
	raw, err := json.Marshal(slices.AppendSeq([]*startedTask{}, maps.Values(e.sessions.started)))
	if err == nil {
		err = fsx.WriteFile(e.startedTasksPath(), raw)
	}
	if err != nil {
		e.logf("mm: started tasks: %v", err)
	}
}

// changeTasksLocked runs change on every task and saves them when one said
// that it changed.
func (e *Engine) changeTasksLocked(change func(t *startedTask) bool) {
	changed := false
	for _, t := range e.sessions.started {
		changed = change(t) || changed
	}
	if changed {
		e.saveStartedLocked()
	}
}

// trackTask records the task of a launch and returns its id.
func (e *Engine) trackTask(command, account string, origin *localSessionState) (string, error) {
	id := rand.Text()
	return id, e.addTask(startedTask{TaskView: TaskView{ID: id}, Command: command, Account: account, Origin: origin.in.ID, OriginAccount: origin.account})
}

func (e *Engine) addTask(t startedTask) error {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if len(e.sessions.started) >= maxLocalSessions && !e.forgetTaskLocked() {
		return ErrSessionCapacity
	}
	t.State, t.Created = taskOpen, e.opt.Now()
	e.sessions.started[t.ID] = &t
	e.saveStartedLocked()
	return nil
}

// forgetTaskLocked drops the oldest finished task whose answer was delivered.
func (e *Engine) forgetTaskLocked() bool {
	var oldest *startedTask
	for _, t := range e.sessions.started {
		if t.final() && !t.Unsent && (oldest == nil || t.Finished.Before(oldest.Finished)) {
			oldest = t
		}
	}
	if oldest == nil {
		return false
	}
	delete(e.sessions.started, oldest.ID)
	return true
}

// dropTask forgets a task whose launch failed: its caller got the error.
func (e *Engine) dropTask(id string) {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if t := e.sessions.started[id]; t != nil && t.Child == "" {
		delete(e.sessions.started, id)
		e.saveStartedLocked()
	}
}

// bindTasksLocked ties a session that registers to the task it was opened
// for, or to the one it already had before a reload or a restart of mm.
func (e *Engine) bindTasksLocked(s *localSessionState) {
	e.changeTasksLocked(func(t *startedTask) bool {
		if t.final() || t.Account != s.account {
			return false
		}
		if t.Child == "" && t.Command == s.in.Command && (t.Company != "" || t.Origin == s.in.Origin) {
			t.Child, t.State = s.in.ID, taskInProgress
		} else if t.Child != s.in.ID {
			return false
		}
		t.Gone, t.GoneAt, t.Label = "", time.Time{}, s.label
		return true
	})
}

// resumeTasksLocked: the child works again, so what it said when it last
// stopped is not its answer any more.
func (e *Engine) resumeTasksLocked(child string) {
	e.changeTasksLocked(func(t *startedTask) bool {
		if t.Child != child || !t.stopped() {
			return false
		}
		t.EndedBy, t.Interrupted, t.Unsent = "", false, false
		if t.Company != "" {
			t.tell() // wait_for there waits again
		}
		return true
	})
}

// loseTasksLocked: the child is no longer registered. sweepResults decides
// after the grace period, because a reload opens the same session again.
func (e *Engine) loseTasksLocked(s *localSessionState) {
	e.changeTasksLocked(func(t *startedTask) bool {
		if t.Child != s.in.ID || t.final() {
			return false
		}
		t.Gone, t.GoneAt, t.Label = cmp.Or(s.gone, endedClosed), e.opt.Now(), s.label
		if s.unbound {
			t.GoneAt = t.GoneAt.Add(taskRestartGrace - taskGoneGrace)
		}
		if t.EndedBy == "" {
			if text := lastAnswer(s.transcript); text != "" {
				t.Text, t.Excerpt = resultText(text), true
			}
		}
		if t.Gone == goneStopped {
			e.endTaskLocked(t, taskFailed, endedClosed)
			// The opener did it and knows; a company's server decides that itself.
			t.Unsent = t.Company != ""
		}
		return true
	})
}

func (e *Engine) endTaskLocked(t *startedTask, state, by string) {
	// An opener that already has the last message is not woken by the close.
	known := t.Company == "" && by == endedClosed && t.stopped() && !t.Unsent
	t.State, t.EndedBy, t.Unsent = state, by, false
	if !known {
		t.tell()
	}
	if t.final() {
		t.Finished = e.opt.Now()
	}
}

func lastAnswer(turns []TranscriptTurn) string {
	for _, turn := range slices.Backward(turns) {
		if turn.Role == "assistant" {
			return turn.Text
		}
	}
	return ""
}

// resultText bounds what a child says to its opener. The client redacts
// first; mm withholds a credential that is still there.
func resultText(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\x00", ""))
	if localSecret(text) {
		return resultWithheld
	}
	text = redact.Text(text)
	if len(text) <= maxResultBytes {
		return text
	}
	end := maxResultBytes - len(resultCut)
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + resultCut
}

// SessionResult is the body of POST /v1/sessions/{id}/result. A client sends
// ended, interrupted or error when its Agent stops working; the Agent itself
// reports done or failed, with the task's id.
type SessionResult struct {
	Task    string `json:"task_id,omitempty"`
	Outcome string `json:"outcome"`
	Text    string `json:"text,omitempty"`
}

// ReportResult records what a session said about its task and answers the
// opener. A session without a task has nobody to answer.
func (e *Engine) ReportResult(ctx context.Context, id string, in SessionResult) error {
	if in.Task != "" && !validTaskID(in.Task) {
		return ErrSessionInput
	}
	state, by := "", ""
	switch in.Outcome {
	case "ended", "interrupted":
		state, by = taskInProgress, endedTurn
	case "error":
		state, by = taskInProgress, endedError
	case "done", "failed":
		if in.Task == "" || strings.TrimSpace(in.Text) == "" {
			return ErrSessionInput
		}
		state, by = in.Outcome, endedReported
	case "accepted", "in_progress":
		if in.Task == "" {
			return ErrSessionInput
		}
	default:
		return ErrSessionInput
	}
	s, err := e.findSession(ctx, id)
	if err != nil {
		return err
	}
	if by == endedReported && localSecret(in.Text) {
		return ErrLocalSecret // the Agent can still correct its own report
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	if e.sessions.all[s.in.ID] != s {
		return ErrSessionNotFound
	}
	found := false
	for _, t := range e.sessions.started {
		if t.Child != s.in.ID || (in.Task != "" && t.ID != in.Task) {
			continue
		}
		found = true
		late := by == endedReported && t.lost()
		if t.final() && !late || by == "" {
			if in.Task != "" && t.final() && (t.State != state || t.EndedBy != by) {
				return ErrTaskEnded
			}
			continue // one final state: a retry changes nothing
		}
		text := resultText(in.Text)
		if by != endedReported && t.EndedBy == by && t.Text == text && !t.Excerpt {
			continue // a client that got no answer sends it again
		}
		if text != "" {
			t.Text, t.Excerpt = text, false
		}
		t.Interrupted, t.Label = in.Outcome == "interrupted", s.label
		e.endTaskLocked(t, state, by)
		e.answerOpenerLocked(t)
	}
	if found {
		e.saveStartedLocked()
	} else if in.Task != "" {
		return ErrSessionNotFound
	}
	return nil
}

// ErrTaskEnded refuses a second, different end of a task.
var ErrTaskEnded = errors.New("that task already ended")

// answerOpenerLocked puts the answer in the opener's inbox. Without the
// opener (a company's task has none here), or with a full inbox, it stays
// unsent and the sweep tries again.
func (e *Engine) answerOpenerLocked(t *startedTask) {
	origin := e.sessions.all[t.Origin]
	if !t.Unsent || origin == nil || origin.account != t.OriginAccount || !origin.isReady() {
		return
	}
	if t.Child != "" && e.hasChannelMarker(t.Child) {
		if err := e.makeChannelPrivateLocked(origin); err != nil {
			e.logf("mm: result of task %s: %v", t.ID, err)
			return
		}
	}
	// A newer message replaces an older one the opener has not been given.
	origin.inbox = slices.DeleteFunc(origin.inbox, func(item LocalInboxItem) bool {
		return item.Result != nil && item.ReplyTo == t.ID && item.seq > origin.issued
	})
	if len(origin.inbox) >= maxLocalPending {
		return
	}
	view := t.TaskView
	view.Text = "" // it is the body
	item := LocalInboxItem{ID: rand.Text(), From: t.Child, FromLabel: t.Label, FromHarness: "pi", Body: t.Text, ReplyTo: t.ID, Result: &view, OtherAccount: t.Account != t.OriginAccount}
	if err := e.pushLocked(origin, item); err != nil {
		e.logf("mm: result of task %s: %v", t.ID, err)
		return
	}
	t.Unsent = false
}

func resultLabel(item LocalInboxItem) string {
	r := item.Result
	return labels.Result(item.ID, item.FromLabel, item.FromHarness, item.From, r.ID, r.State, r.EndedBy, r.Interrupted, r.Excerpt)
}

// sweepResults ends the tasks whose child is gone or never came, answers for
// clients that send no result, and retries answers. Called by the sweep.
func (e *Engine) sweepResults() {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	now := e.opt.Now()
	e.changeTasksLocked(func(t *startedTask) (changed bool) {
		s := e.sessions.all[t.Child]
		switch {
		case t.final():
			keep := taskKeepFinished
			if t.Unsent {
				keep = taskKeepUnread
			}
			if now.Sub(t.Finished) > keep {
				delete(e.sessions.started, t.ID)
				return true
			}
		case t.Child == "":
			if now.Sub(t.Created) <= taskStartLimit {
				break
			}
			changed = true
			if t.Company != "" {
				delete(e.sessions.started, t.ID) // its server says so by itself
				return
			}
			e.endTaskLocked(t, taskFailed, endedNeverStarted)
		case t.Gone != "":
			if now.Sub(t.GoneAt) >= taskGoneGrace {
				changed = true
				e.endTaskLocked(t, taskFailed, t.Gone)
			}
		case s != nil && t.EndedBy == "" && !s.in.Results && !s.busy && s.everBusy && !s.idleSince.IsZero() && now.Sub(s.idleSince) >= taskQuiet:
			changed = true
			t.Text, t.Excerpt, t.Label = resultText(lastAnswer(s.transcript)), true, s.label
			e.endTaskLocked(t, taskInProgress, endedTurn)
		}
		if t.Unsent {
			e.answerOpenerLocked(t)
			changed = changed || !t.Unsent
		}
		return
	})
}

// sendTaskResults tells the companies' servers what they do not know yet about
// the tasks they gave. It runs beside the sweep: a server may be slow or away.
func (e *Engine) sendTaskResults(ctx context.Context) {
	var due []startedTask
	e.sessions.mu.Lock()
	for _, t := range e.sessions.started {
		if t.Company != "" && t.Child != "" && t.Unsent && !e.opt.Now().Before(t.retry) {
			due = append(due, *t)
		}
	}
	e.sessions.mu.Unlock()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, t := range due {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			err := e.sendTaskResult(ctx, t)
			if ctx.Err() == nil {
				e.taskResultSent(t, err)
			}
		})
	}
	wg.Wait()
}

func (e *Engine) sendTaskResult(ctx context.Context, t startedTask) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Not the session's lease: the child may be gone.
	lease, err := e.OpenHubProxy(ctx, t.Account, t.Company)
	if err != nil {
		return err
	}
	defer lease.Close()
	lease.speakFor(t.Child)
	if e.hasChannelMarker(t.Child) && t.Text != "" { // these are its last words, not a report it chose to send
		t.Text, t.Excerpt = resultPrivate, false
	}
	err = e.hub.ReportTask(lease.ctx, lease.Company, lease.bearer, t.Child, t.ID, t.State, t.Text, remote.TaskEnd{
		EndedBy: t.EndedBy, Seq: t.Seq, Interrupted: t.Interrupted, Excerpt: t.Excerpt, Stopped: t.Gone == goneStopped})
	if remote.Denied(err) {
		e.hubDenied(t.Account, t.Company, lease.bearer)
	}
	return err
}

// taskResultSent records the server's answer to what sent said.
func (e *Engine) taskResultSent(sent startedTask, err error) {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	t := e.sessions.started[sent.ID]
	if t == nil || t.Seq != sent.Seq {
		return // something newer goes next
	}
	code := ""
	if refused, ok := errors.AsType[*remote.ToolError](err); ok {
		code = refused.Code
	}
	switch {
	case err == nil:
		t.Unsent = false
	case code == "conflict":
		// It ended there: the child reported to the server itself, or the
		// opener cancelled it. Nothing mm sees now changes that.
		delete(e.sessions.started, t.ID)
	case code == "forbidden", code == "invalid_request",
		// No hello can bind the child any more: its open command expired.
		code == "not_found" && e.opt.Now().Sub(t.Created) > 2*taskStartLimit:
		e.logf("mm: %s refused the result of task %s: %s", t.Company, t.ID, code)
		delete(e.sessions.started, t.ID)
	case code == "secret_detected" && t.Text != resultWithheld:
		t.Text = resultWithheld // the server knows more kinds than mm
		t.tell()
	default:
		// Away, or the child's hello is not there yet.
		t.retry = e.opt.Now().Add(min(2*time.Second<<min(t.tries, 5), time.Minute))
		t.tries++
		return
	}
	e.saveStartedLocked()
}

// SessionTasks lists the tasks a session gave with start_session.
func (e *Engine) SessionTasks(ctx context.Context, id string) ([]TaskView, error) {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return nil, err
	}
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	out := []TaskView{}
	for _, t := range e.sessions.started {
		if t.Origin == s.in.ID && t.OriginAccount == s.account {
			out = append(out, t.TaskView)
		}
	}
	return out, nil
}
