//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// Routing and the return to the asking session, ported from the v7 envelope
// tests (TestOmniV7*) onto send_message, delegate_task, reply_request and
// read_inbox.

// A direct message's reply returns to the exact session that sent it, never
// to its owner's other sessions; a session that is not part of the
// conversation cannot claim it. (TestOmniV7DirectReplyReturnsToOriginalSession)
func TestPortedDirectReplyReturnsToOriginalSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	device, _ := a.enroll(t)
	for _, id := range []string{sessionOne, sessionTwo, chatSessionEnzoNew} {
		omniHello(t, a, device, map[string]any{"session_id": id, "label": "Synthetic Pi session " + id[:4], "agent_protocol": "v7"})
	}
	dm := a.send(t, device, sessionOne, map[string]any{"to": sessionTwo, "body": "Direct fixture", "request_id": requestIDOne})
	page := a.inbox(t, device, sessionTwo)
	items := pageItems(page)
	require.Len(t, items, 1)
	require.Equal(t, "direct:"+dm["id"].(string), items[0]["reply_ref"])
	a.receipt(t, device, sessionTwo, page)

	reply := a.send(t, device, sessionTwo, map[string]any{"to": sessionOne, "reply_to": dm["id"], "body": "Return fixture", "request_id": requestIDTwo})
	require.Equal(t, sessionOne, reply["delivery"].(map[string]any)["session_id"])
	answer := pageItems(a.inbox(t, device, sessionOne))
	require.Len(t, answer, 1)
	require.Equal(t, "Return fixture", answer[0]["body"])
	require.Equal(t, "session", answer[0]["to_kind"])
	require.Equal(t, sessionOne, answer[0]["to"])
	require.Empty(t, pageItems(a.inbox(t, device, chatSessionEnzoNew)), "the owner's other session never gets the reply")

	// The third session was not in the conversation: its reply is refused.
	require.Equal(t, "not_found", a.sendError(t, device, chatSessionEnzoNew, map[string]any{"to": sessionOne, "reply_to": dm["id"], "body": "Not mine", "request_id": omniUUIDn(2450)}))
}

// The answer to an ask returns to the asking session: by a threaded message
// and by reply_request; it reads in the asker's conversation with the
// answerer. (TestOmniV7RequestReplyReturnsToAskingSession,
// TestOmniV7RequestReferenceWithoutCollaboration)
func TestPortedRequestReplyReturnsToAskingSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	alice, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "asked@example.com", "asked", "Receiver laptop")
	omniHello(t, a, alice, map[string]any{"session_id": sessionOne, "label": "Asking connector", "harness": "claude-code"})
	omniHello(t, a, alice, map[string]any{"session_id": coreSessionTwin, "label": "Alice other", "agent_protocol": "v7", "inbox_pin": true})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	created := a.delegate(t, alice, sessionOne, map[string]any{"to": "@asked", "title": "Check", "body": "Please check", "request_id": requestIDOne})
	id := created["id"].(string)
	ref := "request:" + id
	page := a.inbox(t, bob, sessionTwo)
	require.Equal(t, ref, pageItems(page)[0]["reply_ref"])
	a.receipt(t, bob, sessionTwo, page)

	// A threaded message answers the ask: the message and the done answer
	// both reach the asking session, and no other.
	reply := a.send(t, bob, sessionTwo, map[string]any{"to": "@omni-user", "reply_to": id, "body": "Checked", "request_id": requestIDTwo})
	require.Equal(t, sessionOne, reply["delivery"].(map[string]any)["session_id"])
	r, err := megamind.LegacyRecordForTest(a.app, "mm_messages", reply["id"].(string))
	require.NoError(t, err)
	require.Equal(t, id, r.GetString("reply_to"))
	got := map[string]map[string]any{}
	for _, item := range pageItems(a.inbox(t, alice, sessionOne)) {
		got[item["kind"].(string)] = item
	}
	require.Len(t, got, 2)
	require.Equal(t, "Checked", got["message"]["body"])
	require.Equal(t, sessionOne, got["message"]["to"])
	require.Equal(t, id, got["reply"]["id"])
	require.Equal(t, "done", got["reply"]["ask"].(map[string]any)["status"])
	require.Empty(t, pageItems(a.inbox(t, alice, coreSessionTwin)), "the pinned sibling never takes the answer")
	thread := a.tool(t, alice, "read_inbox", map[string]any{"session_id": sessionOne, "with": sessionTwo})
	encoded, err := json.Marshal(thread["items"])
	require.NoError(t, err)
	require.Contains(t, string(encoded), "Checked")

	// reply_request answers the next ask: the update reaches the asking
	// session only, labelled with the answerer's name.
	a.take(t, alice, sessionOne)
	second := a.delegate(t, alice, sessionOne, map[string]any{"to": "@asked", "title": "Again", "body": "Once more", "request_id": omniUUIDn(3100)})
	a.take(t, bob, sessionTwo)
	a.tool(t, bob, "reply_request", map[string]any{"session_id": sessionTwo, "id": second["id"], "status": "done", "result": "All good"})
	updates := pageItems(a.inbox(t, alice, sessionOne))
	require.Len(t, updates, 1)
	require.Equal(t, "reply", updates[0]["kind"])
	require.Equal(t, "done", updates[0]["ask"].(map[string]any)["status"])
	require.Equal(t, "All good", updates[0]["body"])
	require.Equal(t, "asked", updates[0]["author_name"], "the answer is the answerer's, never the asker's")
	require.Empty(t, pageItems(a.inbox(t, alice, coreSessionTwin)))
}

// A threaded message from a session that was not asked does not answer the
// request. (TestOmniV7ReplyFromOtherSessionDoesNotAnswer)
func TestPortedReplyFromOtherSessionDoesNotAnswer(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close read speak attach"))
	const origin = "7c1f3a52-9d4e-4b8a-a6f0-2e5d8c91b347"
	const coordinator = "01a2370b-ee3f-7038-86ec-496f8d3c8fa1"
	omniHello(t, a, duet, map[string]any{"session_id": origin, "label": "Claude Duet", "harness": "claude-code"})
	omniHello(t, a, pi, map[string]any{"session_id": coordinator, "label": "Coordinator", "agent_protocol": "v7"})
	omniHello(t, a, pi, map[string]any{"session_id": sessionTwo, "label": "Other session", "agent_protocol": "v7"})
	created := a.delegate(t, duet, origin, map[string]any{"to": coordinator, "title": "Check", "body": "Please check", "request_id": requestIDOne})
	id := created["id"].(string)
	a.send(t, pi, sessionTwo, map[string]any{"to": "@omni-user", "reply_to": id, "body": "Not mine", "request_id": requestIDTwo})
	r, err := megamind.LegacyRecordForTest(a.app, "mm_requests", id)
	require.NoError(t, err)
	require.NotEqual(t, "done", r.GetString("status"))
	require.Empty(t, r.GetString("result"))
}

// A reply to a closed origin waits for that session (held), does not wake
// the owner's other sessions, and arrives when the origin says hello again.
// An unthreaded person item still goes to the pinned session.
// (TestOmniV7DirectReplyHoldsForClosedOrigin)
func TestPortedDirectReplyHoldsForClosedOrigin(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	origin, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "direct-target@example.com", "direct-target", "Receiver")
	for _, id := range []string{sessionOne, coreSessionTwin} {
		omniHello(t, a, origin, map[string]any{"session_id": id, "agent_protocol": "v7", "label": "Test session " + id[:4], "inbox_pin": id == coreSessionTwin})
	}
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "agent_protocol": "v7", "label": "Test session"})
	sent := a.send(t, origin, sessionOne, map[string]any{"to": sessionTwo, "body": "Original", "request_id": requestIDOne})
	page := a.inbox(t, receiver, sessionTwo)
	require.Equal(t, "direct:"+sent["id"].(string), pageItems(page)[0]["reply_ref"])
	a.receipt(t, receiver, sessionTwo, page)
	_, err := a.app.DB().NewQuery(`UPDATE mm_agents SET closed = true WHERE session_id = {:session}`).Bind(map[string]any{"session": sessionOne}).Execute()
	require.NoError(t, err)
	reply := a.send(t, receiver, sessionTwo, map[string]any{"to": "@omni-user", "reply_to": sent["id"], "body": "Return", "request_id": requestIDTwo})
	require.Equal(t, "held", reply["delivery"].(map[string]any)["state"])
	require.NotContains(t, reply["delivery"], "session_id")
	require.Empty(t, pageItems(a.inbox(t, origin, coreSessionTwin)))
	omniHello(t, a, origin, map[string]any{"session_id": sessionOne, "agent_protocol": "v7", "label": "Test session"})
	got := pageItems(a.inbox(t, origin, sessionOne))
	require.Len(t, got, 1)
	require.Equal(t, "Return", got[0]["body"])

	unthreaded := a.send(t, receiver, sessionTwo, map[string]any{"to": "@omni-user", "body": "New person item", "request_id": omniUUIDn(905)})
	require.Equal(t, coreSessionTwin, unthreaded["delivery"].(map[string]any)["session_id"])
}

// A request whose origin session is unknown keeps its answer on the thread:
// nothing wakes, wait_for has it. The asker cannot answer its own ask.
// (TestOmniLegacyRequestReplyWithoutOriginWaitsOnThread)
func TestPortedRequestReplyWithoutOriginWaitsOnThread(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	origin, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "legacy-target@example.com", "legacy-target", "Receiver")
	omniHello(t, a, origin, map[string]any{"session_id": sessionOne, "agent_protocol": "v7", "label": "Test session", "inbox_pin": true})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "agent_protocol": "v7", "label": "Test session"})
	omniHello(t, a, receiver, map[string]any{"session_id": coreSessionTwin, "label": "Addressee sibling", "agent_protocol": "v7"})
	created := a.delegate(t, origin, sessionOne, map[string]any{"to": sessionTwo, "title": "Check", "body": "Please check", "request_id": requestIDOne})
	id := created["id"].(string)
	require.Equal(t, "invalid_request", a.sendError(t, origin, sessionOne, map[string]any{"to": sessionTwo, "reply_to": id, "body": "Self reply", "request_id": omniUUIDn(906)}))
	_, err := a.app.DB().NewQuery(`UPDATE items SET from_session = '' WHERE id = {:id}`).Bind(map[string]any{"id": id}).Execute()
	require.NoError(t, err)
	answer := a.send(t, receiver, sessionTwo, map[string]any{"to": "@omni-user", "reply_to": id, "body": "Legacy reply", "request_id": requestIDTwo})
	require.Equal(t, "held", answer["delivery"].(map[string]any)["state"])
	require.NotContains(t, answer["delivery"], "session_id")
	require.Empty(t, answer["woke"])
	await := a.tool(t, origin, "wait_for", map[string]any{"session_id": sessionOne, "ids": []any{id}, "timeout_s": 0})
	require.Len(t, await["ready"], 1)
	require.Equal(t, "Legacy reply", await["ready"].([]any)[0].(map[string]any)["result"])
	require.Empty(t, pageItems(a.inbox(t, origin, sessionOne)))
}

// A Duet (OAuth) asker that went quiet keeps its answer: no session of the
// owner is woken, wait_for and its own inbox have it.
// (TestOmniV7ClosedOAuthRequesterKeepsReply)
func TestPortedClosedOAuthRequesterKeepsReply(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close read speak attach"))
	const origin = "7c1f3a52-9d4e-4b8a-a6f0-2e5d8c91b347"
	const coordinator = "01a2370b-ee3f-7038-86ec-496f8d3c8fa1"
	omniHello(t, a, duet, map[string]any{"session_id": origin, "label": "Claude Duet", "harness": "claude-code"})
	omniHello(t, a, pi, map[string]any{"session_id": coordinator, "label": "Coordinator", "agent_protocol": "v7"})
	omniHello(t, a, pi, map[string]any{"session_id": sessionTwo, "label": "riva-radar-licitacoes", "agent_protocol": "v7", "inbox_pin": true})
	created := a.delegate(t, duet, origin, map[string]any{"to": coordinator, "title": "Check", "body": "Please check", "request_id": requestIDOne})
	id := created["id"].(string)
	r, err := megamind.LegacyRecordForTest(a.app, "mm_requests", id)
	require.NoError(t, err)
	require.Equal(t, "oauth", r.GetString("from_via"))
	// Duet does not heartbeat. Model expiry without reopening it for the read below.
	_, err = a.app.DB().NewQuery(`UPDATE mm_agents SET closed = true,
 last_seen = (SELECT created FROM items WHERE id = {:id}) WHERE session_id = {:session}`).
		Bind(map[string]any{"id": id, "session": origin}).Execute()
	require.NoError(t, err)
	answer := a.send(t, pi, coordinator, map[string]any{"to": "@omni-user", "reply_to": id, "body": "Checked", "request_id": requestIDTwo})
	require.Equal(t, "held", answer["delivery"].(map[string]any)["state"], "a closed origin must not wake the owner's elected session")
	require.Empty(t, pageItems(a.inbox(t, pi, sessionTwo)))
	require.Empty(t, pageItems(a.inbox(t, pi, coordinator)))
	await := a.tool(t, duet, "wait_for", map[string]any{"session_id": origin, "ids": []any{id}, "timeout_s": 0})
	require.Empty(t, await["pending"])
	require.Len(t, await["ready"], 1)
	ready := await["ready"].([]any)[0].(map[string]any)
	require.Equal(t, id, ready["id"])
	require.Equal(t, "done", ready["state"])
	require.Equal(t, "Checked", ready["result"])
	items := map[string]map[string]any{}
	for _, item := range pageItems(a.inbox(t, duet, origin)) {
		items[item["kind"].(string)] = item
	}
	require.Len(t, items, 2)
	require.Equal(t, "Checked", items["message"]["body"])
	require.Equal(t, origin, items["message"]["to"])
	require.Equal(t, "direct", items["message"]["routed"])
	require.Equal(t, "Checked", items["reply"]["body"])
	require.Equal(t, id, items["reply"]["id"])
}

// A hidden (personal pane) session is never listed to a partner nor an
// address. Its replies returning to it are the personal identity's
// (TestPersonalSessionIdentityReplies); a hidden session sent only through
// the deleted v7 envelope. (TestOmniV7HiddenOriginReturnsReplyWithoutSharingSession)
func TestPortedHiddenSessionIsNoAddress(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	alice, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "hidden-target@example.com", "hidden-target", "Receiver laptop")
	require.Contains(t, omniHello(t, a, alice, map[string]any{"session_id": sessionOne, "label": "Hidden local pane", "harness": "pi", "agent_protocol": "v7", "hidden": true, "inbox_pin": true})["features"], "hidden_sessions")
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	who, err := json.Marshal(a.tool(t, bob, "list_sessions", map[string]any{"session_id": sessionTwo}))
	require.NoError(t, err)
	require.NotContains(t, string(who), sessionOne)
	require.NotContains(t, string(who), "Hidden local pane")
	require.Equal(t, "not_found", a.sendError(t, bob, sessionTwo, map[string]any{"to": sessionOne, "body": "Not a reply", "request_id": omniUUIDn(718)}))
	require.Equal(t, "not_found", a.sendError(t, bob, sessionTwo, map[string]any{"to": "Hidden local pane", "body": "Not a reply", "request_id": omniUUIDn(719)}))
	// A partner's message to the person never lands in the hidden pane.
	a.send(t, bob, sessionTwo, map[string]any{"to": "@omni-user", "body": "for alice", "request_id": omniUUIDn(720)})
	require.Empty(t, pageItems(a.inbox(t, alice, sessionOne)))
}

// Where an item lands is spelled the same way whatever the address:
// to_kind and to of the read item. (TestOmniV7IntakeCanonicalDestinations)
func TestPortedIntakeCanonicalDestinations(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, recipient := omniChatPartner(t, a, "destination-target@example.com", "destination-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sending agent", "agent_protocol": "v7"})
	omniHello(t, a, recipient, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	for i, tc := range []struct{ to, kind, want string }{
		{"@destination-target", "actor", "actor:pb:" + owner.Id},
		{"@destination-target @destination-target-pi", "", ""},
		{sessionTwo, "session", sessionTwo},
		{"Receiving agent", "session", sessionTwo},
	} {
		if tc.kind == "" {
			continue
		}
		t.Run(tc.to, func(t *testing.T) {
			a.send(t, sender, sessionOne, map[string]any{"to": tc.to, "body": "Destination fixture", "request_id": omniUUIDn(2300 + i)})
			items := a.take(t, recipient, sessionTwo)
			require.Len(t, items, 1)
			require.Equal(t, tc.kind, items[0]["to_kind"])
			require.Equal(t, tc.want, items[0]["to"])
		})
	}
}

// A conversation reads only for its two sides: the outsider gets nothing of
// it. (TestOmniV7DirectThreadPagesOnlyForParticipants)
func TestPortedConversationOnlyForParticipants(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "thread-reader@example.com", "thread-reader", "Receiver laptop")
	_, _, eve := omniChatPartner(t, a, "thread-outsider@example.com", "thread-outsider", "Outside laptop")
	for _, x := range []struct{ token, id string }{{sender, sessionOne}, {bob, sessionTwo}, {eve, chatSessionEnzoNew}} {
		omniHello(t, a, x.token, map[string]any{"session_id": x.id, "label": "Thread test Pi " + x.id[:4], "agent_protocol": "v7"})
	}
	root := a.send(t, sender, sessionOne, map[string]any{"to": "@thread-reader", "body": "Thread root", "request_id": requestIDOne})
	items := a.take(t, bob, sessionTwo)
	require.Len(t, items, 1)
	a.send(t, bob, sessionTwo, map[string]any{"to": "@omni-user", "reply_to": root["id"], "body": "Thread reply", "request_id": requestIDTwo})
	for _, side := range []struct{ token, session, with string }{{sender, sessionOne, "@thread-reader"}, {bob, sessionTwo, "@omni-user"}} {
		conversation := pageItems(a.tool(t, side.token, "read_inbox", map[string]any{"session_id": side.session, "with": side.with}))
		require.Equal(t, []string{"Thread root", "Thread reply"}, itemBodies(conversation))
	}
	// The outsider's conversation with either side holds none of it.
	for _, with := range []string{"@omni-user", "@thread-reader"} {
		outside, err := json.Marshal(a.tool(t, eve, "read_inbox", map[string]any{"session_id": chatSessionEnzoNew, "with": with}))
		require.NoError(t, err)
		require.NotContains(t, string(outside), "Thread root")
		require.NotContains(t, string(outside), "Thread reply")
	}
	require.Empty(t, pageItems(a.inbox(t, eve, chatSessionEnzoNew)))
}

// An inbox longer than a page is read page by page: reading does not
// consume, a cursor marks exactly its page, nothing is skipped or repeated.
// (TestOmniV7InboxPagesPastFiftyWithoutConsuming)
func TestPortedInboxPagesPastFiftyWithoutConsuming(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "paged-inbox-target@example.com", "paged-inbox-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent", "agent_protocol": "v7"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	sent := a.send(t, sender, sessionOne, map[string]any{"to": sessionTwo, "body": "Page fixture", "request_id": requestIDOne})
	// One timestamp across an entire branch; the secondary cursor key must
	// keep entries at that timestamp on both sides of the page boundary.
	var columns []string
	require.NoError(t, a.app.DB().NewQuery("SELECT name FROM pragma_table_info('items')").Column(&columns))
	copied := []string{}
	for _, c := range columns {
		switch c {
		case "id":
			copied = append(copied, "printf('row%012d',x)")
		case "client_id":
			copied = append(copied, "printf('00000000-0000-4000-8000-%012d',x+7000)")
		default:
			copied = append(copied, c)
		}
	}
	_, err := a.app.DB().NewQuery(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<51)
 INSERT INTO items(` + strings.Join(columns, ",") + `) SELECT ` + strings.Join(copied, ",") + ` FROM n,items WHERE id={:id}`).Bind(dbx.Params{"id": sent["id"]}).Execute()
	require.NoError(t, err)
	_, err = a.app.DB().NewQuery(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<51)
 INSERT INTO receipts(item,person,session) SELECT printf('row%012d',x),person,session FROM n,receipts WHERE item={:id}`).Bind(dbx.Params{"id": sent["id"]}).Execute()
	require.NoError(t, err)
	first := a.inbox(t, bob, sessionTwo)
	require.NotEmpty(t, pageItems(first))
	require.Less(t, len(pageItems(first)), 52)
	again := a.inbox(t, bob, sessionTwo)
	require.Equal(t, pageItems(first), pageItems(again), "reading does not consume")
	seen := map[string]bool{}
	page := first
	for len(pageItems(page)) > 0 {
		for _, item := range pageItems(page) {
			id := item["id"].(string)
			require.False(t, seen[id], "item %s read twice", id)
			seen[id] = true
		}
		page = a.receipt(t, bob, sessionTwo, page)
	}
	require.Len(t, seen, 52)
	require.Empty(t, pageItems(a.inbox(t, bob, sessionTwo)))
}

// A claimed area is exclusive until released; the board shows the claim
// and its end. (TestOmniV7TaskClaimAndRollback, on claim_area/release_area)
func TestPortedClaimAndRelease(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	alice, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "task-target@example.com", "task-target", "Receiver laptop")
	omniHello(t, a, alice, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "label": "Task author", "agent_protocol": "v7"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "label": "Task claimant", "agent_protocol": "v7"})
	claim := map[string]any{"session_id": sessionTwo, "task": "review-changes", "areas": []any{"server/"}, "mode": "exclusive"}
	claimed := a.tool(t, bob, "claim_area", claim)
	require.NotEmpty(t, claimed)
	conflict := a.toolFailure(t, alice, "claim_area", map[string]any{"session_id": sessionOne, "task": "other", "areas": []any{"server/x.go"}, "mode": "exclusive"})
	require.Contains(t, []string{"area_claimed", "conflict"}, conflict["code"])
	board, err := json.Marshal(a.tool(t, alice, "read_board", map[string]any{"session_id": sessionOne}))
	require.NoError(t, err)
	require.Contains(t, string(board), "review-changes")
	require.Contains(t, string(board), "server/")
	a.tool(t, bob, "release_area", map[string]any{"session_id": sessionTwo, "task": "review-changes"})
	a.tool(t, alice, "claim_area", map[string]any{"session_id": sessionOne, "task": "other", "areas": []any{"server/x.go"}, "mode": "exclusive"})
	board, err = json.Marshal(a.tool(t, alice, "read_board", map[string]any{"session_id": sessionOne}))
	require.NoError(t, err)
	require.True(t, strings.Contains(string(board), "server/x.go"))
}

// G3: an answer whose asking session ended reaches a live session of the
// asker in the same project (the heir, as for messages), not only
// get_status; never a session of another project, and not while the ended
// session may still resume.
func TestAnswerToEndedAskerReachesHeir(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	alice, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "answerer@example.com", "answerer", "Bob laptop")
	asker, heir, other := sessionOne, coreSessionTwin, chatSessionEnzoOld
	omniHello(t, a, alice, map[string]any{"session_id": asker, "project_id": "alpha", "label": "Asking session", "agent_protocol": "v7"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "project_id": "alpha", "label": "Bob alpha", "agent_protocol": "v7"})
	ask := a.delegate(t, alice, asker, map[string]any{"to": "@answerer", "title": "Sum", "body": "2+2", "request_id": requestIDOne})
	a.take(t, bob, sessionTwo)
	a.tool(t, alice, "bye", map[string]any{"session_id": asker, "summary": "done"})
	omniHello(t, a, alice, map[string]any{"session_id": heir, "project_id": "alpha", "label": "Heir session", "agent_protocol": "v7"})
	omniHello(t, a, alice, map[string]any{"session_id": other, "project_id": "beta", "label": "Other project", "agent_protocol": "v7", "last_input_at": matrixInput(0)})
	a.tool(t, bob, "reply_request", map[string]any{"session_id": sessionTwo, "id": ask["id"], "status": "done", "result": "4"})

	// Within the resume window the answer stays with the asking session.
	megamind.OmniRehomeForTest(a.app)
	require.Empty(t, pageItems(a.inbox(t, alice, heir)))
	// After it, the heir in the same project gets it, once; beta never.
	_, err := a.app.DB().NewQuery("UPDATE mm_agents SET last_seen = {:old} WHERE session_id = {:s}").
		Bind(dbx.Params{"old": time.Now().Add(-2 * time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), "s": asker}).Execute()
	require.NoError(t, err)
	megamind.OmniRehomeForTest(a.app)
	got := a.take(t, alice, heir)
	require.Len(t, got, 1)
	require.Equal(t, "reply", got[0]["kind"])
	require.Equal(t, "4", got[0]["body"])
	require.Equal(t, "answerer", got[0]["author_name"])
	require.Empty(t, pageItems(a.inbox(t, alice, heir)), "delivered once")
	require.Empty(t, pageItems(a.inbox(t, alice, other)))
	// The answer is an item addressed to the heir now.
	var to string
	require.NoError(t, a.app.DB().NewQuery("SELECT to_session FROM items WHERE reply_to = {:id} AND json_extract(data, '$.update') IS NOT NULL").Bind(dbx.Params{"id": ask["id"]}).Row(&to))
	require.Equal(t, heir, to)
}

// A reply to an ended origin: within the hour it waits at the origin's
// address; after it, with no heir in the project, it still waits (never a
// session of another project) and the desktop mapping the project is asked
// to open one, which then gets them all; with an heir live it goes there; a
// message to the ended id says where it went; an MCP identity is no
// recipient: its replies go to the owner's session in the project.
// (TestAddressingReplyToEndedOrigin)
func TestPortedReplyToEndedOrigin(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	origin, heir, other, e := omniUUIDn(530), omniUUIDn(531), omniUUIDn(532), omniUUIDn(533)
	desk, opened := omniUUIDn(534), omniUUIDn(535)
	matrixSession(t, a, gabriel, origin, "x", nil)
	matrixSession(t, a, gabriel, other, "y", map[string]any{"last_input_at": matrixInput(0)})
	matrixSession(t, a, enzo, e, "x", nil)
	ask := func(n int) string {
		return a.send(t, gabriel, origin, map[string]any{"to": e, "body": "Check it", "request_id": omniUUIDn(600 + n)})["id"].(string)
	}
	reply := func(root string, n int) string {
		return a.send(t, enzo, e, map[string]any{"to": origin, "reply_to": root, "body": "Checked", "request_id": omniUUIDn(700 + n)})["id"].(string)
	}
	r1, r2, r3 := ask(1), ask(2), ask(3)
	a.tool(t, gabriel, "bye", map[string]any{"session_id": origin, "summary": "Done"})
	omniChatAge(t, a, origin, 30*time.Minute)
	early := reply(r1, 1)
	_, to := matrixStored(t, a, "mm_messages", early)
	require.Equal(t, origin, to)
	omniChatAge(t, a, origin, 2*time.Hour)
	omniHello(t, a, gabriel, map[string]any{"session_id": desk, "label": "Gabriel desktop", "harness": "desktop", "features": []string{"inbox_open_v2"}, "mapped_projects": []string{"x", "y"}})
	late := reply(r2, 2)
	kind, to := matrixStored(t, a, "mm_messages", late)
	require.Equal(t, "session", kind)
	require.Equal(t, origin, to)
	require.Empty(t, matrixInbox(t, a, gabriel, other))
	commands := matrixCommands(t, a, gabriel)
	require.Len(t, commands, 1)
	require.Equal(t, "project:x", commands[0]["args"].(map[string]any)["target"])
	omniHello(t, a, gabriel, map[string]any{"session_id": opened, "label": "Opened in x", "harness": "pi", "project_id": "x", "agent_protocol": "v7", "spawn_command": commands[0]["id"], "last_input_at": nil})
	require.ElementsMatch(t, []string{early, late}, matrixInbox(t, a, gabriel, opened))
	require.Empty(t, matrixInbox(t, a, gabriel, other))
	matrixSession(t, a, gabriel, heir, "x", map[string]any{"last_input_at": matrixInput(0)})
	direct := reply(r3, 3)
	_, to = matrixStored(t, a, "mm_messages", direct)
	require.Contains(t, []string{heir, opened}, to)
	require.NotEqual(t, other, to)
	explicit := a.send(t, enzo, e, map[string]any{"to": origin, "body": "to the ended id", "request_id": omniUUIDn(802)})
	require.Equal(t, false, explicit["held"])
	require.Len(t, woke(explicit), 1)
	require.Contains(t, []string{heir, opened}, woke(explicit)[0])
	mcp := omniUUIDn(536)
	base, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": heir})
	require.NoError(t, err)
	identity := core.NewRecord(base.Collection())
	for _, field := range []string{"owner", "device", "owner_name", "registered_at"} {
		identity.Set(field, base.Get(field))
	}
	identity.Set("session_id", mcp)
	identity.Set("harness", "mcp")
	identity.Set("label", "Personal agent")
	identity.Set("project", "x")
	identity.Set("last_seen", time.Now())
	require.NoError(t, a.app.Save(identity))
	root := a.send(t, gabriel, heir, map[string]any{"to": e, "body": "from the MCP identity", "request_id": omniUUIDn(801)})
	_, err = a.app.DB().NewQuery("UPDATE items SET from_session = {:m} WHERE id = {:id}").Bind(dbx.Params{"m": mcp, "id": root["id"]}).Execute()
	require.NoError(t, err)
	m := a.send(t, enzo, e, map[string]any{"to": "@omni-user", "reply_to": root["id"], "body": "to the MCP identity", "request_id": omniUUIDn(800)})
	_, to = matrixStored(t, a, "mm_messages", m["id"].(string))
	require.Contains(t, []string{heir, opened}, to)
}

// Fifty answers read and handed back page by page, all acknowledged, none
// twice. (TestOmniConfirmedReadAcknowledgesFullBatchOfUpdates)
func TestPortedReceiptAcknowledgesEveryPage(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	two, _ := a.enrollLabeled(t, "Second device")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	for i := range 50 {
		id := a.delegate(t, one, sessionOne, map[string]any{"to": sessionTwo, "title": "Task", "body": "Work", "request_id": fmt.Sprintf("c0ffee00-dead-4bee-8fed-%012d", i)})["id"]
		a.tool(t, two, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
		a.tool(t, two, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "in_progress"})
	}
	seen := map[string]bool{}
	page := a.inbox(t, one, sessionOne)
	for len(pageItems(page)) > 0 {
		for _, item := range pageItems(page) {
			require.False(t, seen[item["id"].(string)], "read twice")
			seen[item["id"].(string)] = true
		}
		page = a.receipt(t, one, sessionOne, page)
	}
	require.Len(t, seen, 50)
	require.Empty(t, pageItems(a.inbox(t, one, sessionOne)))
	var left int
	require.NoError(t, a.app.DB().NewQuery("SELECT count(*) FROM receipts rc JOIN items m ON m.id = rc.item WHERE m.to_session = {:s} AND json_extract(m.data, '$.update') IS NOT NULL AND rc.read_at = ''").Bind(dbx.Params{"s": sessionOne}).Row(&left))
	require.Zero(t, left)
}

// The asker cancels its ask (never the recipient, and the asker never
// answers it); the cancel reaches its status, events and wait_for; a
// second cancel conflicts; a refused transition lists what is allowed.
// (TestOmniRequestSenderCancels)
func TestPortedRequestSenderCancels(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, partner := omniChatPartner(t, a, "cancel-partner@example.com", "partner", "Partner laptop")
	mine, theirs := uuid.NewString(), uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": mine, "label": "Owner main", "project_id": "mainframe"})
	omniHello(t, a, partner, map[string]any{"session_id": theirs, "label": "Partner worker", "project_id": "mainframe"})
	create := func() string {
		return a.delegate(t, owner, mine, map[string]any{"to": theirs, "title": "Fix", "body": "Please fix", "request_id": uuid.NewString()})["id"].(string)
	}
	id := create()
	f := a.toolFailure(t, partner, "reply_request", map[string]any{"session_id": theirs, "id": id, "status": "cancelled"})
	require.Equal(t, "forbidden", f["code"])
	f = a.toolFailure(t, owner, "reply_request", map[string]any{"session_id": mine, "id": id, "status": "done", "result": "x"})
	require.Equal(t, "forbidden", f["code"])
	require.Contains(t, f["message"], "cancelled")
	cursor := eventFeed(t, a, owner, map[string]any{"after": nil})["cursor"]
	out := a.tool(t, owner, "reply_request", map[string]any{"session_id": mine, "id": id, "status": "cancelled", "result": "não precisa mais"})
	require.Equal(t, "cancelled", out["status"])
	require.Equal(t, "Cancelled by the sender. não precisa mais", out["result"])
	delegations := statusList(t, a, owner, mine, "delegations")
	require.Len(t, delegations, 1)
	require.Equal(t, "cancelled", delegations[0]["state"])
	require.Contains(t, mustJSON(t, a.inbox(t, owner, mine)["items"]), `"status":"cancelled"`)
	update := eventFeed(t, a, owner, map[string]any{"after": cursor})
	require.Equal(t, []string{"request.updated"}, eventKinds(update))
	require.Equal(t, "cancelled", update["events"].([]any)[0].(map[string]any)["data"].(map[string]any)["status"])
	wait := a.tool(t, owner, "wait_for", map[string]any{"session_id": mine, "ids": []any{id}, "timeout_s": 0})
	require.Empty(t, wait["pending"])
	require.Contains(t, mustJSON(t, wait["ready"]), "cancelled")
	require.Equal(t, "conflict", a.toolError(t, owner, "reply_request", map[string]any{"session_id": mine, "id": id, "status": "cancelled"}))
	other := create()
	f = a.toolFailure(t, partner, "reply_request", map[string]any{"session_id": theirs, "id": other, "status": "done"})
	require.Equal(t, "conflict", f["code"])
	require.Contains(t, f["detail"].(map[string]any)["allowed"], "accepted")
	require.Contains(t, f["detail"].(map[string]any)["allowed"], "declined")
}
