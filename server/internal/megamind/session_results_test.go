//go:build testing

package megamind_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// taskCase has an opener on one computer and an mm that opens sessions on another.
type taskCase struct {
	*omniTestAPI
	t             *testing.T
	here, there   string // device credentials
	opener, child string
	command, task string
	seq           int
}

func newTaskCase(t *testing.T, features ...any) *taskCase {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	c := &taskCase{omniTestAPI: a, t: t, opener: uuid.NewString()}
	c.here, _ = a.enroll(t)
	c.there, _ = a.enrollLabeled(t, "Second laptop")
	omniHello(t, a, c.here, map[string]any{"session_id": c.opener, "label": "The opener", "agent_protocol": "v7"})
	if features == nil {
		features = []any{"operator_open_project", "operator_open_worktree", "operator_open_origin", "session_results_v1"}
	}
	omniHello(t, a, c.there, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Second desktop", "features": features, "mapped_projects": []any{"mainframe"}})
	return c
}

func (c *taskCase) start(prompt string, extra ...any) map[string]any {
	c.t.Helper()
	args := map[string]any{"session_id": c.opener, "project_id": "mainframe", "prompt": prompt, "wait_s": 0}
	for i := 0; i < len(extra); i += 2 {
		args[extra[i].(string)] = extra[i+1]
	}
	out := c.tool(c.t, c.here, "session_start", args) // the old name takes wait_s
	c.command, _ = out["command_id"].(string)
	c.task, _ = out["task_id"].(string)
	return out
}

func (c *taskCase) poll() []any {
	c.t.Helper()
	return omniJSON(c.t, c.request("GET", operatorCommands, c.there, nil), 200)["items"].([]any)
}

func (c *taskCase) launched(ok bool, code string) {
	c.t.Helper()
	result := map[string]any{"ok": ok}
	if code != "" {
		result["error_code"] = code
	}
	require.Equal(c.t, 204, c.request("POST", operatorCommands+"/"+c.command+"/result", c.there, result).Code)
}

func (c *taskCase) hello(extra ...any) {
	c.t.Helper()
	args := map[string]any{"session_id": c.child, "label": "Started session", "agent_protocol": "v7", "open_command_id": c.command}
	for i := 0; i < len(extra); i += 2 {
		args[extra[i].(string)] = extra[i+1]
	}
	omniHello(c.t, c.omniTestAPI, c.there, args)
}

// open starts a session with a task and lets it say hello.
func (c *taskCase) open() {
	c.t.Helper()
	require.NotEmpty(c.t, c.start("count the files")["task_id"])
	require.Len(c.t, c.poll(), 1)
	c.child = uuid.NewString()
	c.hello()
	c.launched(true, "")
}

// say is reply_request as the mm of the child's computer makes it: "" for ok,
// else the code of the refusal.
func (c *taskCase) say(status, text string, end map[string]any) string {
	c.t.Helper()
	meta := map[string]any{"megamind/session_id": c.child}
	if end != nil {
		meta["megamind/task"] = end
	}
	args := map[string]any{"id": c.task, "status": status}
	if text != "" {
		args["result"] = text
	}
	result := c.rpcV8(c.t, c.there, "", "tools/call", map[string]any{"name": "reply_request", "arguments": args, "_meta": meta})["result"].(map[string]any)
	if result["isError"] != true {
		return ""
	}
	var out struct{ Error struct{ Code string } }
	require.NoError(c.t, json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &out))
	return out.Error.Code
}

// ends is say for something mm saw, in order.
func (c *taskCase) ends(by, text string) string {
	c.t.Helper()
	c.seq++
	status := "in_progress"
	if by == "closed" || by == "crashed" {
		status = "failed"
	}
	return c.say(status, text, map[string]any{"ended_by": by, "seq": c.seq})
}

// answer is the one answer that reached the opener.
func (c *taskCase) answer(status, by, body string) map[string]any {
	c.t.Helper()
	items := c.take(c.t, c.here, c.opener)
	require.Len(c.t, items, 1)
	it := items[0]
	require.Equal(c.t, "reply", it["kind"], it)
	require.Equal(c.t, c.task, it["id"])
	require.Equal(c.t, status, it["ask"].(map[string]any)["status"])
	require.Equal(c.t, by, it["ended_by"])
	require.Contains(c.t, it["body"], body)
	return it
}

func (c *taskCase) none() {
	c.t.Helper()
	require.Empty(c.t, c.take(c.t, c.here, c.opener))
}

// waits is one probe of wait_for: the ready item, or nil.
func (c *taskCase) waits() map[string]any {
	c.t.Helper()
	ready := c.tool(c.t, c.here, "wait_for", map[string]any{"session_id": c.opener, "ids": []any{c.task}, "timeout_s": 0})["ready"].([]any)
	if len(ready) == 0 {
		return nil
	}
	return ready[0].(map[string]any)
}

func (c *taskCase) set(table, id, field string, at time.Time) {
	c.t.Helper()
	_, err := c.app.DB().Update(table, dbx.Params{field: at.UTC().Format("2006-01-02 15:04:05.000Z")}, dbx.HashExp{"id": id}).Execute()
	require.NoError(c.t, err)
}

// The task has an id before its session exists; the prompt reaches the session
// once, with the command; its report reaches the opener on the other computer.
func TestSessionTaskReported(t *testing.T) {
	c := newTaskCase(t)
	c.start("count the files")
	require.NotEmpty(t, c.task)
	require.NotEqual(t, c.command, c.task)
	require.Nil(t, c.waits(), "wait_for takes the id before the session exists")
	// A start sent again is the same task.
	require.Equal(t, c.task, c.tool(t, c.here, "session_start", map[string]any{"session_id": c.opener, "project_id": "mainframe", "prompt": "count the files", "wait_s": 0})["task_id"])
	items := c.poll()
	require.Len(t, items, 1)
	require.Equal(t, c.task, items[0].(map[string]any)["task_id"])
	require.NotContains(t, items[0].(map[string]any)["args"], "task_id", "the frozen App gets no new keys")
	c.child = uuid.NewString()
	c.hello()
	c.hello() // a heartbeat may repeat it
	c.launched(true, "")
	require.Empty(t, c.take(t, c.there, c.child), "the prompt came with the command")
	require.Nil(t, c.waits(), "opened is not ended")
	// The person has nothing to answer.
	require.Empty(t, c.tool(t, c.here, "get_status", map[string]any{"session_id": c.opener})["inbox"].(map[string]any)["asks_for_me"])
	require.Empty(t, omniJSON(t, c.request("GET", "/api/omni/me/requests", c.here, nil), 200)["items"])
	require.Len(t, omniJSON(t, c.request("GET", "/api/omni/me/requests?box=outbox", c.here, nil), 200)["items"], 1)

	require.Equal(t, "conflict", c.say("done", "", nil), "done needs a result")
	require.Equal(t, "", c.say("in_progress", "", nil))
	c.none()
	require.Equal(t, "", c.say("done", "42 files", nil))
	require.NotContains(t, c.answer("done", "reported", "42 files"), "note")
	ready := c.waits()
	require.Equal(t, "done", ready["state"])
	require.Equal(t, "reported", ready["ended_by"])
	require.Equal(t, "42 files", ready["result"])

	// Its turn ends too, and it closes: one final state, one answer.
	require.Equal(t, "conflict", c.ends("turn_ended", "I reported."))
	require.Equal(t, "conflict", c.ends("closed", ""))
	require.Equal(t, "", c.say("done", "42 files", nil), "said again")
	require.Equal(t, "conflict", c.say("failed", "no", nil))
	c.none()
	require.Equal(t, "42 files", c.waits()["result"])
}

// A turn that ended is never a success, is told once, and the task goes on.
func TestSessionTaskTurnEnded(t *testing.T) {
	c := newTaskCase(t)
	c.open()
	require.Equal(t, "", c.ends("turn_ended", "Which database?"))
	ready := c.waits()
	require.Equal(t, "in_progress", ready["state"])
	require.Equal(t, "turn_ended", ready["ended_by"])
	require.Contains(t, ready["note"], "not a confirmed result")
	require.Contains(t, c.answer("in_progress", "turn_ended", "Which database?")["note"], "still open")
	// The opener answers by the task's id: it goes to the session, not to itself.
	c.send(t, c.here, c.opener, map[string]any{"to": c.child, "body": "Postgres", "reply_to": c.task})
	require.Equal(t, "Postgres", c.take(t, c.there, c.child)[0]["body"])
	require.Nil(t, c.waits(), "it works again: the question is not its answer")
	// The answer to mm was lost and it says it again: nothing new.
	require.Equal(t, "", c.say("in_progress", "Which database?", map[string]any{"ended_by": "turn_ended", "seq": c.seq}))
	require.Nil(t, c.waits())
	c.none()
	// The same words after more work are a new answer.
	c.seq++
	require.Equal(t, "", c.say("in_progress", "", map[string]any{"seq": c.seq}))
	require.Equal(t, "", c.ends("turn_ended", "Which database?"))
	c.answer("in_progress", "turn_ended", "Which database?")
	// A message in the thread is not a report.
	c.send(t, c.there, c.child, map[string]any{"to": c.opener, "body": "still at it", "reply_to": c.task})
	require.Equal(t, "in_progress", c.waits()["state"])
	require.Equal(t, "still at it", c.take(t, c.here, c.opener)[0]["body"])
	require.Equal(t, "", c.say("done", "done with Postgres", nil))
	c.answer("done", "reported", "Postgres")
}

// Only the newest last message waits for the opener.
func TestSessionTaskReplacesUnread(t *testing.T) {
	c := newTaskCase(t)
	c.open()
	for _, text := range []string{"first", "second"} {
		require.Equal(t, "", c.ends("turn_ended", text))
	}
	c.answer("in_progress", "turn_ended", "second")
	require.Equal(t, "", c.ends("error", "model error"))
	require.Contains(t, c.answer("in_progress", "error", "model error")["note"], "tried again")
	c.seq++
	require.Equal(t, "", c.say("in_progress", "half", map[string]any{"ended_by": "turn_ended", "interrupted": true, "excerpt": true, "seq": c.seq}))
	it := c.answer("in_progress", "turn_ended", "half")
	require.Equal(t, true, it["interrupted"])
	require.Equal(t, true, it["excerpt"])
	require.Contains(t, it["note"], "A person interrupted")
	// It works again before the opener read what it said: the old words still
	// say what they are.
	require.Equal(t, "", c.ends("turn_ended", "third"))
	c.seq++
	require.Equal(t, "", c.say("in_progress", "", map[string]any{"seq": c.seq}))
	require.Nil(t, c.waits())
	c.answer("in_progress", "turn_ended", "third")
}

func TestSessionTaskClosed(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before        string // the last message told, "" for none
		read, stopped bool
		by            string
		told          bool
	}{
		{name: "closed", by: "closed", told: true},
		{name: "crashed", by: "crashed", told: true},
		{name: "closed after a message that was read", before: "All good.", read: true, by: "closed"},
		{name: "closed after a message not read yet", before: "All good.", by: "closed", told: true},
		{name: "crashed after a message that was read", before: "All good.", read: true, by: "crashed", told: true},
		{name: "stopped by the opener", stopped: true, by: "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTaskCase(t)
			c.open()
			if tc.before != "" {
				require.Equal(t, "", c.ends("turn_ended", tc.before))
			}
			if tc.read {
				c.answer("in_progress", "turn_ended", tc.before)
			}
			if tc.stopped {
				c.tool(t, c.here, "stop_session", map[string]any{"session_id": c.opener, "session": c.child})
			}
			c.tool(t, c.there, "bye", map[string]any{"session_id": c.child, "summary": "Local client session ended."})
			require.Equal(t, "", c.ends(tc.by, ""))
			if tc.told {
				body := tc.before
				if body == "" {
					body = "without a report"
				}
				c.answer("failed", tc.by, body)
			} else {
				c.none()
			}
			ready := c.waits()
			require.Equal(t, "failed", ready["state"])
			require.Equal(t, tc.by, ready["ended_by"])
			// It comes back: a turn says nothing, a report counts, once.
			require.Equal(t, "conflict", c.ends("turn_ended", "just a turn"))
			if tc.stopped {
				require.Equal(t, "conflict", c.say("done", "after all", nil))
				c.none()
				return
			}
			require.Equal(t, "", c.say("done", "after all", nil))
			c.answer("done", "reported", "after all")
			require.Equal(t, "conflict", c.say("failed", "no", nil))
		})
	}
}

// Another session of the person closes it: the opener does not know and is told.
func TestSessionTaskStoppedByAnother(t *testing.T) {
	c := newTaskCase(t)
	c.open()
	other := uuid.NewString()
	omniHello(t, c.omniTestAPI, c.here, map[string]any{"session_id": other, "label": "Another session"})
	c.tool(t, c.here, "stop_session", map[string]any{"session_id": other, "session": c.child})
	require.Equal(t, "", c.ends("closed", ""))
	c.answer("failed", "closed", "without a report")
}

func TestSessionTaskNeverStarted(t *testing.T) {
	t.Run("the launch failed", func(t *testing.T) {
		c := newTaskCase(t)
		c.start("count")
		c.poll()
		c.launched(false, "cwd_not_registered")
		c.answer("failed", "never_started", "cwd_not_registered")
		require.Equal(t, "never_started", c.waits()["ended_by"])
	})
	t.Run("nobody took the command", func(t *testing.T) {
		c := newTaskCase(t)
		c.start("count")
		megamind.SessionTaskSweepForTest(c.app)
		c.none()
		c.set("mm_device_commands", c.command, "expires_at", time.Now().Add(-time.Second))
		for range 2 {
			megamind.SessionTaskSweepForTest(c.app)
		}
		c.answer("failed", "never_started", "10 minutes")
	})
	t.Run("launched, and no session came", func(t *testing.T) {
		c := newTaskCase(t)
		c.start("count")
		c.poll()
		c.launched(true, "")
		megamind.SessionTaskSweepForTest(c.app)
		c.none()
		c.set("mm_device_commands", c.command, "expires_at", time.Now().Add(-time.Second))
		megamind.SessionTaskSweepForTest(c.app)
		c.answer("failed", "never_started", "never started")
	})
	t.Run("a failed launch after the hello changes nothing", func(t *testing.T) {
		c := newTaskCase(t)
		c.start("count")
		c.poll()
		c.child = uuid.NewString()
		c.hello()
		c.launched(false, "execution_failed")
		c.set("mm_device_commands", c.command, "expires_at", time.Now().Add(-time.Second))
		megamind.SessionTaskSweepForTest(c.app)
		c.none()
		require.Equal(t, "", c.say("done", "here", nil))
		c.answer("done", "reported", "here")
	})
}

// The computer went away for good: after a day of silence the opener hears.
func TestSessionTaskComputerGone(t *testing.T) {
	c := newTaskCase(t)
	c.open()
	agent, err := c.app.FindFirstRecordByData("mm_agents", "session_id", c.child)
	require.NoError(t, err)
	c.set("mm_agents", agent.Id, "last_seen", time.Now().Add(-23*time.Hour))
	megamind.SessionTaskSweepForTest(c.app)
	megamind.OmniExpireForTest(c.app)
	c.none()
	c.set("mm_agents", agent.Id, "last_seen", time.Now().Add(-25*time.Hour))
	megamind.SessionTaskSweepForTest(c.app)
	c.answer("failed", "closed", "without a report")
	require.Equal(t, "", c.say("done", "back", nil))
	c.answer("done", "reported", "back")
}

// An mm that does not report for its sessions gets no task, nor does a start
// without a prompt.
func TestSessionTaskOnlyWithTheFeature(t *testing.T) {
	c := newTaskCase(t, "operator_open_project", "operator_open_origin")
	require.NotContains(t, c.start("count the files"), "task_id")
	require.NotContains(t, c.poll()[0], "task_id")
	c.child = uuid.NewString()
	c.hello()
	n, err := c.app.CountRecords("items", dbx.HashExp{"kind": "ask"})
	require.NoError(t, err)
	require.Zero(t, n)

	c = newTaskCase(t)
	require.NotContains(t, c.start("  "), "task_id")
}

// Who may say what about a task.
func TestSessionTaskWhoMayReport(t *testing.T) {
	c := newTaskCase(t)
	c.start("count")
	c.poll()
	// Before its session exists nobody can answer, not even on that computer.
	c.child = uuid.NewString()
	omniHello(t, c.omniTestAPI, c.there, map[string]any{"session_id": c.child, "label": "Another there"})
	require.Equal(t, "forbidden", c.say("done", "x", nil))
	c.hello()
	require.Equal(t, "forbidden", c.toolError(t, c.here, "reply_request", map[string]any{"session_id": c.opener, "id": c.task, "status": "done", "result": "x"}))
	require.Equal(t, "forbidden", c.say("cancelled", "", nil))
	// The person cannot answer for the session in the app.
	require.Equal(t, 403, c.request("POST", "/api/omni/me/requests/"+c.task+"/reply", c.here, map[string]any{"status": "done", "result": "x"}).Code)
	_, _, mate := omniChatPartner(t, c.omniTestAPI, "mate@example.com", "mate", "Mate laptop")
	omniHello(t, c.omniTestAPI, mate, map[string]any{"session_id": sessionTwo, "label": "Mate session"})
	require.Equal(t, "forbidden", c.toolError(t, mate, "reply_request", map[string]any{"session_id": sessionTwo, "id": c.task, "status": "done", "result": "x"}))
	require.Equal(t, "not_found", c.toolError(t, mate, "wait_for", map[string]any{"session_id": sessionTwo, "ids": []any{c.task}, "timeout_s": 0}))
	// What mm says must fit its state, and never carries a success.
	for _, bad := range []struct{ status, by string }{{"done", "closed"}, {"done", "turn_ended"}, {"in_progress", "crashed"}, {"failed", "never_started"}, {"failed", "error"}, {"done", "x"}} {
		require.Equal(t, "invalid_request", c.say(bad.status, "x", map[string]any{"ended_by": bad.by, "seq": 9}), bad)
	}
	require.Equal(t, "secret_detected", c.say("done", "token ghp_"+strings.Repeat("a", 36), nil))
	require.Equal(t, "invalid_request", c.say("done", strings.Repeat("a", 8193), nil))
	c.none()
	require.Equal(t, "", c.ends("turn_ended", strings.Repeat("a", 8192)))
	c.take(t, c.here, c.opener)
	// The opener cancels: it is not told that a turn ended.
	c.tool(t, c.here, "reply_request", map[string]any{"session_id": c.opener, "id": c.task, "status": "cancelled"})
	ready := c.waits()
	require.Equal(t, "cancelled", ready["state"])
	require.NotContains(t, ready, "ended_by")
	require.Equal(t, "conflict", c.say("done", "late", nil))
}

// mm's last word, the session's report and a retry at once: one final state.
func TestSessionTaskEndsOnce(t *testing.T) {
	c := newTaskCase(t)
	c.open()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if i%2 == 0 {
				c.say("done", "42 files", nil)
			} else {
				c.say("in_progress", "I am done.", map[string]any{"ended_by": "turn_ended", "seq": 1})
			}
		})
	}
	wg.Wait()
	c.answer("done", "reported", "42 files")
	c.none()
}

// What the owner opens through a personal agent reads as the owner's own words
// and carries the task beside them. The agent reads the answer, also after it
// connected again and is another session.
func TestSessionTaskOfAPersonalAgent(t *testing.T) {
	c := newTaskCase(t)
	conn := megamind.Connection{ID: "first-connection", Account: megamind.AccountForTest(c.app, c.user.Id), Client: "Muse"}
	call := func(conn megamind.Connection, tool string, args map[string]any) map[string]any {
		t.Helper()
		text, err := c.app.Call(context.Background(), conn, tool, args)
		require.NoError(t, err)
		out := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(text), &out), text)
		return out
	}
	open := func() {
		t.Helper()
		out := call(conn, "session_start", map[string]any{"project_id": "mainframe", "prompt": "review the site", "wait_s": 0})
		c.command, c.task = out["command_id"].(string), out["task_id"].(string)
		item := c.poll()[0].(map[string]any)
		require.Equal(t, "omni-user", item["owner_input"].(map[string]any)["name"])
		require.Equal(t, c.task, item["task_id"])
		c.child, c.seq = uuid.NewString(), 0
		c.hello()
		c.launched(true, "")
		require.Empty(t, c.take(t, c.there, c.child), "a second version of the owner's words")
	}
	open()
	require.Equal(t, "", c.ends("turn_ended", "Which page?"))
	page := call(conn, "read_inbox", nil)
	require.Len(t, page["items"], 1)
	it := page["items"].([]any)[0].(map[string]any)
	require.Equal(t, "turn_ended", it["ended_by"], it)
	require.Contains(t, it["note"], "not a confirmed result")
	ready := call(conn, "wait_for", map[string]any{"ids": []any{c.task}, "timeout_s": 0})["ready"].([]any)[0].(map[string]any)
	require.Equal(t, "in_progress", ready["state"])
	require.Equal(t, "Which page?", ready["result"])
	// It answers in the thread, as the owner.
	call(conn, "send_message", map[string]any{"to": c.child, "body": "The home page", "reply_to": c.task})
	got := c.take(t, c.there, c.child)
	require.Len(t, got, 1)
	require.Equal(t, "person", got[0]["author_kind"], got[0])

	// The person ends the connection and connects the same agent again.
	require.NoError(t, c.app.Disconnect(conn))
	again := conn
	again.ID = "second-connection"
	require.Equal(t, "", c.say("done", "The home page is fine", nil))
	require.Empty(t, call(again, "read_inbox", nil)["items"], "the answer keeps the address of the session that asked")
	ready = call(again, "wait_for", map[string]any{"ids": []any{c.task}, "timeout_s": 0})["ready"].([]any)[0].(map[string]any)
	require.Equal(t, "done", ready["state"])
	require.Equal(t, "reported", ready["ended_by"])
	require.Equal(t, "The home page is fine", ready["result"])
	// Without the id, get_status has it.
	require.Contains(t, fmt.Sprint(call(again, "get_status", nil)["delegations"]), "The home page is fine")
	// Another person's agent reads nothing.
	mate, _, _ := omniChatPartner(t, c.omniTestAPI, "mate@example.com", "mate", "Mate laptop")
	_, err := c.app.Call(context.Background(), megamind.Connection{ID: "mates", Account: megamind.AccountForTest(c.app, mate.Id), Client: "Muse"}, "wait_for", map[string]any{"ids": []any{c.task}, "timeout_s": 0})
	failureCode(t, err, "not_found")

	// Nobody reads it for a day: the message goes, the task stays.
	conn = again
	open()
	require.Equal(t, "", c.say("done", "second answer", nil))
	_, err = c.app.DB().NewQuery("UPDATE items SET expires_at = '2020-01-01 00:00:00.000Z' WHERE kind = 'message'").Execute()
	require.NoError(t, err)
	megamind.OmniExpireForTest(c.app)
	require.Equal(t, "second answer", call(again, "wait_for", map[string]any{"ids": []any{c.task}, "timeout_s": 0})["ready"].([]any)[0].(map[string]any)["result"])
}

// A session outside any project opens one in a project: it is no presence in the
// company, and is answered all the same.
func TestSessionTaskOfAPersonalSession(t *testing.T) {
	c := newTaskCase(t)
	personal := uuid.NewString()
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		return omniToolPayload(t, c.rpcV8(t, c.here, "", "tools/call", map[string]any{"name": name, "arguments": args,
			"_meta": map[string]any{"megamind/session_id": personal, "megamind/personal": map[string]any{"folder": "notes"}}}))
	}
	out := call("session_start", map[string]any{"session_id": personal, "project_id": "mainframe", "prompt": "count", "wait_s": 0})
	c.command, c.task = out["command_id"].(string), out["task_id"].(string)
	c.poll()
	c.child = uuid.NewString()
	c.hello()
	require.Equal(t, "", c.ends("turn_ended", "Which files?"))
	items := pageItems(call("read_inbox", map[string]any{}))
	require.Len(t, items, 1)
	require.Equal(t, "turn_ended", items[0]["ended_by"])
	c.none()
	require.Equal(t, "turn_ended", call("wait_for", map[string]any{"ids": []any{c.task}, "timeout_s": 0})["ready"].([]any)[0].(map[string]any)["ended_by"])
}

// A held wait_for wakes when the turn ends, not only when the task is over.
func TestSessionTaskWakesWaitFor(t *testing.T) {
	c := newTaskCase(t)
	c.open()
	out, wait := c.heldCall(t, c.here, c.opener, "wait_for", map[string]any{"ids": []any{c.task}, "timeout_s": 20})
	// lint:testclock the call is waiting by now; one that is not yet still gets its answer
	time.Sleep(200 * time.Millisecond)
	at := time.Now()
	require.Equal(t, "", c.ends("turn_ended", "Which one?"))
	ready := omniToolPayload(t, <-out)["ready"].([]any)
	wait()
	require.Less(t, time.Since(at), 5*time.Second)
	require.Equal(t, "turn_ended", ready[0].(map[string]any)["ended_by"])
}

// The prompt and the last words of a session are its owner's: a colleague sees
// neither in the history of the two sessions, nor in a search.
func TestSessionTaskIsPrivate(t *testing.T) {
	c := newTaskCase(t)
	c.start("private prompt")
	c.poll()
	c.child = uuid.NewString()
	c.hello()
	require.Equal(t, "", c.ends("turn_ended", "private words"))
	_, matePB, mate := omniChatPartner(t, c.omniTestAPI, "mate@example.com", "mate", "Mate laptop")
	omniHello(t, c.omniTestAPI, mate, map[string]any{"session_id": sessionTwo, "label": "Mate session"})
	seen := func(token, credential, session string) string {
		t.Helper()
		out := c.request("GET", "/api/omni/sessions/"+session+"/history", token, nil)
		require.Equal(t, 200, out.Code)
		caller := sessionTwo
		if credential == c.here {
			caller = c.opener
		}
		return out.Body.String() + fmt.Sprint(c.tool(t, credential, "read_session", map[string]any{"session_id": caller, "session": session, "view": "history"}),
			c.tool(t, credential, "search_workspace", map[string]any{"session_id": caller, "query": "private"}))
	}
	for range 2 {
		for _, session := range []string{c.child, c.opener} {
			require.NotContains(t, seen(matePB, mate, session), "private ")
			require.Contains(t, seen(c.token, c.here, session), "private prompt")
		}
		require.Equal(t, "", c.say("done", "private report", nil))
	}
	n, err := c.app.CountRecords("items", dbx.HashExp{"kind": "handoff"})
	require.NoError(t, err)
	require.Zero(t, n)
}

// A close that failed, or that no computer took, did not end the session: how
// it does end is news, and its late report counts.
func TestSessionTaskStopThatFailed(t *testing.T) {
	for _, taken := range []bool{true, false} {
		c := newTaskCase(t)
		c.open()
		id := c.tool(t, c.here, "stop_session", map[string]any{"session_id": c.opener, "session": c.child})["command_id"].(string)
		if taken {
			c.set("mm_device_commands", id, "available_at", time.Now().Add(-time.Second))
			require.Len(t, c.poll(), 1)
			require.Equal(t, 204, c.request("POST", operatorCommands+"/"+id+"/result", c.there, map[string]any{"ok": false, "error_code": "not_closable"}).Code)
		} else {
			c.set("mm_device_commands", id, "expires_at", time.Now().Add(-time.Second))
		}
		c.hello()
		require.Equal(t, "", c.ends("closed", "useful words"))
		c.answer("failed", "closed", "useful words")
		require.Equal(t, "", c.say("done", "after all", nil))
		c.answer("done", "reported", "after all")
	}
}

// The minute sweep reads the open tasks, not every ask there ever was.
func TestSessionTaskSweepUsesTheStateIndex(t *testing.T) {
	c := newTaskCase(t)
	var plan []struct {
		Detail string `db:"detail"`
	}
	require.NoError(t, c.app.DB().NewQuery("EXPLAIN QUERY PLAN "+megamind.SessionTaskSweepSQL).Bind(dbx.Params{"now": "", "silent": ""}).All(&plan))
	require.Contains(t, plan[0].Detail, "(kind=? AND state=?)")
}
