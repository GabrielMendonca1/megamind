//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

func duetToolFailure(t *testing.T, a *omniTestAPI, token, name string, args map[string]any) map[string]any {
	t.Helper()
	response := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniCall(name, args)), 200)
	require.Equal(t, true, response["result"].(map[string]any)["isError"], response)
	return omniToolPayload(t, response)["error"].(map[string]any)
}

func TestOmniDuetHelloHarness(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	args := map[string]any{"session_id": sessionOne, "project_id": "mainframe", "label": "Claude Duet", "harness": "claude"}
	failure := duetToolFailure(t, a, token, "hello", args)
	require.Equal(t, "invalid_request", failure["code"])
	require.Contains(t, failure["message"], "harness")
	for _, harness := range []string{"pi", "claude-code", "codex", "desktop"} {
		require.Contains(t, failure["message"], harness)
		args["harness"] = harness
		require.Equal(t, harness, a.tool(t, token, "hello", args)["session"].(map[string]any)["harness"])
	}
}

func TestOmniDuetSendToOwnSession(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	for _, s := range []string{sessionOne, sessionTwo} {
		omniHello(t, a, token, map[string]any{"session_id": s, "label": "Claude Duet"})
	}
	// To yourself as a person is ambiguous: name one of your sessions.
	missing := a.toolFailure(t, token, "send_message", map[string]any{"session_id": sessionOne, "to": "@omni-user", "body": "Oi", "request_id": requestIDOne})
	require.Contains(t, missing["message"], "id or label")
	sent := a.tool(t, token, "send_message", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Oi", "request_id": requestIDOne})
	require.Equal(t, sessionTwo, sent["woke"].([]any)[0].(map[string]any)["session_id"])
	require.Equal(t, "invalid_request", a.toolError(t, token, "send_message", map[string]any{"session_id": sessionOne, "to": sessionOne, "body": "Oi", "request_id": requestIDTwo}), "never the sending session itself")
}

func TestOmniDuetExpirePresenceWithoutDeletingSession(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	const beforeOldPurge = "d914aa14-39fc-4276-9ecd-22da1decbb80"
	for _, s := range []string{sessionOne, sessionTwo, beforeOldPurge} {
		omniHello(t, a, token, map[string]any{"session_id": s, "label": "Megamind broker"})
	}
	omniChatAge(t, a, sessionOne, 31*24*time.Hour)
	omniChatAge(t, a, sessionTwo, 23*time.Hour)
	omniChatAge(t, a, beforeOldPurge, 25*time.Hour)
	megamind.OmniExpireForTest(a.app)
	for s, closed := range map[string]bool{sessionOne: true, sessionTwo: false, beforeOldPurge: true} {
		record, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": s})
		require.NoError(t, err)
		require.Equal(t, closed, record.GetBool("closed"))
	}
	// Polling refreshes last_seen, but cannot reopen an expired session.
	a.tool(t, token, "read_inbox", map[string]any{"session_id": sessionOne})
	who := omniPersonByHandle(t, a.tool(t, token, "list_sessions", map[string]any{}), "omni-user")
	require.Empty(t, who["sessions"])
	members := a.tool(t, token, "list_sessions", map[string]any{})["people"].([]any)
	require.NotEmpty(t, members)
	require.Empty(t, members[0].(map[string]any)["sessions"])
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Megamind broker"})
	who = omniPersonByHandle(t, a.tool(t, token, "list_sessions", map[string]any{}), "omni-user")
	require.Len(t, who["sessions"], 1)
}
