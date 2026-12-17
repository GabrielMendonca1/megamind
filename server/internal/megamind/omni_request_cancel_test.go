//go:build testing

package megamind_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestOmniRequestSenderCancels: the sender ends its own open request with
// status cancelled; the recipient cannot
// cancel and the sender cannot answer. A refused transition carries the allowed
// statuses in its detail.
func TestOmniRequestSenderCancels(t *testing.T) {
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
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

	cursor := eventFeed(t, a, owner, map[string]any{"after": nil})["cursor"]
	out := a.tool(t, owner, "reply", map[string]any{"session_id": mine, "id": id, "status": "cancelled", "result": "não precisa mais"})
	require.Equal(t, "cancelled", out["status"])
	listed := a.tool(t, owner, "requests_list", map[string]any{"session_id": mine, "box": "outbox", "status": "cancelled"})
	require.Len(t, listed["items"], 1)
	require.Equal(t, "cancelled", listed["items"].([]any)[0].(map[string]any)["status"])
	read := a.tool(t, owner, "read", map[string]any{"session_id": mine, "cursor": ""})
	require.Contains(t, mustJSON(t, read["items"]), `"status":"cancelled"`)
	v7 := a.tool(t, owner, "read", map[string]any{"v7": map[string]any{"session_id": mine, "view": "inbox"}})
	require.Contains(t, mustJSON(t, v7["items"]), `"status":"cancelled"`)
	update := eventFeed(t, a, owner, map[string]any{"after": cursor})
	require.Equal(t, []string{"request.updated"}, eventKinds(update))
	require.Equal(t, "cancelled", update["events"].([]any)[0].(map[string]any)["data"].(map[string]any)["status"])
	wait, _ := a.v8(t, owner, "await", map[string]any{"ids": []string{id}, "timeout_s": 0})
	require.Empty(t, wait["pending"])
	require.Contains(t, mustJSON(t, wait["ready"]), "cancelled")
	require.Equal(t, "Cancelled by the sender. não precisa mais", out["result"])
	f = a.toolFailure(t, owner, "request_update", map[string]any{"session_id": mine, "id": id, "status": "cancelled"})
	require.Equal(t, "conflict", f["code"])

	// The recipient's refused transition lists what is allowed.
	other := create()
	f = a.toolFailure(t, partner, "reply", map[string]any{"session_id": theirs, "id": other, "status": "done"})
	require.Equal(t, "conflict", f["code"])
	require.Equal(t, []any{"accepted", "declined"}, f["detail"].(map[string]any)["allowed"])
}
