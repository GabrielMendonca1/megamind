//go:build testing

package megamind_test

import (
	"encoding/json"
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
	for k, v := range args {
		call[k] = v
	}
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
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	session := uuid.NewString()
	omniHello(t, a, token, map[string]any{"session_id": session, "label": "Status pane"})
	t.Setenv("MEGAMIND_NAME", "ARCA")
	for _, scope := range []string{"me", "company"} {
		out := a.tool(t, token, "get_status", map[string]any{"session_id": session, "scope": scope})
		require.Equal(t, "ARCA", out["company"])
	}
}
