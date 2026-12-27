//go:build testing

package megamind_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// Session control, the board and waiting, ported from the v8 names
// (await, task, status, session_*) onto wait_for, claim_area, release_area,
// post_note, read_board, get_status, read_session and stop_session.

// heldCall starts one catalog tool call that may wait, as mm makes it.
func (a *omniTestAPI) heldCall(t *testing.T, token, session, name string, args map[string]any) (<-chan map[string]any, func()) {
	t.Helper()
	call := map[string]any{"session_id": session}
	maps.Copy(call, args)
	out := make(chan map[string]any, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		out <- omniJSON(t, a.mcpCall(token, name, call), 200)
	}()
	return out, func() { <-done }
}

// pendingCommand is the newest device command queued for a session.
func pendingCommand(t *testing.T, a *omniTestAPI, session, _ string) string {
	t.Helper()
	var id string
	require.Eventually(t, func() bool {
		rows, err := a.app.FindRecordsByFilter("mm_device_commands", "", "-created", 20, 0)
		if err != nil {
			return false
		}
		for _, r := range rows {
			if strings.Contains(r.GetString("args"), session) || r.GetString("session") == session {
				id = r.Id
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	return id
}

// A control waiting on a session fails with session_closed when the session
// ends (bye, a stop, or a presence gone stale); the close itself is done.
// (TestOmniV8AwaitFailsControlsWhenSessionCloses)
func TestPortedWaitForFailsControlsWhenSessionCloses(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	caller := uuid.NewString()
	omniHello(t, a, token, map[string]any{"session_id": caller, "label": "Control caller", "harness": "pi"})
	for _, how := range []string{"bye", "bye with close queued", "stop", "stale presence"} {
		t.Run(how, func(t *testing.T) {
			session := uuid.NewString()
			omniHello(t, a, token, map[string]any{"session_id": session, "label": "Control target", "harness": "pi"})
			read, wait := a.heldCall(t, token, caller, "read_session", map[string]any{"session": session, "view": "transcript"})
			defer wait()
			transcript := pendingCommand(t, a, session, "session_transcript")
			waitFor := func(id string) map[string]any {
				return a.tool(t, token, "wait_for", map[string]any{"session_id": caller, "ids": []any{id}, "timeout_s": 0})
			}
			require.Equal(t, []any{transcript}, waitFor(transcript)["pending"])
			var closeID string
			if how == "stop" || how == "bye with close queued" {
				stop := a.tool(t, token, "stop_session", map[string]any{"session_id": caller, "session": session})
				closeID = stop["command_id"].(string)
				require.Equal(t, []any{closeID}, waitFor(closeID)["pending"], "the close command must not fail itself when queued")
			}
			switch how {
			case "bye", "bye with close queued":
				a.tool(t, token, "bye", map[string]any{"session_id": session, "summary": "The session exited"})
				// A later hello must not revive a command from before the bye.
				omniHello(t, a, token, map[string]any{"session_id": session, "label": "Control target", "harness": "pi"})
			case "stop":
				require.Empty(t, waitFor(transcript)["pending"], "stop_session has already closed presence")
				a.tool(t, token, "command_result", map[string]any{"session_id": session, "command_id": closeID, "ok": true})
			case "stale presence":
				_, err := a.app.DB().Update("mm_agents", dbx.Params{"last_seen": "2000-01-01 00:00:00.000Z"}, dbx.HashExp{"session_id": session}).Execute()
				require.NoError(t, err)
			}
			ready := waitFor(transcript)
			require.Empty(t, ready["pending"])
			item := ready["ready"].([]any)[0].(map[string]any)
			require.Equal(t, transcript, item["id"])
			require.Equal(t, "failed", item["state"])
			require.Equal(t, "session_closed", item["error"])
			// The held read ends too, with the failure.
			select {
			case res := <-read:
				payload := omniToolPayload(t, res)
				require.Equal(t, "session_closed", payload["error"], payload)
			case <-time.After(10 * time.Second):
				t.Fatal("the held read_session did not end")
			}
			if closeID != "" {
				closed := waitFor(closeID)["ready"].([]any)[0].(map[string]any)
				require.Equal(t, "done", closed["state"])
			}
		})
	}
}

// Claims: an exclusive claim refuses an overlapping one (area_claimed,
// naming it) and tells its holder; shared claims beside each other are
// allowed and both hear of it; the board and get_status show claims and
// decisions, search finds them; done releases; a stale claim needs
// takeover; hello overlaps are prefix aware. (TestOmniV8BoardAndClaims)
func TestPortedBoardAndClaims(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, partner := omniChatPartner(t, a, "claims-partner@example.com", "partner", "Partner laptop")
	sa, sb := uuid.NewString(), uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": sa, "label": "Agent A session", "project_id": "mainframe"})
	omniHello(t, a, partner, map[string]any{"session_id": sb, "label": "Agent B session", "project_id": "mainframe"})

	claimed := a.tool(t, owner, "claim_area", map[string]any{"session_id": sa, "task": "api-change", "areas": []any{"server/"}})
	require.Len(t, claimed["claims"], 1)

	f := a.toolFailure(t, partner, "claim_area", map[string]any{"session_id": sb, "task": "handler", "areas": []any{"server/api.go"}})
	require.Equal(t, "area_claimed", f["code"])
	require.Equal(t, "areas", f["field"])
	require.Contains(t, f["candidates"].([]any)[0], "server/")
	notices := pageItems(a.inbox(t, owner, sa))
	require.NotEmpty(t, notices)
	require.Contains(t, notices[len(notices)-1]["body"], "overlap in mainframe")

	a.tool(t, partner, "claim_area", map[string]any{"session_id": sb, "task": "web", "areas": []any{"web/**/*.ts"}, "mode": "shared"})
	both := a.tool(t, owner, "claim_area", map[string]any{"session_id": sa, "task": "web2", "areas": []any{"web/src/"}, "mode": "shared"})
	require.Len(t, both["overlaps"], 1)
	require.NotEmpty(t, pageItems(a.inbox(t, partner, sb)))

	a.tool(t, owner, "post_note", map[string]any{"session_id": sa, "kind": "decision", "text": "We use postgres for the queue"})
	status := a.tool(t, owner, "get_status", map[string]any{"session_id": sa, "scope": "project", "project": "mainframe"})
	require.NotEmpty(t, status["board"])
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	require.Contains(t, string(raw), "We use postgres")
	require.Contains(t, string(raw), "api-change")
	require.Contains(t, string(raw), "overlaps")
	hits := a.tool(t, partner, "search_workspace", map[string]any{"session_id": sb, "query": "postgres", "in": "board"})
	require.Len(t, hits["hits"], 1)

	done := a.tool(t, owner, "release_area", map[string]any{"session_id": sa, "task": "api-change", "done": true, "note": "API change merged"})
	require.EqualValues(t, 1, done["released"])
	a.tool(t, partner, "claim_area", map[string]any{"session_id": sb, "task": "handler", "areas": []any{"server/api.go"}})
	_, err = a.app.DB().NewQuery("UPDATE mm_agents SET last_seen = {:old} WHERE session_id = {:s}").Bind(dbx.Params{"old": time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), "s": sb}).Execute()
	require.NoError(t, err)
	f = a.toolFailure(t, owner, "claim_area", map[string]any{"session_id": sa, "task": "again", "areas": []any{"server/api.go#Handler"}})
	require.Equal(t, "claim_stale", f["code"])
	a.tool(t, owner, "claim_area", map[string]any{"session_id": sa, "task": "again", "areas": []any{"server/api.go#Handler"}, "takeover": true})

	omniHello(t, a, owner, map[string]any{"session_id": sa, "label": "Agent A session", "project_id": "mainframe", "paths": []any{"server/"}})
	peer := omniHello(t, a, partner, map[string]any{"session_id": sb, "label": "Agent B session", "project_id": "mainframe", "paths": []any{"server/api.go"}})
	require.Len(t, peer["session"].(map[string]any)["overlaps"], 1)
}

// Held calls past a device's cap answer at once with what is pending and a
// hint. (TestOmniV8HeldCallsOverDeviceCapReturnPending)
func TestPortedHeldCallsOverDeviceCapReturnPending(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	caller, session := uuid.NewString(), uuid.NewString()
	omniHello(t, a, token, map[string]any{"session_id": caller, "label": "Caller pane"})
	omniHello(t, a, token, map[string]any{"session_id": session, "label": "Waiting pane"})
	_, wait := a.heldCall(t, token, caller, "read_session", map[string]any{"session": session, "view": "transcript"})
	id := pendingCommand(t, a, session, "session_transcript")
	for range 3 {
		_, w := a.heldCall(t, token, caller, "wait_for", map[string]any{"ids": []any{id}, "timeout_s": 3})
		t.Cleanup(w)
	}
	// lint:testclock the call is waiting by now; one that is not yet still gets its answer
	time.Sleep(200 * time.Millisecond)
	for range 2 {
		start := time.Now()
		out := a.tool(t, token, "wait_for", map[string]any{"session_id": caller, "ids": []any{id}, "timeout_s": 3})
		require.Less(t, time.Since(start), time.Second)
		require.Equal(t, []any{id}, out["pending"])
		require.NotEmpty(t, out["hint"])
	}
	a.tool(t, token, "bye", map[string]any{"session_id": session, "summary": "done"})
	wait()
}

// get_status names the company, whatever the scope. (TestOmniV8StatusNamesCompany)
func TestPortedStatusNamesCompany(t *testing.T) {
	t.Setenv("MEGAMIND_NAME", "ARCA")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	session := uuid.NewString()
	omniHello(t, a, token, map[string]any{"session_id": session, "label": "Status pane"})
	for _, scope := range []string{"me", "company"} {
		out := a.tool(t, token, "get_status", map[string]any{"session_id": session, "scope": scope})
		require.Equal(t, "ARCA", out["company"])
	}
}

// A person who is offline still gets the message, held for their next
// session; the sender's conversation shows which are held and why, the
// recipient's never says held; a replay keeps its id.
// (TestOmniDuetHeldConversationAndChatReadCursor, TestOmniDuetSendWithoutOpenSession;
// send_message holds where send refused with no_active_session)
func TestPortedHeldConversation(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "reader@example.com", "reader", "Other device")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Reader session", "inbox_pin": false})
	first := a.send(t, token, sessionOne, map[string]any{"to": "@reader", "body": "first", "request_id": omniUUIDn(1)})
	require.Equal(t, false, first["held"])
	a.tool(t, other, "bye", map[string]any{"session_id": sessionTwo, "summary": "Closed"})
	require.Equal(t, first["id"], a.send(t, token, sessionOne, map[string]any{"to": "@reader", "body": "first", "request_id": omniUUIDn(1)})["id"], "a replay keeps its id")
	ids := []any{first["id"]}
	for i := 2; i <= 4; i++ {
		sent := a.send(t, token, sessionOne, map[string]any{"to": "@reader", "body": "held", "request_id": omniUUIDn(i)})
		require.Equal(t, true, sent["held"])
		ids = append(ids, sent["id"])
	}
	mine := pageItems(a.tool(t, token, "read_inbox", map[string]any{"session_id": sessionOne, "with": "@reader"}))
	require.Len(t, mine, 4)
	for i, item := range mine {
		require.Equal(t, ids[i], item["id"])
		if i > 0 {
			require.Equal(t, true, item["held"])
			require.Contains(t, item["held_reason"], "Nenhuma sessão")
		}
	}
	omniHello(t, a, other, map[string]any{"session_id": coreSessionTwin, "label": "Reader again", "inbox_pin": false})
	recipient := pageItems(a.tool(t, other, "read_inbox", map[string]any{"session_id": coreSessionTwin, "with": "@omni-user"}))
	require.Len(t, recipient, 4)
	require.NotContains(t, recipient[3], "held")
}

// A device credential acting as its owner opens, steers, reads and stops its
// own sessions; its controls say via device; another person cannot; the
// owner's browser can turn session control off for the device; an OAuth
// client without a grant is narrowed; all of it is audited.
// (TestOmniV8DeviceTokenControl)
func TestPortedDeviceTokenControl(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, device := a.enroll(t)
	desktop := "e3333333-3333-4333-8333-333333333333"
	omniHello(t, a, pi, map[string]any{"session_id": desktop, "harness": "desktop", "label": "Owner desktop", "features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	mine := uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": mine, "label": "Owner pi session"})
	caller := uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": caller, "label": "Owner caller session"})
	started := a.tool(t, pi, "start_session", map[string]any{"session_id": caller, "project": "mainframe", "prompt": "run tests"})
	pending, _ := started["pending"].(map[string]any)
	commandID, _ := started["command_id"].(string)
	if commandID == "" {
		commandID, _ = pending["await_id"].(string)
	}
	command, err := a.app.FindRecordById("mm_device_commands", commandID)
	require.NoError(t, err, "%v", started)
	require.Equal(t, device, command.GetString("device"))
	require.Empty(t, command.GetString("oauth_client_id"))
	steer := a.tool(t, pi, "steer_session", map[string]any{"session_id": caller, "session": "Owner pi session", "input": "also lint"})
	require.Equal(t, true, steer["delivered"])
	items := pageItems(a.inbox(t, pi, mine))
	require.NotEmpty(t, items)
	last := items[len(items)-1]
	require.Equal(t, "also lint", last["body"])
	require.Equal(t, a.user.Id, last["from_owner_id"])
	stop := a.tool(t, pi, "stop_session", map[string]any{"session_id": caller, "session": mine[:8]})
	require.Equal(t, true, stop["closed"])
	require.Equal(t, true, a.tool(t, pi, "stop_session", map[string]any{"session_id": caller, "session": mine})["already"])

	alive := uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": alive, "label": "Transcript pi"})
	_, held := a.heldCall(t, pi, caller, "read_session", map[string]any{"session": alive, "view": "transcript"})
	transcript := pendingCommand(t, a, alive, "session_transcript")
	control, err := a.app.FindRecordById("mm_device_commands", transcript)
	require.NoError(t, err)
	require.Empty(t, control.GetString("oauth_client_id"), "a control queued by a device credential")
	_, _, other := omniChatPartner(t, a, "v8-other@example.com", "other", "Other laptop")
	otherSession := uuid.NewString()
	omniHello(t, a, other, map[string]any{"session_id": otherSession, "label": "Other person session"})
	f := a.toolFailure(t, other, "stop_session", map[string]any{"session_id": otherSession, "session": alive})
	require.Equal(t, "not_your_session", f["code"])
	// The opt-out is set from a browser login only, by the device's owner.
	require.Equal(t, 401, a.request("PUT", "/api/omni/devices/"+device+"/operator", pi, map[string]any{"enabled": false}).Code)
	otherUser, err := a.app.FindFirstRecordByFilter("users", "email = 'v8-other@example.com'")
	require.NoError(t, err)
	otherBrowser, err := otherUser.NewAuthToken()
	require.NoError(t, err)
	require.Equal(t, 404, a.request("PUT", "/api/omni/devices/"+device+"/operator", otherBrowser, map[string]any{"enabled": false}).Code)
	require.Equal(t, map[string]any{"id": device, "operator": false}, omniJSON(t, a.request("PUT", "/api/omni/devices/"+device+"/operator", a.token, map[string]any{"enabled": false}), 200))
	f = a.toolFailure(t, pi, "stop_session", map[string]any{"session_id": caller, "session": alive})
	require.Equal(t, "forbidden", f["code"])
	require.Contains(t, f["hint"], "turned off")
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	f = a.toolFailure(t, duet, "stop_session", map[string]any{"session_id": sessionTwo, "session": alive})
	require.Equal(t, "scope_missing", f["code"])
	audits, err := a.app.FindRecordsByFilter("mm_operator_audit", "actor = {:a} && action = 'start_session'", "", 10, 0, dbx.Params{"a": a.user.Id})
	require.NoError(t, err)
	require.NotEmpty(t, audits)
	a.tool(t, pi, "bye", map[string]any{"session_id": alive, "summary": "done"})
	held()
}

// A busy session is steered from the owner's own pane (visible or hidden):
// another device of the owner cannot speak as that pane; the steer is
// pending until the receiver hands back the page it read, then read; only
// the sender can wait for it. (TestOmniV8SteerBusySessionFromOwnedPane)
func TestPortedSteerBusySessionFromOwnedPane(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hidden bool
	}{{"visible", false}, {"hidden", true}} {
		t.Run(tc.name, func(t *testing.T) {
			a := newOmniTestAPI(t)
			sender, _ := a.enrollLabeled(t, "Gabriel device A")
			receiver, _ := a.enrollLabeled(t, "Gabriel device B")
			source := map[string]any{"session_id": sessionOne, "label": "Gabriel pane A", "agent_protocol": "v7"}
			if tc.hidden {
				source["hidden"] = true
			}
			omniHello(t, a, sender, source)
			omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Gabriel busy B", "agent_protocol": "v7", "idle": false})
			mode := "queue"
			if tc.hidden {
				mode = "interrupt"
			}
			args := map[string]any{"session_id": sessionOne, "session": sessionTwo, "input": "also lint", "mode": mode}
			require.Equal(t, "forbidden", a.toolError(t, receiver, "steer_session", args))
			steer := a.tool(t, sender, "steer_session", args)
			require.Equal(t, true, steer["delivered"])
			require.Equal(t, "working", steer["state"])
			id := steer["id"].(string)
			wait := map[string]any{"session_id": sessionOne, "ids": []any{id}, "timeout_s": 0}
			pending := a.tool(t, sender, "wait_for", wait)
			require.Equal(t, []any{id}, pending["pending"])
			require.Equal(t, []any{map[string]any{"id": id, "kind": "steer", "state": "delivered"}}, pending["pending_steers"])
			require.Equal(t, "not_found", a.toolError(t, receiver, "wait_for", map[string]any{"session_id": sessionTwo, "ids": []any{id}, "timeout_s": 0}))
			page := a.inbox(t, receiver, sessionTwo)
			items := pageItems(page)
			require.Len(t, items, 1)
			item := items[0]
			require.Equal(t, steer["id"], item["id"])
			require.Equal(t, "also lint", item["body"])
			require.Equal(t, map[string]any{"mode": mode}, item["steer"])
			require.Equal(t, []any{id}, a.tool(t, sender, "wait_for", wait)["pending"], "reading a receipt page is not an ack")
			a.receipt(t, receiver, sessionTwo, page)
			ready := a.tool(t, sender, "wait_for", wait)
			require.Empty(t, ready["pending"])
			require.Equal(t, []any{map[string]any{"id": id, "kind": "steer", "state": "read"}}, ready["ready"])
			require.Equal(t, a.user.Id, item["from_owner_id"])
			require.Equal(t, "device", item["from_via"])
			require.Equal(t, true, item["from_self"])
			if tc.hidden {
				raw, err := json.Marshal(item)
				require.NoError(t, err)
				require.NotContains(t, string(raw), sessionOne)
			} else {
				require.Equal(t, sessionOne, item["from"].(map[string]any)["session_id"])
			}
		})
	}
}

// start_session from a hidden (personal) caller holds until the child says
// hello with the command, and reports the child and its origin.
// (TestOmniV8SessionStartWaitsForChildOfHiddenCaller)
func TestPortedStartSessionWaitsForChildOfHiddenCaller(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	caller, child := uuid.NewString(), uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "My desktop", "features": []any{"operator_open_project", "operator_open_worktree", "operator_open_origin"}, "mapped_projects": []any{"mainframe"}})
	require.Contains(t, omniHello(t, a, pi, map[string]any{"session_id": caller, "label": "Personal pane", "agent_protocol": "v7", "hidden": true})["features"], "hidden_sessions")
	out, wait := a.heldCall(t, pi, caller, "start_session", map[string]any{"project": "mainframe", "prompt": "run tests", "worktree": true})
	var command map[string]any
	require.Eventually(t, func() bool {
		items := omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"].([]any)
		if len(items) > 0 {
			command = items[0].(map[string]any)
		}
		return command != nil
	}, 3*time.Second, 50*time.Millisecond, "waiting call must make the command available to mm")
	id := command["id"].(string)
	require.Equal(t, caller, command["args"].(map[string]any)["origin_session_id"])
	require.Equal(t, 204, a.request("POST", operatorCommands+"/"+id+"/result", pi, map[string]any{"ok": true}).Code)
	select {
	case <-out:
		t.Fatal("start_session returned before the child's hello")
	case <-time.After(100 * time.Millisecond):
	}
	omniHello(t, a, pi, map[string]any{"session_id": child, "label": "Started session", "agent_protocol": "v7", "open_command_id": id})
	payload := omniToolPayload(t, <-out)
	wait()
	require.Equal(t, id, payload["command_id"])
	require.Equal(t, "started", payload["state"])
	require.Subset(t, payload["session"], map[string]any{"session_id": child, "origin_session_id": caller})
	ready := a.tool(t, pi, "wait_for", map[string]any{"session_id": caller, "ids": []any{id}, "timeout_s": 0})["ready"].([]any)[0].(map[string]any)
	require.Equal(t, "done", ready["state"])
	require.Equal(t, child, ready["session_id"])
}

// A worktree start names a safe branch (or none); the command carries the
// worktree and the caller as origin; the launched session keeps that origin
// through heartbeats, and get_status, read_session and wait_for show it.
// (TestOmniV8SessionStartWorktreeAndOrigin; an explicit other origin was an
// argument of session_start only)
func TestPortedStartSessionWorktreeAndOrigin(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	caller := uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "My desktop", "features": []any{"operator_open_project", "operator_open_worktree", "operator_open_origin"}, "mapped_projects": []any{"mainframe"}})
	omniHello(t, a, pi, map[string]any{"session_id": caller, "label": "Caller session"})
	for _, args := range []map[string]any{
		{"worktree": true, "branch": "fix/../bad"},
		{"worktree": true, "branch": "x.lock/nested"},
		{"worktree": true, "base": "-bad"},
		{"worktree": true, "path": "/tmp"},
	} {
		call := map[string]any{"session_id": caller, "project": "mainframe"}
		maps.Copy(call, args)
		require.Equal(t, "invalid_request", a.toolError(t, pi, "start_session", call), "%v", args)
	}
	require.Empty(t, omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"])
	for _, tc := range []struct {
		args     map[string]any
		worktree any
	}{{map[string]any{"worktree": true, "branch": "fix/login"}, map[string]any{"branch": "fix/login"}}, {map[string]any{"worktree": true}, true}} {
		call := map[string]any{"project": "mainframe", "prompt": "run tests"}
		maps.Copy(call, tc.args)
		out, wait := a.heldCall(t, pi, caller, "start_session", call)
		var item map[string]any
		require.Eventually(t, func() bool {
			queued := omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"].([]any)
			if len(queued) == 1 {
				item = queued[0].(map[string]any)
			}
			return item != nil
		}, 3*time.Second, 50*time.Millisecond)
		id := item["id"].(string)
		require.Equal(t, map[string]any{"harness": "pi", "project_id": "mainframe", "prompt": "run tests", "worktree": tc.worktree, "origin_session_id": caller}, item["args"])
		launched := uuid.NewString()
		hello := omniHello(t, a, pi, map[string]any{"session_id": launched, "label": "Launched session", "open_command_id": id})
		require.Equal(t, caller, hello["session"].(map[string]any)["origin_session_id"])
		require.Equal(t, 204, a.request("POST", operatorCommands+"/"+id+"/result", pi, map[string]any{"ok": true}).Code)
		<-out
		wait()
		// A heartbeat need not keep sending the binding to retain the origin.
		hello = omniHello(t, a, pi, map[string]any{"session_id": launched, "label": "Launched session"})
		require.Equal(t, caller, hello["session"].(map[string]any)["origin_session_id"])
		var found map[string]any
		for _, session := range a.tool(t, pi, "get_status", map[string]any{"session_id": caller, "scope": "me"})["sessions"].([]any) {
			if s := session.(map[string]any); s["session_id"] == launched {
				found = s
			}
		}
		require.Equal(t, caller, found["origin_session_id"])
		read := a.tool(t, pi, "read_session", map[string]any{"session_id": caller, "session": launched})
		require.Equal(t, caller, read["session"].(map[string]any)["origin_session_id"])
		ready := a.tool(t, pi, "wait_for", map[string]any{"session_id": caller, "ids": []any{id}, "timeout_s": 0})["ready"].([]any)[0].(map[string]any)
		require.Equal(t, launched, ready["session_id"])
		require.Equal(t, caller, ready["session_item"].(map[string]any)["origin_session_id"])
	}
}

// A granted client's controls: never on another person's session; a start
// is queued, polled once by the device, done with the launched session; a
// transcript is a control item in the session's inbox, its result purged in
// time; a message to the owner reaches the owner's pinned session, via
// oauth; a repeated close is the same close, survives the heartbeat, and
// falls back to the device when an older mm cannot do it.
// (TestOmniOperatorCommandsAndAttachments; attachments: TestPortedDuetAttachments)
func TestPortedOperatorCommands(t *testing.T) {
	a := newOmniTestAPI(t)
	pi, device := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "other@example.com", "other", "Other laptop")
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close read speak attach"))
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "label": "Duet session"})
	omniHello(t, a, pi, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Desktop session"})
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "Pi session", "inbox_pin": true, "pid": 123, "pid_birth": "2026-01-01T00:00:00Z"})
	omniHello(t, a, other, map[string]any{"session_id": coreSessionMate, "label": "Other session"})
	require.Contains(t, []string{"forbidden", "not_your_session"}, a.toolError(t, duet, "stop_session", map[string]any{"session_id": sessionTwo, "session": coreSessionMate}))
	status := func(id string) map[string]any {
		out := a.tool(t, duet, "wait_for", map[string]any{"session_id": sessionTwo, "ids": []any{id}, "timeout_s": 0})
		for _, list := range []string{"ready", "pending_commands"} {
			if items, ok := out[list].([]any); ok && len(items) > 0 {
				return items[0].(map[string]any)
			}
		}
		return map[string]any{"state": "pending"}
	}
	poll := func() []any { return omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"].([]any) }
	started, wait := a.heldCall(t, duet, sessionTwo, "start_session", map[string]any{"harness": "codex", "cwd": "/repo", "prompt": "initial"})
	var id string
	require.Eventually(t, func() bool {
		items := poll()
		if len(items) > 0 {
			id = items[0].(map[string]any)["id"].(string)
		}
		return id != ""
	}, 3*time.Second, 50*time.Millisecond)
	require.Empty(t, poll(), "polled once")
	require.Equal(t, 404, a.request("POST", operatorCommands+"/"+id+"/result", other, map[string]any{"ok": true}).Code)
	omniHello(t, a, pi, map[string]any{"session_id": coreSessionTwin, "label": "Launched session", "open_command_id": id})
	require.Equal(t, 204, a.request("POST", operatorCommands+"/"+id+"/result", pi, map[string]any{"ok": true, "terminal_handle": "t1"}).Code)
	<-started
	wait()
	done := status(id)
	require.Equal(t, "done", done["state"])
	require.Equal(t, coreSessionTwin, done["session_id"])

	_, held := a.heldCall(t, duet, sessionTwo, "read_session", map[string]any{"session": sessionOne, "view": "transcript"})
	transcriptID := pendingCommand(t, a, sessionOne, "session_transcript")
	page := a.inbox(t, pi, sessionOne)
	var control map[string]any
	for _, item := range pageItems(page) {
		if item["kind"] == "control" {
			control = item
		}
	}
	require.Equal(t, map[string]any{"kind": "control", "action": "transcript", "command_id": transcriptID, "id": transcriptID, "limit": float64(20), "from_via": "oauth", "from_owner_id": a.user.Id, "from_self": true}, control)
	a.receipt(t, pi, sessionOne, page)
	transcript := []map[string]any{{"role": "user", "at": "2026-01-01T00:00:00Z", "text": "not in audit"}}
	a.tool(t, pi, "command_result", map[string]any{"session_id": sessionOne, "command_id": transcriptID, "ok": true, "transcript": transcript})
	held()
	record, err := a.app.FindRecordById("mm_device_commands", transcriptID)
	require.NoError(t, err)
	require.Contains(t, record.GetString("result"), "not in audit")
	_, err = a.app.DB().Update("mm_device_commands", dbx.Params{"transcript_purge_at": "2000-01-01 00:00:00.000Z"}, dbx.HashExp{"id": transcriptID}).Execute()
	require.NoError(t, err)
	require.NotContains(t, fmt.Sprint(status(transcriptID)), "not in audit")

	self := a.send(t, duet, sessionTwo, map[string]any{"to": "@omni-user", "body": "speak", "project": "mainframe", "request_id": requestIDOne})
	require.Equal(t, sessionOne, self["delivery"].(map[string]any)["session_id"])
	require.Equal(t, "oauth", pageItems(a.inbox(t, pi, sessionOne))[0]["from_via"])
	a.take(t, pi, sessionOne)

	closeID := a.tool(t, duet, "stop_session", map[string]any{"session_id": sessionTwo, "session": sessionOne})["command_id"].(string)
	// A repeated close is the same close: the session is already closing.
	require.Equal(t, true, a.tool(t, duet, "stop_session", map[string]any{"session_id": sessionTwo, "session": sessionOne})["already"])
	require.Empty(t, poll())
	require.Contains(t, fmt.Sprint(pageItems(a.inbox(t, pi, sessionOne))), closeID)
	// An older mm answers the session's control with unsupported: the close
	// waits for the device, available at once.
	a.tool(t, pi, "command_result", map[string]any{"session_id": sessionOne, "command_id": closeID, "ok": false, "error_code": "unsupported"})
	closing := poll()[0].(map[string]any)
	require.Equal(t, closeID, closing["id"])
	require.Equal(t, float64(123), closing["pid"])
	stored, err := a.app.FindRecordById("mm_device_commands", closeID)
	require.NoError(t, err)
	require.Equal(t, device, stored.GetString("device"))
	require.Equal(t, 204, a.request("POST", operatorCommands+"/"+closeID+"/result", pi, map[string]any{"ok": true}).Code)
	require.Equal(t, "done", status(closeID)["state"])
	audit := a.request("GET", "/api/omni/me/operator-audit", pi, nil)
	require.Equal(t, 200, audit.Code)
	require.NotContains(t, audit.Body.String(), "not in audit")
}

// The Duet sends files to its owner's own sessions: a client granted attach
// lists attachment_upload and send_message's attachment_ids (nobody else
// does), uploads in chunks and sends; the owner's device downloads the file,
// another person cannot; a client without attach is refused.
// (TestOmniOperatorCommandsAndAttachments, the attachment half)
func TestPortedDuetAttachments(t *testing.T) {
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "other@example.com", "other", "Other laptop")
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close read speak attach"))
	plainClient, plainApprove, _ := operatorConsent(t, a)
	plain := operatorRedeem(t, a, plainClient, plainApprove(a.token, "read speak"))
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "label": "Duet session"})
	omniHello(t, a, plain, map[string]any{"session_id": coreSessionMate, "label": "Plain connector"})
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "Pi session", "inbox_pin": true})
	listed := func(token string) (bool, bool) {
		upload, ids := false, false
		for _, raw := range a.hubCall(t, token, "", "tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			switch tool["name"] {
			case "attachment_upload":
				upload = true
			case "send_message":
				_, ids = tool["inputSchema"].(map[string]any)["properties"].(map[string]any)["attachment_ids"]
			}
		}
		return upload, ids
	}
	for token, want := range map[string]bool{duet: true, plain: false, pi: false} {
		upload, ids := listed(token)
		require.Equal(t, want, upload)
		require.Equal(t, want, ids)
	}
	data := []byte(strings.Repeat("a", 300<<10))
	b64 := base64.StdEncoding.EncodeToString
	upload := map[string]any{"name": "large.txt", "mime": "text/plain", "size": len(data), "sha256": fmt.Sprintf("%x", sha256.Sum256(data)), "offset": 0, "chunk_base64": b64(data[:256<<10])}
	first := a.tool(t, duet, "attachment_upload", upload)
	require.Equal(t, false, first["complete"])
	upload["upload_id"], upload["offset"], upload["chunk_base64"] = first["upload_id"], 256<<10, b64(data[256<<10:])
	completed := a.tool(t, duet, "attachment_upload", upload)
	require.Equal(t, true, completed["complete"])
	sent := a.send(t, duet, sessionTwo, map[string]any{"to": sessionOne, "body": "Here is the file", "attachment_ids": []any{completed["attachment_id"]}, "request_id": requestIDOne})
	path := "/api/omni/messages/" + sent["id"].(string) + "/attachments/large.txt"
	downloaded := a.request("GET", path, pi, nil)
	require.Equal(t, 200, downloaded.Code)
	require.Equal(t, len(data), downloaded.Body.Len())
	require.Equal(t, 403, a.request("GET", path, other, nil).Code)
	require.Equal(t, "oauth", pageItems(a.inbox(t, pi, sessionOne))[0]["from_via"])
	// Another person cannot get the file, so an ask with one is refused: it must
	// not arrive without it.
	for _, call := range []map[string]any{
		{"to": "@other", "project": "home", "body": "See the file", "ask": true, "attachment_ids": []any{completed["attachment_id"]}},
		{"to": "@other", "project": "home", "body": "See the file", "attachment_ids": []any{completed["attachment_id"]}},
	} {
		call["session_id"] = sessionTwo
		require.Equal(t, "forbidden", a.toolError(t, duet, "send_message", call))
	}
	require.Equal(t, "forbidden", a.toolError(t, duet, "send", map[string]any{"session_id": sessionTwo, "to": "@other", "project_id": "home", "body": "See the file", "request_id": requestIDTwo,
		"ask": map[string]any{"title": "Look"}, "attachments": []any{map[string]any{"name": "a.txt", "mime": "text/plain", "data_base64": b64([]byte("a"))}}}))
	asks, err := a.app.FindRecordsByFilter("items", "kind = 'ask'", "", 0, 0)
	require.NoError(t, err)
	require.Empty(t, asks)
	require.Equal(t, "forbidden", a.toolError(t, plain, "attachment_upload", upload))
	require.Equal(t, "forbidden", a.sendError(t, plain, coreSessionMate, map[string]any{"to": sessionOne, "body": "x", "attachment_ids": []any{completed["attachment_id"]}, "request_id": requestIDTwo}))
}
