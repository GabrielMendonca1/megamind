//go:build testing

package megamind_test

import (
	"net/url"
	"strings"

	"testing"
	"time"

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
		{"bad jump", "sent", "transition", "sent", "Cannot change request status from sent to done.", []any{"accepted", "declined"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := a.tool(t, sender, "request_create", map[string]any{
				"from_session": sessionOne, "to": sessionTwo, "title": "Review", "body": "Please review", "request_id": omniUUIDn(20 + i),
			})
			id := created["id"].(string)
			args := map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"}
			if tc.start != "sent" {
				a.tool(t, recipient, "reply", args)
			}
			args["status"] = "done"
			if tc.start == "done" {
				a.tool(t, recipient, "reply", args)
			}
			if tc.start != "sent" {
				r, err := a.app.FindRecordById("mm_requests", id)
				require.NoError(t, err)
				r.Set("expires_at", time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
				require.NoError(t, a.app.Save(r))
			}
			failure := a.toolFailure(t, recipient, "reply", args)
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

			forbidden := a.toolFailure(t, otherSession, "reply", map[string]any{"session_id": coreSessionTwin, "id": id, "status": "done"})
			require.Equal(t, "forbidden", forbidden["code"])
			require.NotContains(t, forbidden, "detail")
			r, err := a.app.FindRecordById("mm_requests", id)
			require.NoError(t, err)
			require.Equal(t, tc.status, r.GetString("status"))
		})
	}
}

func TestOmniLookupMisses(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, revokedID := a.enrollLabeled(t, "Revoked workstation")
	revoked, err := a.app.FindRecordById("mm_devices", revokedID)
	require.NoError(t, err)
	revoked.Set("revoked_at", time.Now())
	require.NoError(t, a.app.Save(revoked))
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Sender session"})

	hidden := omniChatUser(t, a, "hidden@example.com", "hidden")
	hidden.Set("role", "")
	require.NoError(t, a.app.SaveNoValidate(hidden))

	check := func(t *testing.T, failure map[string]any, lookup, tenant, value string) {
		t.Helper()
		require.Equal(t, "not_found", failure["code"])
		require.NotContains(t, failure["message"], value)
		require.Equal(t, map[string]any{"lookup": lookup, "tenant": tenant, "value": value}, failure["detail"])
	}
	for i, tc := range []struct{ name, input, lookup, value string }{
		{"group", "#Elsewhere", "group", "#Elsewhere"},
		{"missing actor", "actor:pb:abcdefghijklmno", "actor", "actor:pb:abcdefghijklmno"},
		{"unavailable actor", "actor:pb:" + hidden.Id, "actor", "actor:pb:" + hidden.Id},
		{"missing device", "device:abcdefghijklmno", "device", "device:abcdefghijklmno"},
		{"revoked device", "device:" + revokedID, "device", "device:" + revokedID},
		{"session ID", omniUUIDn(45), "session", omniUUIDn(45)},
		{"session prefix", "  FFFFFF  ", "session", "FFFFFF"},
		{"session label", "  Unknown label  ", "session", "Unknown label"},
		{"reserved handle", "@Omni", "handle", "@Omni"},
		{"unavailable handle", "@HiDden", "handle", "@HiDden"},
		{"missing handle", "  @Nobody  ", "handle", "@Nobody"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := a.toolFailure(t, token, "send", map[string]any{
				"session_id": sessionOne, "to": tc.input, "body": "Hi", "request_id": omniUUIDn(60 + i),
			})
			check(t, failure, tc.lookup, "omni", tc.value)
		})
	}

	for _, tool := range []string{"request_create", "send_message"} {
		for _, tc := range []struct{ lookup, value string }{
			{"session", omniUUIDn(45)},
			{"device", "device:abcdefghijklmno"},
			{"device", "device:" + revokedID},
			{"actor", "actor:pb:abcdefghijklmno"},
			{"actor", "actor:pb:" + hidden.Id},
		} {
			t.Run(tool+"/"+tc.value, func(t *testing.T) {
				args := map[string]any{"from_session": sessionOne, "to": tc.value, "body": "Hi", "request_id": omniUUIDn(80)}
				if tool == "request_create" {
					args["title"] = "New request"
				}
				check(t, a.toolFailure(t, token, tool, args), tc.lookup, "omni", tc.value)
			})
		}
	}

	chatArgs := map[string]any{"session_id": sessionOne, "body": "Hi", "request_id": omniUUIDn(81), "to_session": omniUUIDn(45)}
	for _, to := range []string{"actor:pb:abcdefghijklmno", "actor:pb:" + hidden.Id} {
		chatArgs["to"] = to
		check(t, a.toolFailure(t, token, "chat_post", chatArgs), "actor", "omni", to)
	}
	partner, _, _ := omniChatPartner(t, a, "partner@example.com", "partner", "Partner workstation")
	chatArgs["to"] = "actor:pb:" + partner.Id
	check(t, a.toolFailure(t, token, "chat_post", chatArgs), "session", "omni", omniUUIDn(45))
	chatArgs["to"] = "@partner"
	check(t, a.toolFailure(t, token, "send", chatArgs), "session", "omni", omniUUIDn(45))
	chatArgs["to_session"] = sessionOne
	failure := a.toolFailure(t, token, "send", chatArgs)
	require.Equal(t, "forbidden", failure["code"])
	require.NotContains(t, failure, "detail")

	missingSession := omniUUIDn(46)
	check(t, a.toolFailure(t, token, "read", map[string]any{"session_id": missingSession}), "caller_session", "omni", missingSession)
	missingRequest := "abcdefghijklmno"
	check(t, a.toolFailure(t, token, "reply", map[string]any{
		"session_id": sessionOne, "id": missingRequest, "status": "accepted",
	}), "request", "omni", missingRequest)

	// HTTP path parameters can exceed the tool argument length limit.
	t.Setenv("MEGAMIND_TENANT", "arca")
	arca := newOmniTestAPI(t)
	prefix := strings.Repeat("é", 120)
	// Sanitize before trimming and truncating, with no echo in the message.
	input := url.PathEscape("\u200b  \x1b\n\u202e\u2066\u200d\ufe0f" + prefix + "extra  \u2069")
	failure = omniJSON(t, arca.request("POST", "/api/arca/me/requests/"+input+"/reply", arca.token, map[string]any{"status": "done"}), 404)["error"].(map[string]any)
	check(t, failure, "request", "arca", prefix)
	require.Equal(t, "No request with this id in this Mainframe.", failure["message"])
}
