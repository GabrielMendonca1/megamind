//go:build testing

package megamind_test

import (
	"testing"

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
		return a.register(t, token, full)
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

	a.tool(t, tokenTwo, "hello", peer)
	require.Len(t, a.register(t, tokenOne, mine)["overlaps"], 1)

	// The peer steps away from the keyboard: same paths, no overlap warning.
	a.tool(t, tokenTwo, "hello", map[string]any{"idle": true,
		"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex",
		"label": "Documentation pass", "paths": []any{"docs/README.md"}})
	require.Empty(t, a.register(t, tokenOne, mine)["overlaps"])

	// Back to work: the warning returns.
	a.tool(t, tokenTwo, "hello", map[string]any{"idle": false,
		"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex",
		"label": "Documentation pass", "paths": []any{"docs/README.md"}})
	require.Len(t, a.register(t, tokenOne, mine)["overlaps"], 1)
}
