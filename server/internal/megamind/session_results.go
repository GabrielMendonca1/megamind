package megamind

import (
	"cmp"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/henrygd/beszel/internal/redact"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// A session opened with a task (start_session with a prompt) always answers its
// opener (docs/design/cooperation-board.md, slice 1). The task is an ask, made
// with the open command so that its id exists before the session does, and bound
// to the session at its hello. It is never delivered: the prompt reaches the
// session with the command. The session reports with reply_request; the mm of
// its computer says the rest (sessionEnd): a turn that ended, an error, a
// session that is gone. Only the session's own report is a result.

// sessionResultsFeature is announced by an mm that reports for the sessions it
// opens. Without it a task would wait for an answer nobody sends.
const sessionResultsFeature = "session_results_v1"

// How a task ended (data.ended_by of its ask). Empty while the session works.
const (
	endedReported     = "reported"
	endedTurn         = "turn_ended"
	endedError        = "error"
	endedClosed       = "closed"
	endedCrashed      = "crashed"
	endedNeverStarted = "never_started"
)

const (
	// The rules below end a task long before; this is the last resort.
	sessionTaskHold = 30 * 24 * time.Hour
	// A computer silent for this long will not say how its session ended.
	sessionTaskSilence = 24 * time.Hour
)

// The client_id of a task names its open command, and marks it as a task.
const sessionTaskPrefix = "open:"

func isSessionTask(r *core.Record) bool {
	return r.GetString("kind") == itemAsk && strings.HasPrefix(r.GetString("client_id"), sessionTaskPrefix)
}

// itemResult is the result of an ask as others read it. What a session said is
// session text, and may have been stored before the server removed credentials.
func itemResult(r *core.Record) string {
	if isSessionTask(r) {
		return redact.Text(r.GetString("result"))
	}
	return r.GetString("result")
}

// sessionTaskOf is the task of an open command, or nil.
func sessionTaskOf(app core.App, command *core.Record) (*core.Record, error) {
	r, err := itemByClient(app, command.GetString("actor"), sessionTaskPrefix+command.Id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// sessionTaskCreate makes the task of a new open command, in its transaction.
func sessionTaskCreate(s omniScope, command *core.Record, args map[string]any, now time.Time) error {
	prompt := omniArgString(args, "prompt")
	if strings.TrimSpace(prompt) == "" {
		return nil
	}
	desktop := directoryLatestDesktop(s.app, s.user.Id, command.GetString("device"), now)
	if desktop == nil || !slices.Contains(omniStringList(desktop, "desktop_features"), sessionResultsFeature) {
		return nil
	}
	opener := omniOperatorSession(s, command.GetString("origin_session_id"))
	if opener == nil {
		return nil // nobody to answer
	}
	r, err := itemNew(s.app, itemAsk)
	if err != nil {
		return err
	}
	itemFromSession(r, s, opener)
	// Until its session says hello the task belongs to the computer.
	itemSetAddress(r, "device", command.GetString("device"), s.user.Id)
	title := omniArgString(args, "title")
	if title == "" {
		title = omniMCPTitle(prompt)
	}
	r.Set("title", omniTruncateRunes(title, 200))
	r.Set("body", prompt)
	r.Set("project", omniArgString(args, "project_id"))
	r.Set("state", stateOpen)
	r.Set("client_id", sessionTaskPrefix+command.Id)
	r.Set("expires_at", now.Add(sessionTaskHold))
	r.Set("updated", now)
	if err := s.app.Save(r); err != nil {
		return err
	}
	return receiptRead(s.app, r.Id, s.user.Id, "", now) // the command delivers it
}

// sessionTaskBind gives the task to the session that said hello for its command.
func sessionTaskBind(tx core.App, command *core.Record, session string) error {
	r, err := sessionTaskOf(tx, command)
	if err != nil || r == nil {
		return err
	}
	if isTeamRun(r) { // also when the run was cancelled meanwhile: it is no session of the person
		if _, err := tx.DB().NewQuery("UPDATE mm_agents SET directory_spawn_target = {:t} WHERE session_id = {:s}").
			Bind(dbx.Params{"t": teamSessionTarget + teamOf(r), "s": session}).Execute(); err != nil {
			return err
		}
	}
	if r.GetString("state") != stateOpen {
		return nil
	}
	itemSetAddress(r, "session", session, r.GetString("to_person"))
	r.Set("state", stateInProgress)
	r.Set("assignee", session)
	r.Set("updated", time.Now())
	return tx.Save(r)
}

// sessionTaskNeverStarted ends the task of a command that opened no session.
func sessionTaskNeverStarted(tx core.App, command *core.Record, reason string) error {
	r, err := sessionTaskOf(tx, command)
	if err != nil || r == nil || r.GetString("state") != stateOpen {
		return err // no task, or its session did say hello
	}
	return sessionTaskNotStarted(tx, r, reason)
}

func sessionTaskNotStarted(tx core.App, r *core.Record, reason string) error {
	itemSetData(r, "reason", reason)
	return sessionTaskFail(tx, r, endedNeverStarted)
}

// sessionTaskFail is an end the server itself found out.
func sessionTaskFail(tx core.App, r *core.Record, by string) error {
	r.Set("state", stateFailed)
	if itemDataString(r, "work") != "" && by != endedNeverStarted {
		itemSetData(r, "closing", omniDate(time.Now())) // nobody said what it cost: workSpent
	}
	itemSetData(r, "ended_by", by, "interrupted", nil, "reply_from_owner_id", nil, "reply_from_via", nil)
	if f := itemAnsweredWith(tx, r, omniRequestHandler{}, nil); f != nil {
		return f
	}
	if isTeamRun(r) {
		return teamAfter(tx, r, nil, time.Now())
	}
	return nil
}

// sessionEnd is what the mm of a session's computer says about its task. It
// travels in the _meta of reply_request: a model never writes it.
type sessionEnd struct {
	by                   string
	seq                  int // grows with every change of the task: a retry has the same
	interrupted, excerpt bool
	stopped              bool // the opener itself closed the session
}

const omniMCPTaskMeta = "megamind/task"

func sessionEndOf(v any) (end sessionEnd) {
	m, _ := v.(map[string]any)
	end.by = omniArgString(m, "ended_by")
	end.seq = omniArgInt(m, "seq", 0)
	end.interrupted, _ = m["interrupted"].(bool)
	end.excerpt, _ = m["excerpt"].(bool)
	end.stopped, _ = m["stopped"].(bool)
	return end
}

// sessionTaskUpdate records what the session of a task (by), or its mm, says.
func sessionTaskUpdate(tx core.App, r *core.Record, status, result string, end sessionEnd, by omniRequestHandler) *omniFailure {
	data := itemData(r)
	if end.seq > 0 && end.seq <= omniArgInt(data, "seq", 0) {
		return nil // sent again: its answer was lost, not its effect
	}
	next, ended := stateInProgress, end.by
	report := false
	switch {
	case (end.by == "" || end.by == endedReported) && slices.Contains([]string{stateDone, stateFailed, stateDeclined}, status):
		next, ended, report = status, endedReported, true
		if status == stateDeclined {
			next = stateFailed
		}
	case end.by == "" && (status == stateAccepted || status == stateInProgress):
		// It works (again): what it said when it stopped is not its answer.
	case (end.by == endedTurn || end.by == endedError) && status == stateInProgress:
	case (end.by == endedClosed || end.by == endedCrashed) && status == stateFailed:
		next = stateFailed
	default:
		return omniFail("invalid_request")
	}
	state, before := r.GetString("state"), omniArgString(data, "ended_by")
	// A session that was gone (its computer slept) comes back and reports.
	lost := state == stateFailed && (before == endedClosed || before == endedCrashed) && data["stopped"] != true
	if itemTerminal(state) && !(report && lost) {
		if state == next && before == ended {
			return nil // the same end, said again
		}
		return omniRequestConflict(r, by, "closed", "Request is already "+askWireState(state)+".")
	}
	if report && strings.TrimSpace(result) == "" {
		return omniRequestConflict(r, by, "transition", "Add result: done and failed carry the answer or the reason.")
	}
	if f := omniSecretScan(result, nil); f != nil {
		return f
	}
	result = redact.Text(result) // a session's last message, not a text somebody reviewed
	if ended == "" && before == "" {
		return nil // nothing to tell
	}
	stopped := end.stopped
	if !stopped && data["stopped"] == true {
		var err error
		if stopped, err = sessionCloseStands(tx, r.GetString("to_session")); err != nil {
			return omniFail("upstream_unavailable")
		}
	}
	by.quiet = ended == ""
	if ended == endedClosed {
		if stopped {
			by.quiet = true // the opener did it and knows
		} else if before == endedTurn || before == endedError {
			waiting, err := itemAnswerUnread(tx, r)
			if err != nil {
				return omniFail("upstream_unavailable")
			}
			by.quiet = !waiting // it has the last message: the close adds nothing
		}
	}
	r.Set("state", next)
	r.Set("assignee", by.session)
	if strings.TrimSpace(result) != "" {
		r.Set("result", result)
		itemSetData(r, "result_session_id", by.session, "result_owner_id", by.senderOwner, "result_via", by.senderVia, "excerpt", end.excerpt)
	}
	itemSetData(r, "ended_by", ended, "interrupted", end.interrupted, "stopped", stopped, "reason", nil,
		"reply_from_owner_id", by.senderOwner, "reply_from_via", by.senderVia)
	if end.seq > 0 {
		itemSetData(r, "seq", end.seq)
	}
	return itemAnsweredWith(tx, r, by, nil)
}

// sessionCloseStands: a close of the session was done or is still on its way.
// After one that failed or that no computer took, the session works on.
func sessionCloseStands(app core.App, session string) (stands bool, err error) {
	err = app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM mm_device_commands WHERE session_id = {:s} AND kind = 'close'
 AND (status = 'done' OR status IN ('queued','running') AND expires_at > {:now}))`).
		Bind(dbx.Params{"s": session, "now": omniDate(time.Now())}).Row(&stands)
	return stands, err
}

// itemAnswerUnread reports whether an answer of the ask still waits for its asker.
func itemAnswerUnread(app core.App, ask *core.Record) (unread bool, err error) {
	err = app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM items m WHERE m.kind = 'message' AND m.reply_to = {:ask}
 AND json_extract(m.data, '$.update') IS NOT NULL AND ` + itemUnreadSQL("m") + `)`).Bind(dbx.Params{"ask": ask.Id}).Row(&unread)
	return unread, err
}

// sessionTasksAtWork are the tasks person gave to session that it is at.
func sessionTasksAtWork(app core.App, person, session string) ([]*core.Record, error) {
	return app.FindRecordsByFilter(omniItems, "to_session = {:s} && kind = 'ask' && from_person = {:p} && state = 'in_progress' && client_id ~ {:task}", "", 0, 0,
		dbx.Params{"s": session, "p": person, "task": sessionTaskPrefix + "%"})
}

// sessionTasksResume: a message of its person puts the session to work again,
// so wait_for waits for what it says next.
func sessionTasksResume(tx core.App, person, session string) error {
	rows, err := sessionTasksAtWork(tx, person, session)
	for _, r := range rows {
		if itemDataString(r, "ended_by") == "" {
			continue
		}
		itemSetData(r, "ended_by", nil, "interrupted", nil)
		if err := tx.Save(r); err != nil {
			return err
		}
	}
	return err
}

// sessionTaskStopped notes that the opener asked for the close of its session.
func sessionTaskStopped(app core.App, person, opener, session string) error {
	rows, err := sessionTasksAtWork(app, person, session)
	for _, r := range rows {
		if r.GetString("from_session") != opener {
			continue
		}
		itemSetData(r, "stopped", true)
		if err := app.Save(r); err != nil {
			return err
		}
	}
	return err
}

// sessionTaskEnd adds to out how the task ended, from the data of the ask or of
// one of its answers.
func sessionTaskEnd(out map[string]any, r *core.Record) {
	data := itemData(r)
	by := omniArgString(data, "ended_by")
	if by == "" {
		return
	}
	out["ended_by"] = by
	for _, k := range []string{"interrupted", "excerpt"} {
		if data[k] == true {
			out[k] = true
		}
	}
	note := ""
	switch by {
	case endedReported:
		return
	case endedTurn:
		note = "The session stopped without reporting. This is its last message, not a confirmed result: it may be a question. The task is still open."
		if data["interrupted"] == true {
			note = "A person interrupted the session. This is its last message, not a confirmed result. The task is still open."
		}
	case endedError:
		note = "The session's turn ended with an error. The task is still open: it may be tried again."
	case endedClosed:
		note = "The session closed without a report."
	case endedCrashed:
		note = "The session's process ended without a report."
	case endedNeverStarted:
		note = "The session never started."
		if reason := omniArgString(data, "reason"); reason != "" {
			note = "The session never started (" + reason + ")."
		}
	}
	out["note"] = note
}

const sessionTaskSweepSQL = `SELECT m.id FROM items m WHERE m.kind = 'ask' AND m.state IN ('open','in_progress') AND m.client_id LIKE 'open:%' AND (
  m.state = 'open' AND NOT EXISTS (SELECT 1 FROM mm_device_commands c WHERE c.id = substr(m.client_id, 6) AND c.status IN ('queued','running','done') AND c.expires_at > {:now})
  OR m.state = 'in_progress' AND NOT EXISTS (SELECT 1 FROM mm_agents a WHERE a.session_id = m.to_session AND a.last_seen > {:silent})) LIMIT 200`

// sessionTaskSweep ends the tasks nobody else will: their command opened no
// session, or the computer of their session has been silent for a day.
func sessionTaskSweep(app core.App, now time.Time) {
	itemSweep(app, "megamind task sweep", sessionTaskSweepSQL, dbx.Params{"now": omniDate(now), "silent": omniDate(now.Add(-sessionTaskSilence))}, func(tx core.App, r *core.Record) error {
		switch r.GetString("state") {
		case stateOpen:
			reason := "no session opened in 10 minutes"
			if c, err := tx.FindRecordById(omniCommands, strings.TrimPrefix(r.GetString("client_id"), sessionTaskPrefix)); err == nil {
				reason = cmp.Or(omniArgString(omniCommandJSON(c, "result"), "error_code"), reason)
			}
			return sessionTaskNotStarted(tx, r, reason)
		case stateInProgress:
			a, err := sessionFind(tx, r.GetString("to_session"))
			if err == nil && a.GetDateTime("last_seen").Time().After(now.Add(-sessionTaskSilence)) {
				return nil
			}
			return sessionTaskFail(tx, r, endedClosed)
		}
		return nil
	})
}
