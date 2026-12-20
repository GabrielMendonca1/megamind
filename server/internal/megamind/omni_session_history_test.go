//go:build testing

package megamind_test

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOmniSessionHistoryChatPrivacyAndAuth(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	partner, partnerPB, partnerDevice := omniChatPartner(t, a, "history-partner@example.com", "history-partner", "Partner workstation")
	_, thirdPB, _ := omniChatPartner(t, a, "history-third@example.com", "history-third", "Third workstation")
	a.tool(t, partnerDevice, "hello", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Partner history session"})
	a.tool(t, partnerDevice, "send_message", map[string]any{
		"session_id": sessionOne, "to": "#omni", "body": "Public body", "request_id": requestIDOne})
	a.tool(t, partnerDevice, "send_message", map[string]any{
		"session_id": sessionOne, "to": "@history-third", "body": "Private DM body", "request_id": requestIDTwo})
	path := "/api/omni/sessions/" + sessionOne + "/history"
	for _, auth := range []string{a.token, token} {
		result := omniJSON(t, a.request("GET", path, auth, nil), 200)
		require.Equal(t, partner.Id, result["session"].(map[string]any)["owner_id"])
		require.Len(t, result["items"], 2) // registered + group only
		require.NotContains(t, a.request("GET", path, auth, nil).Body.String(), "Private DM body")
	}
	for _, auth := range []string{partnerPB, partnerDevice, thirdPB} {
		result := omniJSON(t, a.request("GET", path, auth, nil), 200)
		require.Len(t, result["items"], 3)
	}
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	omniJSON(t, a.request("GET", path, token, nil), 200)
	omniJSON(t, a.request("GET", path, a.token, nil), 200)
	for _, auth := range []string{"", "invalid-credential"} {
		omniJSON(t, a.request("GET", path, auth, nil), 401)
	}
	for _, suffix := range []string{"?limit=0", "?limit=201", "?limit=abc", "?limit=", "?before=not-a-date", "?before=", "?cursor=", "?cursor=invalid", "?cursor=" + url.QueryEscape("MjAyNi0wMS0wMVQwMDowMDowMFp8YmFkfGFiY2RlZmdoaWprbG1ubw")} {
		omniJSON(t, a.request("GET", path+suffix, a.token, nil), 400)
	}
	omniJSON(t, a.request("GET", "/api/omni/sessions/not-a-uuid/history", a.token, nil), 400)
	for _, limit := range []string{"1", "200"} {
		omniJSON(t, a.request("GET", path+"?limit="+limit, a.token, nil), 200)
	}
	empty := omniJSON(t, a.request("GET", "/api/omni/sessions/"+sessionTwo+"/history", token, nil), 200)
	require.Nil(t, empty["session"])
	require.Empty(t, empty["items"])
	require.Nil(t, empty["next_before"])
	omniJSON(t, a.request("POST", "/api/omni/devices/"+deviceID+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("GET", path, token, nil), 401)
}

func TestMegamindSessionHistoryTenant(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "arca")
	a := newOmniTestAPI(t)
	path := "/api/arca/sessions/" + sessionOne + "/history"
	result := omniJSON(t, a.request("GET", path, a.token, nil), 200)
	require.Empty(t, result["items"])
	// The other tenant prefix does not serve the history API (it can serve SPA).
	response := a.request("GET", "/api/omni/sessions/"+sessionOne+"/history", a.token, nil)
	require.NotContains(t, response.Body.String(), `"next_before"`)
}

func TestOmniSessionHistoryAttributesRetainedResultToItsAuthor(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	const otherHandler = "a3333333-3333-4333-8333-333333333333"
	for session, label := range map[string]string{sessionOne: "Asking pane", sessionTwo: "Result author", otherHandler: "Status updater"} {
		omniHello(t, a, token, map[string]any{"session_id": session, "label": label, "agent_protocol": "v7"})
	}
	ask := omniUserRequestCreate(t, a, token, sessionOne, "@omni-user", 153)["id"].(string)
	a.tool(t, token, "reply_request", map[string]any{"session_id": sessionTwo, "id": ask, "status": "accepted", "result": "Initial assessment"})
	a.tool(t, token, "reply_request", map[string]any{"session_id": otherHandler, "id": ask, "status": "in_progress"})

	reply := func() map[string]any {
		t.Helper()
		history, _ := a.v8(t, token, "read_session", map[string]any{"session": otherHandler, "view": "history"})
		return omniHistoryTestFind(t, history, ask, "reply")
	}
	retained := reply()
	require.Equal(t, "in_progress", retained["status"])
	require.Equal(t, "Initial assessment", retained["body"])
	require.Equal(t, map[string]any{"kind": "agent", "handle": "omni-user", "session_id": sessionTwo, "label": "Result author"}, retained["from"])

	a.tool(t, token, "reply_request", map[string]any{"session_id": otherHandler, "id": ask, "status": "done", "result": "Final assessment"})
	replaced := reply()
	require.Equal(t, "Final assessment", replaced["body"])
	require.Equal(t, map[string]any{"kind": "agent", "handle": "omni-user", "session_id": otherHandler, "label": "Status updater"}, replaced["from"])
}

// An explicit resubmission of identical text is a new authorship (review
// 2026-12-06); only a status-only update keeps the earlier author.
func TestOmniSessionHistoryResubmittedResultCreditsSubmitter(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	const otherHandler = "a3333333-3333-4333-8333-333333333333"
	for session, label := range map[string]string{sessionOne: "Asking pane", sessionTwo: "First author", otherHandler: "Second author"} {
		omniHello(t, a, token, map[string]any{"session_id": session, "label": label, "agent_protocol": "v7"})
	}
	ask := omniUserRequestCreate(t, a, token, sessionOne, "@omni-user", 154)["id"].(string)
	a.tool(t, token, "reply_request", map[string]any{"session_id": sessionTwo, "id": ask, "status": "accepted", "result": "Same text"})
	a.tool(t, token, "reply_request", map[string]any{"session_id": otherHandler, "id": ask, "status": "in_progress", "result": "Same text"})
	history, _ := a.v8(t, token, "read_session", map[string]any{"session": otherHandler, "view": "history"})
	require.Equal(t, map[string]any{"kind": "agent", "handle": "omni-user", "session_id": otherHandler, "label": "Second author"}, omniHistoryTestFind(t, history, ask, "reply")["from"])
}
