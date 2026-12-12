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

func TestOmniDuetSendWithoutOpenSession(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "offline@example.com", "offline", "Other device")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	args := map[string]any{"session_id": sessionOne, "to": "@offline", "body": "Oi", "request_id": requestIDOne}
	assertOffline := func() {
		failure := duetToolFailure(t, a, token, "send", args)
		require.Equal(t, "no_active_session", failure["code"])
		require.Contains(t, failure["message"], "@offline")
		require.Contains(t, failure["message"], "request")
	}
	assertOffline()
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Other agent", "inbox_pin": false})
	sent := a.tool(t, token, "send", args)
	require.False(t, sent["held"].(bool))
	a.tool(t, other, "bye", map[string]any{"session_id": sessionTwo, "summary": "Closed"})
	require.Equal(t, sent["id"], a.tool(t, token, "send", args)["id"], "existing send must still replay")
	args["request_id"] = requestIDTwo
	assertOffline()
}

func TestOmniDuetSendToOwnSession(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	for _, s := range []string{sessionOne, sessionTwo} {
		omniHello(t, a, token, map[string]any{"session_id": s, "label": "Claude Duet"})
	}
	args := map[string]any{"session_id": sessionOne, "to": "@omni-user", "body": "Oi", "request_id": requestIDOne}
	missing := duetToolFailure(t, a, token, "send", args)
	require.Contains(t, missing["message"], "to_session")
	args["to_session"] = sessionOne
	self := duetToolFailure(t, a, token, "send", args)
	require.Contains(t, self["message"], "sending session itself")
	args["to_session"] = sessionTwo
	sent := a.tool(t, token, "send", args)
	require.Equal(t, sessionTwo, sent["woke"].([]any)[0].(map[string]any)["session_id"])
	args["to"] = sessionOne
	delete(args, "to_session")
	require.Contains(t, duetToolFailure(t, a, token, "send", args)["message"], "sending session itself")
}

func TestOmniDuetHeldConversationAndChatReadCursor(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "reader@example.com", "reader", "Other device")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Reader session", "inbox_pin": false})
	first := a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "@reader", "body": "first", "request_id": omniUUIDn(1)})
	omniChatAge(t, a, sessionTwo, 30*time.Minute)
	require.Equal(t, "no_active_session", a.toolError(t, token, "send", map[string]any{"session_id": sessionOne, "to": "@reader", "body": "stale only", "request_id": omniUUIDn(22)}))

	ids := []any{first["id"]}
	for i := 2; i <= 4; i++ {
		sent := a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "@reader", "hold_when_offline": true, "body": "held", "request_id": omniUUIDn(i)})
		require.Equal(t, true, sent["held"])
		ids = append(ids, sent["id"])
	}
	legacy := map[string]any{"session_id": sessionOne, "channel": "reader", "limit": 2}
	modern := map[string]any{"session_id": sessionOne, "with": "@reader", "limit": 2}
	for name, args := range map[string]map[string]any{"chat_read": legacy, "read": modern} {
		items := a.tool(t, token, name, args)["items"].([]any)
		require.Len(t, items, 2)
		for i, raw := range items {
			item := raw.(map[string]any)
			require.Equal(t, ids[i+2], item["id"])
			require.Equal(t, true, item["held"])
			require.Contains(t, item["held_reason"], "Nenhuma sessão")
		}
	}
	legacy["since"] = ids[0]
	page := a.tool(t, token, "chat_read", legacy)["items"].([]any)
	require.Len(t, page, 2)
	require.Equal(t, ids[1], page[0].(map[string]any)["id"])
	require.Equal(t, ids[2], page[1].(map[string]any)["id"])
	recipient := a.tool(t, other, "read", map[string]any{"session_id": sessionTwo, "with": "@omni-user"})["items"].([]any)
	require.Len(t, recipient, 4)
	require.NotContains(t, recipient[3], "held")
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
	a.tool(t, token, "read", map[string]any{"session_id": sessionOne})
	who := omniPersonByHandle(t, a.tool(t, token, "who", map[string]any{}), "omni-user")
	require.Empty(t, who["sessions"])
	members := a.tool(t, token, "chat_members", map[string]any{})["items"].([]any)
	require.NotEmpty(t, members)
	require.Empty(t, members[0].(map[string]any)["sessions"])
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Megamind broker"})
	who = omniPersonByHandle(t, a.tool(t, token, "who", map[string]any{}), "omni-user")
	require.Len(t, who["sessions"], 1)
}
