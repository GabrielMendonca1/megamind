//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

func TestOmniReplyRefusals(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	recipient, _ := a.enrollLabeled(t, "Recipient workstation")
	otherSession, _ := a.enrollLabeled(t, "Another workstation")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, recipient, map[string]any{"session_id": sessionTwo, "label": "Recipient"})
	omniHello(t, a, otherSession, map[string]any{"session_id": coreSessionTwin, "label": "Other session"})

	for i, tc := range []struct {
		name, start, reason, status, message string
		allowed                              []any
	}{
		{"closed after deadline", "done", "closed", "done", "Request is already done.", []any{}},
		{"open after deadline", "accepted", "expired", "expired", "Request expired at 2000-01-01T00:00:00Z.", []any{}},
		{"one call needs the answer", "sent", "transition", "sent", "Add result: answering a request in one call (done) carries the answer.", []any{"accepted", "declined", "in_progress", "done", "failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := a.tool(t, sender, "delegate_task", map[string]any{
				"session_id": sessionOne, "to": sessionTwo, "title": "Review", "body": "Please review", "request_id": omniUUIDn(20 + i),
			})
			id := created["id"].(string)
			args := map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"}
			if tc.start != "sent" {
				a.tool(t, recipient, "reply_request", args)
			}
			args["status"] = "done"
			if tc.start == "done" {
				a.tool(t, recipient, "reply_request", args)
			}
			if tc.start != "sent" {
				r, err := megamind.LegacyRecordForTest(a.app, "mm_requests", id)
				require.NoError(t, err)
				require.NoError(t, megamind.SetLegacyFieldForTest(a.app, r.Id, "expires_at", time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)))
			}
			failure := a.toolFailure(t, recipient, "reply_request", args)
			require.Equal(t, "conflict", failure["code"])
			require.Equal(t, tc.message, failure["message"])
			detail := failure["detail"].(map[string]any)
			require.Equal(t, tc.reason, detail["reason"])
			require.Equal(t, tc.status, detail["status"])
			require.Equal(t, tc.allowed, detail["allowed"])
			if tc.start != "sent" {
				require.Equal(t, sessionTwo, detail["handled_by_session"])
			}
			// The human endpoint sees the same refusal, without exposing a different session's ID.
			human := omniJSON(t, a.request("POST", "/api/omni/me/requests/"+id+"/reply", a.token, map[string]any{"status": "done"}), 409)["error"].(map[string]any)
			humanDetail := human["detail"].(map[string]any)
			require.NotContains(t, humanDetail, "handled_by_session")
			delete(detail, "handled_by_session")
			require.Equal(t, detail, humanDetail)

			forbidden := a.toolFailure(t, otherSession, "reply_request", map[string]any{"session_id": coreSessionTwin, "id": id, "status": "done"})
			require.Equal(t, "forbidden", forbidden["code"])
			require.NotContains(t, forbidden, "detail")
			r, err := megamind.LegacyRecordForTest(a.app, "mm_requests", id)
			require.NoError(t, err)
			require.Equal(t, tc.status, r.GetString("status"))
		})
	}
}
