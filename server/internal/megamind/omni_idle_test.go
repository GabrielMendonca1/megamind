//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// omniAgentBySession finds one session in a list_agents/chat_members payload.
func omniFindAgent(t *testing.T, items any, sessionID string) map[string]any {
	t.Helper()
	for _, raw := range items.([]any) {
		item := raw.(map[string]any)
		if item["session_id"] == sessionID {
			return item
		}
	}
	require.Failf(t, "session missing", "session %s not in %v", sessionID, items)
	return nil
}

// TestOmniIdleSessionStatus covers the idle presence: an idle session is never
// "active", stays visible for ten minutes as "idle", and falls back to the
// usual one-hour "recent" window after that.
func TestOmniIdleSessionStatus(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)

	registered := a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
		"label": "Waiting at the prompt", "idle": true})
	require.Equal(t, "idle", registered["status"])
	require.Equal(t, true, registered["idle"])

	// Still idle well past the 120 s active window.
	omniChatAge(t, a, sessionOne, 5*time.Minute)
	listed := omniFindAgent(t, a.tool(t, token, "list_agents", map[string]any{})["items"], sessionOne)
	require.Equal(t, "idle", listed["status"])

	// Past ten minutes it is only "recent", like any other stale session.
	omniChatAge(t, a, sessionOne, 30*time.Minute)
	listed = omniFindAgent(t, a.tool(t, token, "list_agents", map[string]any{})["items"], sessionOne)
	require.Equal(t, "recent", listed["status"])

	// Past an hour it disappears, exactly as before.
	omniChatAge(t, a, sessionOne, 2*time.Hour)
	require.Empty(t, a.tool(t, token, "list_agents", map[string]any{})["items"])

	require.Equal(t, "invalid_request", a.toolError(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
		"label": "Waiting at the prompt", "idle": "yes"}))
}

// TestOmniIdleOmittedPreserves covers the upsert rule: omitting idle keeps the
// stored value, and sending false clears it.
func TestOmniIdleOmittedPreserves(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	register := func(args map[string]any) map[string]any {
		full := map[string]any{"session_id": sessionOne, "project_id": "mainframe",
			"harness": "pi", "label": "Waiting at the prompt"}
		for k, v := range args {
			full[k] = v
		}
		return a.tool(t, token, "register_agent", full)
	}

	require.Equal(t, "active", register(nil)["status"]) // a session starts working
	require.Equal(t, "idle", register(map[string]any{"idle": true})["status"])
	// A refresh that says nothing about idle keeps the session idle.
	kept := register(map[string]any{"note": "waiting on review"})
	require.Equal(t, "idle", kept["status"])
	require.Equal(t, true, kept["idle"])
	// Explicit false puts it back to work.
	back := register(map[string]any{"idle": false})
	require.Equal(t, "active", back["status"])
	require.Equal(t, false, back["idle"])
}

// TestOmniIdleOutOfOverlaps covers the overlap rule: only a working session
// competes for the same files.
func TestOmniIdleOutOfOverlaps(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	peer := map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex",
		"label": "Documentation pass", "paths": []any{"docs/README.md"}}
	mine := map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
		"label": "Gateway rewrite work", "paths": []any{"docs/README.md"}}

	a.tool(t, tokenTwo, "register_agent", peer)
	require.Len(t, a.tool(t, tokenOne, "register_agent", mine)["overlaps"], 1)

	// The peer steps away from the keyboard: same paths, no overlap warning.
	a.tool(t, tokenTwo, "register_agent", map[string]any{"idle": true,
		"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex",
		"label": "Documentation pass", "paths": []any{"docs/README.md"}})
	require.Empty(t, a.tool(t, tokenOne, "register_agent", mine)["overlaps"])

	// Back to work: the warning returns.
	a.tool(t, tokenTwo, "register_agent", map[string]any{"idle": false,
		"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex",
		"label": "Documentation pass", "paths": []any{"docs/README.md"}})
	require.Len(t, a.tool(t, tokenOne, "register_agent", mine)["overlaps"], 1)
}

// TestOmniIdleCountsAsOnline covers chat_members and the wake: an idle agent
// session is still someone the chat can reach.
func TestOmniIdleCountsAsOnline(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	a.tool(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi",
		"label": "Newer Enzo session", "idle": true, "last_input_at": "2025-01-01T00:00:00Z"})
	omniChatAge(t, a, chatSessionEnzoNew, 5*time.Minute)

	members := a.tool(t, tokenOne, "chat_members", map[string]any{})["items"].([]any)
	var enzoMember map[string]any
	for _, raw := range members {
		if raw.(map[string]any)["handle"] == "enzo" {
			enzoMember = raw.(map[string]any)
		}
	}
	require.NotNil(t, enzoMember)
	require.Equal(t, true, enzoMember["online"], "an idle Pi can still be woken")
	require.Equal(t, false, enzoMember["app_online"])
	session := omniFindAgent(t, enzoMember["sessions"], chatSessionEnzoNew)
	require.Equal(t, "idle", session["status"])
	require.Equal(t, true, session["idle"])

	// And a DM really does wake it, so "online" is not a promise the chat breaks.
	dm := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "acorda pro review", "request_id": requestIDOne})
	woken := dm["woken"].([]any)
	require.Len(t, woken, 1)
	require.Equal(t, chatSessionEnzoNew, woken[0].(map[string]any)["session_id"])

	// More recent input wins, even when the older session is still idle.
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoOld, "project_id": "mainframe", "harness": "codex", "label": "Older Enzo session", "last_input_at": "2025-01-02T00:00:00Z"})
	omniChatAge(t, a, chatSessionEnzoOld, 60*time.Second)
	dm = a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "outra pergunta", "request_id": requestIDTwo})
	require.Equal(t, chatSessionEnzoOld, dm["woken"].([]any)[0].(map[string]any)["session_id"])
}

// TestOmniIdleOldClientUnchanged covers the compatibility floor: a client that
// never sends idle sees the behaviour it always saw.
func TestOmniIdleOldClientUnchanged(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	a.tool(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
		"label": "Gateway rewrite work", "paths": []any{"docs/README.md"}})
	registered := a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi",
		"label": "Newer Enzo session", "paths": []any{"docs/README.md"}})
	require.Equal(t, "active", registered["status"])
	require.Len(t, registered["overlaps"], 1)

	members := a.tool(t, tokenOne, "chat_members", map[string]any{})["items"].([]any)
	for _, raw := range members {
		member := raw.(map[string]any)
		if member["handle"] == "enzo" {
			require.Equal(t, true, member["online"])
			require.Equal(t, "active", omniFindAgent(t, member["sessions"], chatSessionEnzoNew)["status"])
		}
	}

	// Past the active window it is "recent" and wakes nobody, as before.
	omniChatAge(t, a, chatSessionEnzoNew, 5*time.Minute)
	require.Equal(t, "recent", omniFindAgent(t, a.tool(t, tokenOne, "list_agents", map[string]any{})["items"], chatSessionEnzoNew)["status"])
	dm := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "tem alguem ai", "request_id": requestIDOne})
	require.Empty(t, dm["woken"])
}
