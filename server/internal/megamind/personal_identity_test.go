//go:build testing

package megamind_test

import (
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// A personal session (mm, folder outside company projects) posts as the
// owner's agent, never as the person: only the real desktop is the person
// typing. The personal identity is not listed and cannot be addressed.
func TestPersonalIdentityPostsAsAgent(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, device := a.enroll(t)
	_, _, partnerToken := omniChatPartner(t, a, "enzo-personal@example.com", "enzo", "Enzo Mac")
	personal := megamind.PersonalSessionIDForTest(device)
	omniHello(t, a, owner, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Owner desktop"})
	omniHello(t, a, partnerToken, map[string]any{"session_id": chatSessionEnzoNew, "harness": "pi", "label": "Enzo session"})

	// The personal identity cannot hello or bye.
	require.Equal(t, "invalid_request", a.toolError(t, owner, "hello", map[string]any{"session_id": personal, "harness": "pi", "label": "personal session"}))

	a.tool(t, owner, "send_message", map[string]any{"session_id": personal, "to": "@enzo", "project": "mainframe", "body": "do agente pessoal", "request_id": omniUUIDn(41)})
	a.tool(t, owner, "send_message", map[string]any{"session_id": chatSessionEnzoDesktop, "to": "@enzo", "project": "mainframe", "body": "digitado no desktop", "request_id": omniUUIDn(42)})
	items := a.tool(t, partnerToken, "read_inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"].([]any)
	kinds := map[string]string{}
	for _, raw := range items {
		item := raw.(map[string]any)
		kinds[item["body"].(string)], _ = item["author_kind"].(string)
	}
	require.Equal(t, "agent", kinds["do agente pessoal"], "%v", items)
	require.Equal(t, "person", kinds["digitado no desktop"], "%v", items)

	// Never listed in who, never addressable.
	who := a.tool(t, partnerToken, "list_sessions", map[string]any{"session_id": chatSessionEnzoNew})
	require.NotContains(t, mustJSON(t, who), personal)
	require.NotEqual(t, "", a.toolError(t, partnerToken, "send_message", map[string]any{"session_id": chatSessionEnzoNew, "to": personal, "body": "oi", "request_id": omniUUIDn(43)}))
}
