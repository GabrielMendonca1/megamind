//go:build testing

package megamind_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOmniDesignatedApprover(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	enzo, enzoToken, enzoCredential := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	adminToken := omniAdminToken(t, a)
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "label": "Addressee session"})
	a.tool(t, token, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester"})

	sent := a.tool(t, token, "send", map[string]any{
		"session_id": sessionOne, "to": "@enzo", "body": "Review", "request_id": omniUUIDn(5000),
		"ask": map[string]any{"title": "Push"}})
	id := sent["id"].(string)
	require.Equal(t, "self", sent["authority"])
	require.Empty(t, sent["approvers"])
	require.Equal(t, "approvals disabled", sent["notice"])
	approval, err := a.app.FindRecordById("mm_approvals", id)
	require.NoError(t, err)
	require.Equal(t, enzo.Id, approval.GetString("approver"), "keep the legacy addressee")
	require.Equal(t, "approved", approval.GetString("status"))
	require.Equal(t, "self", approval.GetString("decision_kind"))
	require.Equal(t, "megamind", approval.GetString("decided_by_name"))
	require.Empty(t, approval.GetString("decided_by"))
	for _, auth := range []string{a.token, enzoToken, adminToken} {
		for _, decision := range []string{"approved", "denied"} {
			omniJSON(t, a.request("POST", "/api/omni/approvals/"+id+"/decide", auth,
				map[string]any{"decision": decision, "confirm": true}), 409)
		}
	}
	// The addressee never receives the compatibility decision; the requester does.
	require.Empty(t, a.tool(t, enzoCredential, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"])
	require.Len(t, a.tool(t, token, "inbox", map[string]any{"session_id": sessionOne})["items"], 1)
}
