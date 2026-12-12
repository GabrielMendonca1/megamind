//go:build testing

package megamind_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// guardedTool calls one tool as the ARCA MCP proxy does for Claude Code and
// Codex: same device bearer plus the v7 runtime guard header.
func (a *omniTestAPI) guardedTool(t *testing.T, token, name string, args map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(omniCall(name, args))
	req := httptest.NewRequest("POST", "https://mainframe.example/api/omni/mcp", bytes.NewReader(b))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Megamind-Runtime-Guard", "v7")
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	return omniJSON(t, rec, 200)
}

func TestOmniV7GuardedClaudeCodeIsEligible(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "cc-target@example.com", "cc-target", "Recipient device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	claude := map[string]any{"session_id": sessionTwo, "harness": "claude-code", "project_id": "mainframe", "label": "Claude Code", "agent_protocol": "v7", "inbox_pin": true}

	// Without the runtime guard a non-Pi declaration is refused, as before.
	require.Equal(t, "invalid_request", a.toolError(t, receiver, "hello", claude))
	hidden := map[string]any{"session_id": chatSessionEnzoNew, "harness": "codex", "project_id": "mainframe", "label": "Codex personal", "agent_protocol": "v7", "hidden": true}
	require.Equal(t, "invalid_request", a.toolError(t, receiver, "hello", hidden))

	hello := a.guardedTool(t, receiver, "hello", claude)
	require.NotContains(t, hello["result"].(map[string]any), "isError", hello)
	require.NotContains(t, a.guardedTool(t, receiver, "hello", hidden)["result"].(map[string]any), "isError")

	sent := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@cc-target", "body": "Person item", "hold_when_offline": true, "request_id": omniUUIDn(901)})
	delivery := sent["delivery"].(map[string]any)
	require.Equal(t, sessionTwo, delivery["session_id"], "the explicitly pinned guarded Claude Code session wins")

	batch := a.tool(t, receiver, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	items := batch["items"].([]any)
	require.Len(t, items, 1)
	ref := items[0].(map[string]any)["reply_ref"].(string)
	committed := a.tool(t, receiver, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	require.Equal(t, "committed", committed["intake"].([]any)[0].(map[string]any)["state"])

	reply := a.tool(t, receiver, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "reply_to": ref, "body": "Typed reply", "request_id": omniUUIDn(902),
		"turn_origin": map[string]any{"kind": "data"}}})
	require.Contains(t, reply["message"].(map[string]any)["id"], "chat:")

	// A later hello without the declaration (old proxy, desktop heartbeat) clears it.
	delete(claude, "agent_protocol")
	a.tool(t, receiver, "hello", claude)
	again := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@cc-target", "body": "Second item", "hold_when_offline": true, "request_id": omniUUIDn(903)})
	// It falls back to legacy election instead of holding the item.
	require.Equal(t, "queued", again["delivery"].(map[string]any)["state"])
	require.Equal(t, sessionTwo, again["delivery"].(map[string]any)["session_id"])
}

func TestOmniV7CatalogAdvertisesEnvelopes(t *testing.T) {
	a := newOmniTestAPI(t)
	device, _ := a.enroll(t)
	list := func() map[string]map[string]any {
		tools := omniJSON(t, a.request("POST", "/api/omni/mcp", device, omniRPCBody("tools/list", map[string]any{})), 200)["result"].(map[string]any)["tools"].([]any)
		out := map[string]map[string]any{}
		for _, raw := range tools {
			tool := raw.(map[string]any)
			out[tool["name"].(string)] = tool["inputSchema"].(map[string]any)
		}
		return out
	}
	legacy := list()
	require.NotContains(t, legacy["send"]["properties"], "v7")
	require.Contains(t, legacy["send"]["required"], "body")

	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	tools := list()
	send := tools["send"]["properties"].(map[string]any)["v7"].(map[string]any)["properties"].(map[string]any)
	for _, key := range []string{"to", "thread", "reply_to", "parts", "refs", "repo", "request_id"} {
		require.Contains(t, send, key)
	}
	for _, key := range []string{"turn_origin", "prompt_parts", "include_user_request"} {
		require.NotContains(t, send, key, "runtime-only fields are never model-facing")
	}
	require.Empty(t, tools["send"]["required"])
	view := tools["read"]["properties"].(map[string]any)["v7"].(map[string]any)["properties"].(map[string]any)["view"].(map[string]any)
	require.ElementsMatch(t, []any{"inbox", "rooms", "room", "thread", "board"}, view["enum"])
	require.Contains(t, tools["who"]["properties"].(map[string]any)["v7"].(map[string]any)["properties"], "room")
	task := tools["reply"]["properties"].(map[string]any)["v7"].(map[string]any)["properties"].(map[string]any)
	require.ElementsMatch(t, []any{"open", "claim", "drop", "handoff", "done"}, task["op"].(map[string]any)["enum"])
	require.NotContains(t, task, "bound_repo")
	require.Contains(t, tools["hello"]["properties"], "follow")
	require.Contains(t, tools["hello"]["properties"], "active_task")
}

func TestOmniV7ClosedOAuthRequesterKeepsReply(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close read speak attach"))
	const origin = "7c1f3a52-9d4e-4b8a-a6f0-2e5d8c91b347"
	const coordinator = "01a2370b-ee3f-7038-86ec-496f8d3c8fa1"
	omniHello(t, a, duet, map[string]any{"session_id": origin, "label": "Claude Duet", "harness": "claude-code"})
	omniHello(t, a, pi, map[string]any{"session_id": coordinator, "label": "Coordinator", "agent_protocol": "v7"})
	omniHello(t, a, pi, map[string]any{"session_id": sessionTwo, "label": "riva-radar-licitacoes", "agent_protocol": "v7", "inbox_pin": true})
	created := a.tool(t, duet, "request_create", map[string]any{"from_session": origin, "to": coordinator, "title": "Check", "body": "Please check", "request_id": requestIDOne})
	require.Equal(t, "oauth", created["from_via"])
	id := created["id"].(string)
	ref := "request:" + id
	// Duet does not heartbeat. Model expiry without reopening it for the read below.
	_, err := a.app.DB().NewQuery(`UPDATE mm_agents SET closed = true,
 last_seen = (SELECT created FROM mm_requests WHERE id = {:id}) WHERE session_id = {:session}`).
		Bind(map[string]any{"id": id, "session": origin}).Execute()
	require.NoError(t, err)
	answer := a.tool(t, pi, "send", map[string]any{"v7": map[string]any{"session_id": coordinator, "request_id": requestIDTwo, "reply_to": ref, "body": "Checked"}})
	require.Equal(t, "held", answer["delivery"].(map[string]any)["state"], "a closed origin must not wake the owner's elected session")
	require.Empty(t, a.tool(t, pi, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})["items"])
	require.Empty(t, a.tool(t, pi, "read", map[string]any{"session_id": coordinator, "cursor": ""})["items"])
	await, _ := a.v8(t, duet, "await", map[string]any{"ids": []string{id}, "timeout_s": 0})
	require.Empty(t, await["pending"])
	require.Len(t, await["ready"], 1)
	ready := await["ready"].([]any)[0].(map[string]any)
	require.Equal(t, id, ready["id"])
	require.Equal(t, "done", ready["state"])
	require.Equal(t, "Checked", ready["result"])
	inbox := a.tool(t, duet, "read", map[string]any{"session_id": origin, "cursor": ""})
	require.Len(t, inbox["items"], 2)
	items := map[string]map[string]any{}
	for _, raw := range inbox["items"].([]any) {
		item := raw.(map[string]any)
		items[item["kind"].(string)] = item
	}
	require.Equal(t, "Checked", items["message"]["body"])
	require.Equal(t, origin, items["message"]["to"])
	require.Equal(t, "direct", items["message"]["routed"])
	require.Equal(t, answer["message"], items["message"]["message"])
	require.Equal(t, "Checked", items["reply"]["body"])
	require.Equal(t, id, items["reply"]["id"])
	thread := a.tool(t, duet, "read", map[string]any{"v7": map[string]any{"view": "thread", "id": ref}})
	require.Equal(t, []any{answer["message"]}, thread["items"])
}

func TestOmniV7DirectReplyHoldsForClosedOrigin(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	origin, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "direct-target@example.com", "direct-target", "Receiver")
	for _, id := range []string{sessionOne, coreSessionTwin} {
		omniHello(t, a, origin, map[string]any{"session_id": id, "agent_protocol": "v7", "label": "Test session", "inbox_pin": id == coreSessionTwin})
	}
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "agent_protocol": "v7", "label": "Test session"})
	sent := a.tool(t, origin, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Original", "request_id": requestIDOne}})
	batch := a.tool(t, receiver, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	ref := batch["items"].([]any)[0].(map[string]any)["reply_ref"]
	require.Equal(t, sent["message"].(map[string]any)["id"], ref)
	a.tool(t, receiver, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	_, err := a.app.DB().NewQuery(`UPDATE mm_agents SET closed = true WHERE session_id = {:session}`).Bind(map[string]any{"session": sessionOne}).Execute()
	require.NoError(t, err)
	reply := a.tool(t, receiver, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "thread": ref, "body": "Return", "request_id": requestIDTwo}})
	require.Equal(t, map[string]any{"state": "held"}, reply["delivery"])
	require.Empty(t, a.tool(t, origin, "read", map[string]any{"session_id": coreSessionTwin, "cursor": ""})["items"])
	omniHello(t, a, origin, map[string]any{"session_id": sessionOne, "agent_protocol": "v7", "label": "Test session"})
	got := a.tool(t, origin, "read", map[string]any{"session_id": sessionOne, "cursor": ""})
	require.Len(t, got["items"], 1)
	require.Equal(t, "Return", got["items"].([]any)[0].(map[string]any)["body"])

	unthreaded := a.tool(t, receiver, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "to": "@omni-user", "body": "New person item", "request_id": omniUUIDn(905)}})
	require.Equal(t, coreSessionTwin, unthreaded["delivery"].(map[string]any)["session_id"])
}

func TestOmniLegacyRequestReplyWithoutOriginWaitsOnThread(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	origin, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "legacy-target@example.com", "legacy-target", "Receiver")
	omniHello(t, a, origin, map[string]any{"session_id": sessionOne, "agent_protocol": "v7", "label": "Test session", "inbox_pin": true})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "agent_protocol": "v7", "label": "Test session"})
	omniHello(t, a, receiver, map[string]any{"session_id": coreSessionTwin, "label": "Addressee sibling", "agent_protocol": "v7"})
	created := a.tool(t, origin, "request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo, "title": "Check", "body": "Please check", "request_id": requestIDOne})
	id := created["id"].(string)
	// A requester may not address a reply to the request back to its own session.
	require.Equal(t, "invalid_request", a.toolError(t, origin, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "reply_to": "request:" + id, "body": "Self reply", "request_id": omniUUIDn(906)}}))
	_, err := a.app.DB().NewQuery(`UPDATE mm_requests SET from_session = '' WHERE id = {:id}`).Bind(map[string]any{"id": id}).Execute()
	require.NoError(t, err)
	answer := a.tool(t, receiver, "send", map[string]any{"session_id": sessionTwo, "to": "@omni-user", "reply_to": id, "body": "Legacy reply", "request_id": requestIDTwo})
	require.Equal(t, map[string]any{"state": "held"}, answer["delivery"])
	require.Empty(t, answer["woke"])
	await, _ := a.v8(t, origin, "await", map[string]any{"ids": []string{id}, "timeout_s": 0})
	require.Len(t, await["ready"], 1)
	require.Equal(t, "Legacy reply", await["ready"].([]any)[0].(map[string]any)["result"])
	require.Empty(t, a.tool(t, origin, "read", map[string]any{"session_id": sessionOne, "cursor": ""})["items"])
	thread := a.tool(t, origin, "read", map[string]any{"v7": map[string]any{"view": "thread", "id": "request:" + id}})
	require.Len(t, thread["items"], 1)
	require.Equal(t, "direct:"+answer["id"].(string), thread["items"].([]any)[0].(map[string]any)["id"])
}

// Only the addressed session completes a request through a threaded reply;
// another session of the same owner can talk on the thread but sets no result.
func TestOmniV7ReplyFromOtherSessionDoesNotAnswer(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close read speak attach"))
	const origin = "7c1f3a52-9d4e-4b8a-a6f0-2e5d8c91b347"
	const coordinator = "01a2370b-ee3f-7038-86ec-496f8d3c8fa1"
	omniHello(t, a, duet, map[string]any{"session_id": origin, "label": "Claude Duet", "harness": "claude-code"})
	omniHello(t, a, pi, map[string]any{"session_id": coordinator, "label": "Coordinator", "agent_protocol": "v7"})
	omniHello(t, a, pi, map[string]any{"session_id": sessionTwo, "label": "Other session", "agent_protocol": "v7"})
	created := a.tool(t, duet, "request_create", map[string]any{"from_session": origin, "to": coordinator, "title": "Check", "body": "Please check", "request_id": requestIDOne})
	id := created["id"].(string)
	a.tool(t, pi, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "request_id": requestIDTwo, "reply_to": "request:" + id, "body": "Not mine"}})
	r, err := a.app.FindRecordById("mm_requests", id)
	require.NoError(t, err)
	require.NotEqual(t, "done", r.GetString("status"))
	require.Empty(t, r.GetString("result"))
}
