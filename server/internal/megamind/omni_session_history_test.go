//go:build testing

package megamind_test

import (
	"net/url"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

func TestOmniSessionHistoryUnionAndPagination(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	otherDevice, _ := a.enrollLabeled(t, "Other history workstation")
	for i, session := range []string{sessionOne, sessionTwo} {
		credential := token
		if i == 1 {
			credential = otherDevice
		}
		a.tool(t, credential, "register_agent", map[string]any{
			"session_id": session, "project_id": "mainframe", "harness": "pi", "label": "History test session"})
	}
	outgoing := a.tool(t, token, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "Outgoing ask", "body": "Outgoing body", "request_id": requestIDOne})
	incoming := a.tool(t, otherDevice, "request_create", map[string]any{
		"from_session": sessionTwo, "to": sessionOne, "title": "Incoming ask", "body": "Incoming body", "request_id": requestIDOne})
	a.tool(t, token, "request_update", map[string]any{
		"session_id": sessionOne, "id": incoming["id"], "status": "accepted", "result": "Latest reply"})
	chat := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "Group history chat", "request_id": requestIDTwo})
	a.tool(t, token, "send_message", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "body": "PRIVATE NEVER EXPOSE", "request_id": requestIDOne})
	handoff := a.tool(t, token, "bye", map[string]any{"session_id": sessionOne, "summary": "History handoff"})

	// Give each source a distinct instant, including millisecond precision.
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	stamp := func(n int) string {
		return base.Add(time.Duration(n)*time.Second + 123*time.Millisecond).Format("2006-01-02 15:04:05.000Z")
	}
	_, err := a.app.DB().NewQuery("UPDATE mm_agents SET registered_at={:at}, updated={:closed} WHERE session_id={:s}").
		Bind(dbx.Params{"at": stamp(0), "closed": stamp(6), "s": sessionOne}).Execute()
	require.NoError(t, err)
	for _, change := range []struct {
		table, field string
		id           any
		at           int
	}{
		{"mm_requests", "created", outgoing["id"], 1},
		{"mm_requests", "created", incoming["id"], 2},
		{"mm_requests", "updated_at", incoming["id"], 3},
		{"mm_chat_messages", "created", chat["message_id"], 4},
		{"mm_handoffs", "created_at", handoff["id"], 5},
	} {
		_, err := a.app.DB().NewQuery("UPDATE " + change.table + " SET " + change.field + "={:at} WHERE id={:id}").
			Bind(dbx.Params{"at": stamp(change.at), "id": change.id}).Execute()
		require.NoError(t, err)
	}
	path := "/api/omni/sessions/" + sessionOne + "/history"
	read := func(auth, suffix string) map[string]any {
		return omniJSON(t, a.request("GET", path+suffix, auth, nil), 200)
	}
	full := read(a.token, "")
	require.Equal(t, sessionOne, full["session"].(map[string]any)["session_id"])
	require.Nil(t, full["next_before"])
	require.Nil(t, full["next_cursor"])
	items := full["items"].([]any)
	require.Len(t, items, 7)
	kinds := []string{}
	for _, item := range items {
		kinds = append(kinds, item.(map[string]any)["kind"].(string))
		require.NotEqual(t, "PRIVATE NEVER EXPOSE", item.(map[string]any)["body"])
	}
	require.Equal(t, []string{"closed", "handoff", "chat", "reply", "asked", "ask", "registered"}, kinds)
	require.Equal(t, "History handoff", items[1].(map[string]any)["body"])
	require.Equal(t, "omni", items[2].(map[string]any)["channel"])
	require.Equal(t, "Latest reply", items[3].(map[string]any)["body"])
	require.Equal(t, "accepted", items[3].(map[string]any)["status"])
	require.Equal(t, "Incoming ask", items[4].(map[string]any)["title"])
	require.Equal(t, "Outgoing body", items[5].(map[string]any)["body"])

	// Both another device and its PB user can read this session.
	require.Equal(t, full, read(otherDevice, ""))
	init := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("initialize", nil)), 200)
	require.Equal(t, true, init["result"].(map[string]any)["capabilities"].(map[string]any)["omni"].(map[string]any)["session_history"])
	var paged []any
	suffix := "?limit=2"
	for n := 0; ; n++ {
		require.Less(t, n, 5)
		page := read(token, suffix)
		paged = append(paged, page["items"].([]any)...)
		if page["next_cursor"] == nil {
			break
		}
		suffix = "?limit=2&cursor=" + url.QueryEscape(page["next_cursor"].(string))
	}
	require.Equal(t, items, paged)
	// A sub-millisecond bound still includes the preceding stored millisecond.
	bound := base.Add(4*time.Second + 123*time.Millisecond + time.Nanosecond).Format(time.RFC3339Nano)
	fractional := read(token, "?before="+url.QueryEscape(bound))["items"].([]any)
	require.Equal(t, "chat", fractional[0].(map[string]any)["kind"])

	// Ties span kinds and multiple records of one kind. Even limit=1
	// must return every event exactly once, in the full-list order.
	extra := a.tool(t, token, "handoff", map[string]any{"session_id": sessionOne, "summary": "Another handoff"})
	extraRecord, err := a.app.FindRecordById("mm_handoffs", extra["id"].(string))
	require.NoError(t, err)
	extraRecord.Set("created_at", base.Add(6*time.Second+123*time.Millisecond))
	require.NoError(t, a.app.Save(extraRecord))
	_, err = a.app.DB().NewQuery("UPDATE mm_handoffs SET created_at={:at} WHERE id={:id}").
		Bind(dbx.Params{"at": stamp(6), "id": handoff["id"]}).Execute()
	require.NoError(t, err)
	tied := read(token, "?limit=1")
	require.Equal(t, "closed", tied["items"].([]any)[0].(map[string]any)["kind"])
	require.Equal(t, tied, read(token, "?limit=1"))
	var tiedPages []any
	suffix = "?limit=1"
	for n := 0; ; n++ {
		require.Less(t, n, 10)
		page := read(token, suffix)
		tiedPages = append(tiedPages, page["items"].([]any)...)
		if page["next_cursor"] == nil {
			break
		}
		suffix = "?limit=1&cursor=" + url.QueryEscape(page["next_cursor"].(string))
	}
	require.Equal(t, read(token, "")["items"], tiedPages)
	require.Len(t, tiedPages, 8)
	// Legacy before stays strictly temporal.
	afterTie := read(token, "?before="+url.QueryEscape(tied["next_before"].(string)))
	require.Len(t, afterTie["items"], 5)
	require.NoError(t, a.app.Delete(extraRecord))
	_, err = a.app.DB().NewQuery("UPDATE mm_handoffs SET created_at={:at} WHERE id={:id}").
		Bind(dbx.Params{"at": stamp(5), "id": handoff["id"]}).Execute()
	require.NoError(t, err)

	// Purging presence must not hide the retained record history.
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
	require.NoError(t, err)
	require.NoError(t, a.app.Delete(agent))
	purged := read(token, "")
	require.Nil(t, purged["session"])
	require.Equal(t, items[1:6], purged["items"])
}

func TestOmniSessionHistoryChatPrivacyAndAuth(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	partner, partnerPB, partnerDevice := omniChatPartner(t, a, "history-partner@example.com", "history-partner", "Partner workstation")
	_, thirdPB, _ := omniChatPartner(t, a, "history-third@example.com", "history-third", "Third workstation")
	a.tool(t, partnerDevice, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Partner history session"})
	a.tool(t, partnerDevice, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "Public body", "request_id": requestIDOne})
	a.tool(t, partnerDevice, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "history-third", "body": "Private DM body", "request_id": requestIDTwo})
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
	a.tool(t, token, "request_update", map[string]any{"session_id": sessionTwo, "id": ask, "status": "accepted", "result": "Initial assessment"})
	a.tool(t, token, "request_update", map[string]any{"session_id": otherHandler, "id": ask, "status": "in_progress"})

	reply := func() map[string]any {
		t.Helper()
		history, _ := a.v8(t, token, "session_read", map[string]any{"session": otherHandler, "view": "history"})
		return omniHistoryTestFind(t, history, ask, "reply")
	}
	retained := reply()
	require.Equal(t, "in_progress", retained["status"])
	require.Equal(t, "Initial assessment", retained["body"])
	require.Equal(t, map[string]any{"kind": "agent", "handle": "omni-user", "session_id": sessionTwo, "label": "Result author"}, retained["from"])

	a.tool(t, token, "request_update", map[string]any{"session_id": otherHandler, "id": ask, "status": "done", "result": "Final assessment"})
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
	a.tool(t, token, "request_update", map[string]any{"session_id": sessionTwo, "id": ask, "status": "accepted", "result": "Same text"})
	a.tool(t, token, "request_update", map[string]any{"session_id": otherHandler, "id": ask, "status": "in_progress", "result": "Same text"})
	history, _ := a.v8(t, token, "session_read", map[string]any{"session": otherHandler, "view": "history"})
	require.Equal(t, map[string]any{"kind": "agent", "handle": "omni-user", "session_id": otherHandler, "label": "Second author"}, omniHistoryTestFind(t, history, ask, "reply")["from"])
}
