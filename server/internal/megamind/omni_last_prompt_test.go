//go:build testing

package megamind_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// omniSessionOf finds the session of a person in a chat_members payload.
func omniMemberSession(t *testing.T, payload map[string]any, handle, sessionID string) map[string]any {
	t.Helper()
	for _, raw := range payload["items"].([]any) {
		member := raw.(map[string]any)
		if member["handle"] != handle {
			continue
		}
		for _, rawSession := range member["sessions"].([]any) {
			session := rawSession.(map[string]any)
			if session["session_id"] == sessionID {
				return session
			}
		}
	}
	require.FailNowf(t, "session not listed", "handle %q session %q in %v", handle, sessionID, payload)
	return nil
}

// TestOmniAgentLastPrompt covers the prompt preview: server-side truncation to
// 140 runes, keep-on-missing, clear-on-empty and the projection into
// list_agents and chat_members.
func TestOmniAgentLastPrompt(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	register := func(args map[string]any) map[string]any {
		full := map[string]any{"session_id": sessionOne, "project_id": "mainframe",
			"harness": "pi", "label": "Gateway rewrite work", "branch": "feat/anexos"}
		for k, v := range args {
			full[k] = v
		}
		return a.tool(t, credential, "register_agent", full)
	}

	// A session that never sent a prompt reads empty, with no instant.
	item := register(nil)
	require.Equal(t, "", item["last_prompt"])
	require.Nil(t, item["last_prompt_at"])

	// 200 multi-byte runes arrive truncated to 140 runes (not 140 bytes).
	long := strings.Repeat("ç", 200)
	item = register(map[string]any{"last_prompt": long})
	stored := item["last_prompt"].(string)
	require.Equal(t, 140, utf8.RuneCountInString(stored))
	require.Equal(t, strings.Repeat("ç", 140), stored)
	require.NotEmpty(t, item["last_prompt_at"])
	at := item["last_prompt_at"]

	// A heartbeat that does not mention the prompt keeps it (and its instant).
	item = register(nil)
	require.Equal(t, stored, item["last_prompt"])
	require.Equal(t, at, item["last_prompt_at"])

	// list_agents and chat_members project the preview, the instant and the branch.
	agents := a.tool(t, credential, "list_agents", map[string]any{"project_id": "mainframe"})
	listed := agents["items"].([]any)[0].(map[string]any)
	require.Equal(t, stored, listed["last_prompt"])
	require.Equal(t, at, listed["last_prompt_at"])

	members := a.tool(t, credential, "chat_members", map[string]any{})
	session := omniMemberSession(t, members, "omni-user", sessionOne)
	require.Equal(t, stored, session["last_prompt"])
	require.Equal(t, at, session["last_prompt_at"])
	require.Equal(t, "feat/anexos", session["branch"])

	// An explicit empty string clears the preview and its instant.
	item = register(map[string]any{"last_prompt": ""})
	require.Equal(t, "", item["last_prompt"])
	require.Nil(t, item["last_prompt_at"])
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
	require.NoError(t, err)
	require.Equal(t, "", agent.GetString("last_prompt"))
	require.True(t, agent.GetDateTime("last_prompt_at").IsZero())

	// A blank-only preview is the same as clearing it.
	require.Equal(t, "", register(map[string]any{"last_prompt": "   "})["last_prompt"])

	// Control characters are not a prompt preview.
	require.Equal(t, "invalid_request", a.toolError(t, credential, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
		"label": "Gateway rewrite work", "last_prompt": "linha\numa"}))

	// hello takes the same optional field.
	hello := a.tool(t, credential, "hello", map[string]any{"session_id": sessionOne, "project_id": "mainframe",
		"harness": "pi", "label": "Gateway rewrite work", "last_prompt": "arruma o deploy do mainframe"})
	require.Equal(t, "arruma o deploy do mainframe", hello["session"].(map[string]any)["last_prompt"])
}
