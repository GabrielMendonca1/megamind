//go:build testing

package megamind_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestOmniRequestSenderCancels: the sender ends its own open request with
// status cancelled (stored as failed, with the reason); the recipient cannot
// cancel and the sender cannot answer. A refused transition carries the allowed
// statuses in its detail.
func TestOmniRequestSenderCancels(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, partner := omniChatPartner(t, a, "cancel-partner@example.com", "partner", "Partner laptop")
	mine, theirs := uuid.NewString(), uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": mine, "label": "Owner main", "project_id": "mainframe"})
	omniHello(t, a, partner, map[string]any{"session_id": theirs, "label": "Partner worker", "project_id": "mainframe"})
	create := func() string {
		out := a.tool(t, owner, "request_create", map[string]any{"from_session": mine, "to": theirs, "title": "Fix",
			"body": "Please fix", "request_id": uuid.NewString()})
		return out["id"].(string)
	}

	id := create()
	// The recipient cannot cancel; the sender cannot answer.
	f := a.toolFailure(t, partner, "reply", map[string]any{"session_id": theirs, "id": id, "status": "cancelled"})
	require.Equal(t, "forbidden", f["code"])
	f = a.toolFailure(t, owner, "reply", map[string]any{"session_id": mine, "id": id, "status": "done"})
	require.Equal(t, "forbidden", f["code"])
	require.Contains(t, f["message"], "cancelled")

	out := a.tool(t, owner, "reply", map[string]any{"session_id": mine, "id": id, "status": "cancelled", "result": "não precisa mais"})
	require.Equal(t, "failed", out["status"])
	require.Equal(t, "Cancelled by the sender. não precisa mais", out["result"])
	f = a.toolFailure(t, owner, "request_update", map[string]any{"session_id": mine, "id": id, "status": "cancelled"})
	require.Equal(t, "conflict", f["code"])

	// The recipient's refused transition lists what is allowed.
	other := create()
	f = a.toolFailure(t, partner, "reply", map[string]any{"session_id": theirs, "id": other, "status": "done"})
	require.Equal(t, "conflict", f["code"])
	require.Equal(t, []any{"accepted", "declined"}, f["detail"].(map[string]any)["allowed"])
}
