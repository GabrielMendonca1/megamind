//go:build testing

package megamind_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const personalA = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
const personalB = "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"

// personalTool calls a tool as a personal session identity (mm 0.4.3+).
func personalTool(t *testing.T, a *omniTestAPI, token, folder, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	w := a.request(http.MethodPost, "/api/omni/mcp", token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args, "_meta": map[string]any{"megamind/personal": map[string]any{"folder": folder}}}})
	require.Equal(t, 200, w.Code, w.Body.String())
	body := w.Body.String()
	if strings.Contains(body, `"isError":true`) {
		return nil, body
	}
	return omniToolPayload(t, omniJSON(t, w, 200)), ""
}

// Each personal session has its own identity: replies (from a partner, or
// from the owner's other session) return to the session that asked; the
// folder is the owner's to see; partners never list or address it.
func TestPersonalSessionIdentityReplies(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, partner := omniChatPartner(t, a, "enzo-ps@example.com", "enzo", "Enzo Mac")
	omniHello(t, a, partner, map[string]any{"session_id": chatSessionEnzoNew, "harness": "pi", "label": "Enzo session"})
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "harness": "pi", "label": "Owner company session"})

	askA, failure := personalTool(t, a, owner, "megamind", "send", map[string]any{"session_id": personalA, "to": "@enzo", "body": "pergunta de A", "request_id": omniUUIDn(61)})
	require.Empty(t, failure)
	askB, failure := personalTool(t, a, owner, "agent", "send", map[string]any{"session_id": personalB, "to": "@enzo", "body": "pergunta de B", "request_id": omniUUIDn(62)})
	require.Empty(t, failure)

	// The partner sees "Personal agent", never the folder.
	inbox := mustJSON(t, a.tool(t, partner, "read", map[string]any{"session_id": chatSessionEnzoNew, "cursor": ""}))
	require.Contains(t, inbox, "Personal agent")
	require.NotContains(t, inbox, "megamind")
	require.NotContains(t, inbox, "· agent")

	// The partner answers each thread; the owner's company session answers A's too.
	a.tool(t, partner, "send", map[string]any{"session_id": chatSessionEnzoNew, "to": "@omni-user", "reply_to": askA["id"], "body": "resposta para A", "request_id": omniUUIDn(63)})
	a.tool(t, partner, "send", map[string]any{"session_id": chatSessionEnzoNew, "to": "@omni-user", "reply_to": askB["id"], "body": "resposta para B", "request_id": omniUUIDn(64)})
	a.tool(t, owner, "send", map[string]any{"session_id": sessionOne, "to": "@enzo", "reply_to": askA["id"], "body": "nota do dono para A", "request_id": omniUUIDn(65)})

	readA, failure := personalTool(t, a, owner, "megamind", "read", map[string]any{"session_id": personalA, "cursor": ""})
	require.Empty(t, failure)
	readB, failure := personalTool(t, a, owner, "agent", "read", map[string]any{"session_id": personalB, "cursor": ""})
	require.Empty(t, failure)
	textA, textB := mustJSON(t, readA), mustJSON(t, readB)
	require.Contains(t, textA, "resposta para A")
	require.Contains(t, textA, "nota do dono para A")
	require.NotContains(t, textA, "resposta para B")
	require.Contains(t, textB, "resposta para B")
	require.NotContains(t, textB, "resposta para A")

	// Board: the owner sees the folder of the claim, the partner does not.
	_, failure = personalTool(t, a, owner, "megamind", "task", map[string]any{"session_id": personalA, "op": "claim", "project_id": "mainframe", "task": "t", "areas": []any{"deploy"}})
	require.Empty(t, failure)
	require.Contains(t, mustJSON(t, a.tool(t, owner, "task", map[string]any{"session_id": sessionOne, "op": "board", "project_id": "mainframe"})), "Personal agent · megamind")
	partnerBoard := mustJSON(t, a.tool(t, partner, "task", map[string]any{"session_id": chatSessionEnzoNew, "op": "board", "project_id": "mainframe"}))
	require.Contains(t, partnerBoard, "Personal agent")
	require.NotContains(t, partnerBoard, "megamind")

	// Not listed, not addressable by the partner, no presence.
	require.NotContains(t, mustJSON(t, a.tool(t, partner, "who", map[string]any{"session_id": chatSessionEnzoNew})), personalA)
	require.NotEqual(t, "", a.toolError(t, partner, "send", map[string]any{"session_id": chatSessionEnzoNew, "to": "session:" + personalA, "body": "oi", "request_id": omniUUIDn(66)}))
	_, failure = personalTool(t, a, owner, "megamind", "hello", map[string]any{"session_id": personalA, "harness": "pi", "label": "personal session"})
	require.NotEmpty(t, failure)
	// Another device cannot take over a personal identity.
	_, _, other := omniChatPartner(t, a, "other-ps@example.com", "other", "Other Mac")
	_, failure = personalTool(t, a, other, "x", "status", map[string]any{"session_id": personalA})
	require.NotEmpty(t, failure)
	// bye closes it.
	_, failure = personalTool(t, a, owner, "megamind", "bye", map[string]any{"session_id": personalA, "summary": "fim"})
	require.Empty(t, failure)
}
