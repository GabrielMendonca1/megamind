//go:build testing

package megamind_test

import (
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// A personal session reaches every hub tool with the device's personal
// identity, v8 tools included (status, task, send): the hub prepares the
// identity before any tool resolves its caller.
func TestPersonalIdentityV8Tools(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, device := a.enroll(t)
	_, _, partner := omniChatPartner(t, a, "enzo-v8@example.com", "enzo", "Enzo Mac")
	omniHello(t, a, partner, map[string]any{"session_id": chatSessionEnzoNew, "harness": "pi", "label": "Enzo session"})
	personal := megamind.PersonalSessionIDForTest(device)

	// First call of all: status, with no row for the identity yet.
	require.NotNil(t, a.tool(t, owner, "get_status", map[string]any{"session_id": personal}))
	require.NotNil(t, a.tool(t, owner, "get_status", map[string]any{"session_id": personal, "scope": "project", "project": "mainframe"}))
	a.tool(t, owner, "task", map[string]any{"session_id": personal, "op": "board", "project_id": "mainframe"})
	claimed := a.tool(t, owner, "task", map[string]any{"session_id": personal, "op": "claim", "project_id": "mainframe", "task": "deploy-producao", "areas": []any{"deploy-producao"}})
	require.NotEmpty(t, claimed)
	a.tool(t, owner, "task", map[string]any{"session_id": personal, "op": "release", "project_id": "mainframe", "task": "deploy-producao"})
	sent := a.tool(t, owner, "send_message", map[string]any{"session_id": personal, "to": "@enzo", "body": "da sessão pessoal", "request_id": omniUUIDn(51)})
	require.NotEmpty(t, sent)

	// Still no presence: hello and handoff are refused, who does not list it.
	require.Equal(t, "invalid_request", a.toolError(t, owner, "hello", map[string]any{"session_id": personal, "harness": "pi", "label": "personal session"}))
	require.NotContains(t, mustJSON(t, a.tool(t, partner, "list_sessions", map[string]any{"session_id": chatSessionEnzoNew})), personal)
}
