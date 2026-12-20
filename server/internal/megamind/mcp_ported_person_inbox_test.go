//go:build testing

package megamind_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// The person inbox (items for @person), ported onto send_message,
// delegate_task and read_inbox, under the strict rule: an item is the
// person's session of the item's project; a hidden (personal) session takes
// only its owner's own items.

func refsOf(items []map[string]any) []any {
	out := []any{}
	for _, item := range items {
		out = append(out, item["reply_ref"])
	}
	return out
}

// Items held for an offline person outlive their date and go to the first
// session of their project that takes them; a session of another project
// never does. (TestOmniPersonInboxHeldPastExpiryGoesToFirstHello)
func TestPortedPersonInboxHeldPastExpiry(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, receiver := omniChatPartner(t, a, "offline@example.com", "offline", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	dm := a.send(t, sender, sessionOne, map[string]any{"to": "@offline", "body": "Chat DM", "request_id": requestIDOne})
	require.Equal(t, "held", dm["delivery"].(map[string]any)["state"])
	actor := a.send(t, sender, sessionOne, map[string]any{"to": "actor:pb:" + owner.Id, "body": "Actor DM", "request_id": requestIDTwo})
	request := omniUserRequestCreate(t, a, sender, sessionOne, "@offline", 140)
	for table, id := range map[string]any{"mm_chat_messages": dm["id"], "mm_requests": request["id"]} {
		_, err := a.app.DB().NewQuery("UPDATE " + table + " SET expires_at = '2000-01-01 00:00:00.000Z' WHERE id = {:id}").Bind(dbx.Params{"id": id}).Execute()
		require.NoError(t, err)
	}
	megamind.OmniExpireForTest(a.app)
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "First session", "agent_protocol": "v7", "project_id": "different"})
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Second session", "agent_protocol": "v7", "last_input_at": time.Now().UTC().Format(time.RFC3339), "inbox_pin": true})
	require.Empty(t, pageItems(a.inbox(t, receiver, sessionTwo)))
	page := a.inbox(t, receiver, chatSessionEnzoNew)
	require.ElementsMatch(t, []any{"chat:" + dm["id"].(string), "chat:" + actor["id"].(string), "request:" + request["id"].(string)}, refsOf(pageItems(page)))
	receipt := a.receipt(t, receiver, chatSessionEnzoNew, page)
	for _, raw := range receipt["intake"].([]any) {
		require.Equal(t, "committed", raw.(map[string]any)["state"])
	}
	require.Empty(t, pageItems(a.inbox(t, receiver, sessionTwo)))
}

// The owner's child asks the owner (the person): the owner's pinned
// personal pane takes it as the owner's own item, and the child's history
// names the person, never the handling pane. A message to oneself as a
// person is refused: address one of your sessions.
// (TestOmniPersonInboxHiddenHandlerStaysOutOfHistory,
// TestOmniPersonInboxSameOwnerReportDoesNotWake)
func TestPortedPersonInboxOwnReports(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Child pane", "agent_protocol": "v7", "last_input_at": nil})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "label": "Hidden pane", "agent_protocol": "v7", "inbox_pin": true, "hidden": true})
	to := "actor:pb:" + a.user.Id
	f := a.toolFailure(t, token, "send_message", map[string]any{"session_id": sessionOne, "to": to, "body": "Private handler report", "request_id": requestIDOne})
	require.Equal(t, "invalid_request", f["code"])
	require.Contains(t, f["message"], "id or label")
	ask := a.delegate(t, token, sessionOne, map[string]any{"to": to, "title": "Check report", "body": "Please act", "request_id": omniUUIDn(25)})
	page := a.inbox(t, token, sessionTwo)
	items := pageItems(page)
	require.Len(t, items, 1)
	require.Equal(t, ask["id"], items[0]["id"])
	require.Equal(t, true, items[0]["from_self"])
	require.Equal(t, sessionOne, items[0]["from"].(map[string]any)["session_id"])
	require.Equal(t, "Child pane", items[0]["from"].(map[string]any)["label"])
	history := func() map[string]any {
		for _, item := range pageItems(a.tool(t, token, "read_session", map[string]any{"session_id": sessionOne, "session": sessionOne, "view": "history"})) {
			if item["id"] == ask["id"] {
				return item
			}
		}
		t.Fatal("history omitted the ask")
		return nil
	}
	require.NotContains(t, history(), "to_session_id")
	a.receipt(t, token, sessionTwo, page)
	require.NotContains(t, history(), "to_session_id", "handled: still the person")
}

// A partner's DM never lands in the person's hidden (personal) pane, even
// with the latest input: it goes to their session of the project; a device
// item goes to that device's session; the hidden pane is never listed.
// (TestOmniPersonInboxHiddenWinsWithoutBecomingPublic, under strict addressing)
func TestPortedPersonInboxHiddenNeverTakesPartnerItems(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "personal@example.com", "personal", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Project session", "agent_protocol": "v7", "last_input_at": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)})
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Private session", "agent_protocol": "v7", "hidden": true, "last_input_at": time.Now().UTC().Format(time.RFC3339)})
	dm := a.send(t, sender, sessionOne, map[string]any{"to": "@personal", "body": "Personal DM", "request_id": requestIDOne})
	require.Equal(t, sessionTwo, dm["delivery"].(map[string]any)["session_id"])
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionTwo})
	require.NoError(t, err)
	deviceItem := a.send(t, sender, sessionOne, map[string]any{"to": "device:" + agent.GetString("device"), "body": "Not for the private pane", "request_id": requestIDTwo})
	require.Empty(t, pageItems(a.inbox(t, receiver, chatSessionEnzoNew)))
	visible := pageItems(a.inbox(t, receiver, sessionTwo))
	require.ElementsMatch(t, []any{"chat:" + dm["id"].(string), "direct:" + deviceItem["id"].(string)}, refsOf(visible))
	require.NotContains(t, fmt.Sprint(a.tool(t, sender, "list_sessions", map[string]any{"session_id": sessionOne})), chatSessionEnzoNew)
}

// A person takes at most 100 unread direct items from others; aged ones
// free their slots. (TestOmniPersonInboxHoldAgeReleasesDirectSlots; four
// senders, as each may post 30 a minute)
func TestPortedPersonInboxHoldAgeReleasesSlots(t *testing.T) {
	a := newOmniTestAPI(t)
	first, _ := a.enroll(t)
	owner, _, _ := omniChatPartner(t, a, "aged@example.com", "aged", "Recipient laptop")
	senders := []struct{ token, session string }{{first, sessionOne}}
	for i, email := range []string{"s1@example.com", "s2@example.com", "s3@example.com"} {
		_, _, token := omniChatPartner(t, a, email, fmt.Sprintf("sender%d", i), fmt.Sprintf("Sender laptop %d", i))
		senders = append(senders, struct{ token, session string }{token, omniUUIDn(3000 + i)})
	}
	for i, s := range senders {
		omniHello(t, a, s.token, map[string]any{"session_id": s.session, "label": fmt.Sprintf("Sender pane %d", i)})
	}
	send := func(s struct{ token, session string }, n int) map[string]any {
		return omniJSON(t, a.mcpCall(s.token, "send_message", map[string]any{"session_id": s.session, "to": "actor:pb:" + owner.Id, "body": "Aged item", "request_id": omniUUIDn(n)}), 200)
	}
	for i := 0; i < 100; i++ {
		res := omniToolPayload(t, send(senders[i%4], 2000+i))
		require.NotContains(t, res, "error", "item %d: %v", i, res)
	}
	full := omniToolPayload(t, send(senders[0], 2100))["error"].(map[string]any)
	require.Equal(t, "rate_limited", full["code"])
	require.Contains(t, full["message"], "inbox is full")
	for _, table := range []string{"mm_messages", "mm_chat_messages"} {
		_, err := a.app.DB().NewQuery("UPDATE " + table + " SET created = '2000-01-01 00:00:00.000Z'").Execute()
		require.NoError(t, err)
	}
	megamind.OmniExpireForTest(a.app)
	res := omniToolPayload(t, send(senders[0], 2101))
	require.NotContains(t, res, "error", "%v", res)
}

// An item offered to one session stays with it while it reads, whatever
// happens to the other sessions' pins and input; another session never gets
// it. (TestOmniPersonInboxOfferDoesNotMoveWhenInputChanges)
func TestPortedPersonInboxOfferDoesNotMove(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, receiver := omniChatPartner(t, a, "once@example.com", "once", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	presence := func(id string, pin bool) {
		omniHello(t, a, receiver, map[string]any{"session_id": id, "label": "Recipient session", "agent_protocol": "v7", "inbox_pin": pin})
	}
	presence(sessionTwo, true)
	presence(chatSessionEnzoNew, false)
	dm := a.send(t, sender, sessionOne, map[string]any{"to": "actor:pb:" + owner.Id, "body": "Only one session can take this", "request_id": requestIDOne})
	first := a.inbox(t, receiver, sessionTwo)
	require.Equal(t, []any{"chat:" + dm["id"].(string)}, refsOf(pageItems(first)))
	presence(sessionTwo, false)
	presence(chatSessionEnzoNew, true)
	require.Empty(t, pageItems(a.inbox(t, receiver, chatSessionEnzoNew)))
	receipt := a.receipt(t, receiver, sessionTwo, first)
	require.Equal(t, "committed", receipt["intake"].([]any)[0].(map[string]any)["state"])
	require.Empty(t, pageItems(a.inbox(t, receiver, chatSessionEnzoNew)))
}

// Reports to the owner's ended session wait for it; after the resume window
// they go to its heir in the same project, from the owner's own session.
// (TestOmniPersonInboxSendFallsBackFromClosedSession, under strict addressing)
func TestPortedReportsToEndedOwnSessionGoToHeir(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Child pane", "agent_protocol": "v7", "last_input_at": nil})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "label": "Origin pane"})
	a.tool(t, token, "bye", map[string]any{"session_id": sessionTwo, "summary": "Closed origin"})
	for i := range 2 {
		result := a.send(t, token, sessionOne, map[string]any{"to": sessionTwo, "body": fmt.Sprintf("report %d", i), "request_id": omniUUIDn(50 + i)})
		require.Equal(t, "held", result["delivery"].(map[string]any)["state"])
	}
	omniChatAge(t, a, sessionTwo, 2*time.Hour)
	omniHello(t, a, token, map[string]any{"session_id": chatSessionEnzoNew, "label": "Next recipient", "agent_protocol": "v7", "inbox_pin": true})
	items := pageItems(a.inbox(t, token, chatSessionEnzoNew))
	require.Equal(t, []string{"report 0", "report 1"}, itemBodies(items))
	for _, item := range items {
		require.Equal(t, true, item["from_self"])
		require.Equal(t, chatSessionEnzoNew, item["to"])
	}
}

// Other people's DMs never enter an unrelated session: a project DM waits
// for the person's session of that project, an unscoped one for a session
// without a project; a pin elsewhere takes neither.
// (TestOmniPersonInboxFirstKeepsOthersDMsOutOfUnrelatedSessions)
func TestPortedOthersDMsStayOutOfUnrelatedSessions(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	danilo, _ := a.enroll(t)
	_, _, gabriel := omniChatPartner(t, a, "gabriel@example.com", "gabriel", "Gabriel laptop")
	hello := func(token, id, project string, minutes int, pin bool) {
		omniHello(t, a, token, map[string]any{"session_id": id, "label": "session " + project, "project_id": project, "agent_protocol": "v7", "inbox_pin": pin,
			"last_input_at": time.Now().Add(-time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339)})
	}
	read := func(id string) []map[string]any { return pageItems(a.inbox(t, gabriel, id)) }
	hello(danilo, sessionOne, "frio-gostoso", 1, false)
	hello(danilo, omniUUIDn(402), "unscoped", 1, false)
	hello(gabriel, chatSessionEnzoNew, "milcent-agent", 0, false)
	a.send(t, danilo, sessionOne, map[string]any{"to": "@gabriel", "body": "Teknisa PDF", "request_id": requestIDOne})
	a.send(t, danilo, omniUUIDn(402), map[string]any{"to": "@gabriel", "body": "Tron layout is public", "project": "home", "request_id": requestIDTwo})
	require.Empty(t, read(chatSessionEnzoNew), "other people's DMs must not enter an unrelated session")
	hello(gabriel, chatSessionEnzoOld, "inbox", 60, true)
	require.Empty(t, read(chatSessionEnzoOld), "a pin in another project takes neither")
	hello(gabriel, sessionTwo, "frio-gostoso", 30, false)
	require.Equal(t, []string{"Teknisa PDF"}, itemBodies(read(sessionTwo)))
	hello(gabriel, coreSessionTwin, "unscoped", 90, false)
	require.Equal(t, []string{"Tron layout is public"}, itemBodies(read(coreSessionTwin)))
	require.Empty(t, read(chatSessionEnzoNew))
}

// A reply to a personal origin that ended goes to the owner's personal heir,
// never their public session. (TestAddressingPersonalOriginStaysPersonal)
func TestPortedPersonalOriginStaysPersonal(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	origin, public, personal, e := omniUUIDn(540), omniUUIDn(541), omniUUIDn(542), omniUUIDn(543)
	matrixSession(t, a, gabriel, origin, "x", nil)
	matrixSession(t, a, enzo, e, "x", nil)
	root := a.send(t, gabriel, origin, map[string]any{"to": e, "body": "Personal question", "request_id": requestIDOne})
	_, err := a.app.DB().NewQuery("UPDATE mm_agents SET hidden = true WHERE session_id = {:s}").Bind(dbx.Params{"s": origin}).Execute()
	require.NoError(t, err)
	a.tool(t, gabriel, "bye", map[string]any{"session_id": origin, "summary": "Done"})
	omniChatAge(t, a, origin, 2*time.Hour)
	matrixSession(t, a, gabriel, public, "x", map[string]any{"last_input_at": matrixInput(0)})
	matrixSession(t, a, gabriel, personal, "x", map[string]any{"last_input_at": matrixInput(5), "hidden": true})
	reply := a.send(t, enzo, e, map[string]any{"to": "@omni-user", "reply_to": root["id"], "body": "Answer", "request_id": requestIDTwo})
	_, to := matrixStored(t, a, "mm_messages", reply["id"].(string))
	require.Equal(t, personal, to)
}
