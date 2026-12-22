//go:build testing

package megamind_test

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// Requests (delegate_task, send_message ask, reply_request) and their
// provenance, ported from request_create, request_update, requests_list,
// reply, handoff and the v7 envelope.

func findItem(t *testing.T, items []map[string]any, id string) map[string]any {
	t.Helper()
	for _, item := range items {
		if item["id"] == id {
			return item
		}
	}
	t.Fatalf("item %s not found in %v", id, items)
	return nil
}

func findKind(t *testing.T, items []map[string]any, id, kind string) map[string]any {
	t.Helper()
	for _, item := range items {
		if item["id"] == id && item["kind"] == kind {
			return item
		}
	}
	t.Fatalf("%s %s not found in %v", kind, id, items)
	return nil
}

// statusList is get_status's view of one side of the requests: the asker's
// delegations, or the asks waiting for the caller.
func statusList(t *testing.T, a *omniTestAPI, token, session, list string) []map[string]any {
	t.Helper()
	status := a.tool(t, token, "get_status", map[string]any{"session_id": session})
	var raw []any
	switch list {
	case "delegations":
		raw, _ = status["delegations"].([]any)
	case "asks":
		raw, _ = status["inbox"].(map[string]any)["asks_for_me"].([]any)
	}
	out := []map[string]any{}
	for _, r := range raw {
		out = append(out, r.(map[string]any))
	}
	return out
}

// A request: idempotent, never to oneself, read once by its recipient,
// answered only by it through allowed transitions; the answer reaches the
// asker until its page is handed back; done with a result records a handoff.
// (TestOmniRequestCycleAndHandoff)
func TestPortedRequestCycleAndHandoff(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, deviceTwo := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	omniHello(t, a, tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here", "branch": "feat/worker", "paths": []any{"internal/hub/omni_store.go"}})

	created := a.delegate(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "title": "Review the dispatcher", "body": "Please review internal/hub/omni_store.go", "request_id": requestIDOne})
	id := created["id"].(string)
	require.Equal(t, "sent", created["state"])
	stored, err := megamind.LegacyRecordForTest(a.app, "mm_requests", id)
	require.NoError(t, err)
	require.Equal(t, "mainframe", stored.GetString("project"))
	replay := a.delegate(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "title": "Review the dispatcher", "body": "duplicate", "request_id": requestIDOne})
	require.Equal(t, id, replay["id"])
	stored, err = megamind.LegacyRecordForTest(a.app, "mm_requests", id)
	require.NoError(t, err)
	require.Equal(t, "Please review internal/hub/omni_store.go", stored.GetString("body"))

	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "delegate_task", map[string]any{"session_id": sessionOne, "to": sessionOne, "title": "Self", "body": "no", "request_id": requestIDTwo}))
	require.Equal(t, "not_found", a.toolError(t, tokenOne, "delegate_task", map[string]any{"session_id": sessionOne, "to": omniUUIDn(9), "title": "Ghost", "body": "no", "request_id": requestIDTwo}))

	page := a.inbox(t, tokenTwo, sessionTwo)
	items := pageItems(page)
	require.Len(t, items, 1)
	require.Equal(t, "ask", items[0]["kind"])
	require.Equal(t, id, items[0]["id"])
	require.Equal(t, "Requester session here", items[0]["author_label"])
	a.receipt(t, tokenTwo, sessionTwo, page)

	require.Equal(t, "forbidden", a.toolError(t, tokenOne, "reply_request", map[string]any{"session_id": sessionOne, "id": id, "status": "accepted"}))
	require.Equal(t, "conflict", a.toolError(t, tokenTwo, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "done"}), "done without a result")
	accepted := a.tool(t, tokenTwo, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
	require.Equal(t, "accepted", accepted["status"])
	require.Equal(t, sessionTwo, accepted["handled_by_session"])
	require.Equal(t, "conflict", a.toolError(t, tokenTwo, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "declined"}))

	require.Empty(t, pageItems(a.inbox(t, tokenTwo, sessionTwo)))
	updates := a.inbox(t, tokenOne, sessionOne)
	require.Len(t, pageItems(updates), 1)
	require.Equal(t, "reply", pageItems(updates)[0]["kind"])
	require.Equal(t, "accepted", pageItems(updates)[0]["ask"].(map[string]any)["status"])
	require.Len(t, pageItems(a.inbox(t, tokenOne, sessionOne)), 1, "until its page comes back")
	a.receipt(t, tokenOne, sessionOne, updates)
	require.Empty(t, pageItems(a.inbox(t, tokenOne, sessionOne)))

	done := a.tool(t, tokenTwo, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "done", "result": "Reviewed; two comments on the dispatcher."})
	require.Equal(t, "done", done["status"])
	handoffID, ok := done["handoff_id"].(string)
	require.True(t, ok)
	handoff, err := megamind.LegacyRecordForTest(a.app, "mm_handoffs", handoffID)
	require.NoError(t, err)
	require.Equal(t, "Reviewed; two comments on the dispatcher.", handoff.GetString("summary"))
	require.Equal(t, "feat/worker", handoff.GetString("branch"))
	require.Equal(t, deviceTwo, handoff.GetString("device"))

	// get_status: the asker's delegation is done; nothing waits for the worker.
	delegations := statusList(t, a, tokenOne, sessionOne, "delegations")
	require.Len(t, delegations, 1)
	require.Equal(t, "done", delegations[0]["state"])
	require.Empty(t, statusList(t, a, tokenTwo, sessionTwo, "asks"))

	// Ending the session with a summary records a handoff too.
	a.tool(t, tokenTwo, "bye", map[string]any{"session_id": sessionTwo, "summary": "Stopping here; rebase pending."})
	count, err := a.app.CountRecords("items", dbx.HashExp{"kind": "handoff"})
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
}

// A request to another session of the same device reaches exactly that
// session; never back to the asker's own session or device.
// (TestOmniRequestCreateSameDeviceSessions)
func TestPortedRequestSameDeviceSessions(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Origin session"})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "label": "Cross-project session", "project_id": "other-project"})
	omniHello(t, a, token, map[string]any{"session_id": coreSessionTwin, "label": "Same-project session"})

	created := a.delegate(t, token, sessionOne, map[string]any{"to": sessionTwo, "title": "Cross-project task", "body": "Please review", "request_id": requestIDOne})
	stored, err := megamind.LegacyRecordForTest(a.app, "mm_requests", created["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "mainframe", stored.GetString("project"), "request metadata still defaults to the source project")
	require.Empty(t, pageItems(a.inbox(t, token, sessionOne)))
	require.Empty(t, pageItems(a.inbox(t, token, coreSessionTwin)))
	items := pageItems(a.inbox(t, token, sessionTwo))
	require.Len(t, items, 1)
	require.Equal(t, created["id"], items[0]["id"])
	for i, to := range []string{sessionOne, "device:" + deviceID} {
		require.Equal(t, "invalid_request", a.toolError(t, token, "delegate_task", map[string]any{"session_id": sessionOne, "to": to, "title": "Self", "body": "no", "request_id": omniUUIDn(70 + i)}))
	}
	require.Equal(t, "sent", a.delegate(t, token, sessionOne, map[string]any{"to": coreSessionTwin, "title": "Same project", "body": "Please", "request_id": requestIDTwo})["state"])
}

// Every item says who sent it and through which credential (from_owner_id,
// from_via), the owner's own credential marks from_self; provenance cannot
// be forged; an answer is attributed to the answering credential, and a
// status-only update never attests a result it did not write.
// (TestOmniSenderProvenance)
func TestPortedSenderProvenance(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	client := omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{"redirect_uris": []string{claudeCallback}}), 201)["client_id"].(string)
	q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"},
		"state": {"test"}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}}
	approved := omniJSON(t, oauthForm(a, oauthBase+"/authorize?"+q.Encode(), a.token, url.Values{"action": {"approve"}}), 200)
	callback, err := url.Parse(approved["redirect_uri"].(string))
	require.NoError(t, err)
	oauth := omniJSON(t, oauthForm(a, oauthBase+"/token", "", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {claudeCallback},
		"code": {callback.Query().Get("code")}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"},
	}), 200)["access_token"].(string)
	peer, _, device := omniChatPartner(t, a, "peer@example.com", "peer", "Peer laptop")
	for token, session := range map[string]string{oauth: sessionOne, device: sessionTwo} {
		omniHello(t, a, token, map[string]any{"session_id": session, "project_id": "mainframe", "harness": "pi", "label": "Test session", "inbox_pin": false, "last_input_at": "2025-01-01T00:00:00Z"})
	}
	check := func(items []map[string]any, ref, owner, via string) map[string]any {
		t.Helper()
		for _, item := range items {
			if item["id"] == ref || item["reply_ref"] == "chat:"+ref || item["reply_ref"] == "direct:"+ref || item["reply_ref"] == "request:"+ref {
				require.Equal(t, owner, item["from_owner_id"], item)
				require.Equal(t, via, item["from_via"], item)
				return item
			}
		}
		t.Fatalf("%s not in %v", ref, items)
		return nil
	}
	// The Duet has no project of its own: a person item names one.
	require.Equal(t, "invalid_request", a.sendError(t, oauth, sessionOne, map[string]any{"to": "@peer", "body": "chat", "request_id": omniUUIDn(1)}))
	chat := a.send(t, oauth, sessionOne, map[string]any{"to": "@peer", "body": "chat", "project": "mainframe", "request_id": omniUUIDn(1)})["id"].(string)
	message := a.send(t, oauth, sessionOne, map[string]any{"to": sessionTwo, "body": "message", "request_id": omniUUIDn(2)})["id"].(string)
	ask := a.send(t, oauth, sessionOne, map[string]any{"to": sessionTwo, "body": "question", "request_id": omniUUIDn(3), "ask": true})["id"].(string)
	inbox := pageItems(a.inbox(t, device, sessionTwo))
	for _, id := range []string{chat, message, ask} {
		check(inbox, id, a.user.Id, "oauth")
	}
	check(pageItems(a.tool(t, device, "read_inbox", map[string]any{"session_id": sessionTwo, "with": sessionOne})), message, a.user.Id, "oauth")
	check(pageItems(a.tool(t, oauth, "read_inbox", map[string]any{"session_id": sessionOne, "with": "@peer"})), chat, a.user.Id, "oauth")
	require.NotContains(t, check(inbox, message, a.user.Id, "oauth"), "from_self")

	ownDevice, _ := a.enrollLabeled(t, "OAuth owner's laptop")
	ownSession := "a3333333-3333-4333-8333-333333333333"
	omniHello(t, a, ownDevice, map[string]any{"session_id": ownSession, "label": "Owner agent"})
	ownerMessage := a.send(t, oauth, sessionOne, map[string]any{"to": ownSession, "body": "OAuth owner input", "request_id": omniUUIDn(6)})["id"].(string)
	require.Equal(t, true, check(pageItems(a.inbox(t, ownDevice, ownSession)), ownerMessage, a.user.Id, "oauth")["from_self"])

	// Provenance is never an argument.
	for _, field := range []string{"from_owner_id", "from_via", "result_owner_id", "result_via", "from_self"} {
		require.Equal(t, "invalid_request", a.sendError(t, device, sessionTwo, map[string]any{"to": sessionOne, "body": "forged provenance", "request_id": omniUUIDn(4), field: "spoofed"}), field)
	}
	a.take(t, oauth, sessionOne)
	a.tool(t, device, "reply_request", map[string]any{"session_id": sessionTwo, "id": ask, "status": "accepted"})
	finished := a.tool(t, device, "reply_request", map[string]any{"session_id": sessionTwo, "id": ask, "status": "done", "result": "answer"})
	answers := pageItems(a.inbox(t, oauth, sessionOne))
	require.NotContains(t, check(answers, ask, peer.Id, "device"), "from_self")
	a.take(t, oauth, sessionOne)

	// The answer of an ask to the OAuth session is attributed to it; a
	// status-only update cannot attach authority to the earlier result.
	a.take(t, device, sessionTwo)
	askToOAuth := a.send(t, device, sessionTwo, map[string]any{"to": sessionOne, "body": "another question", "request_id": omniUUIDn(5), "ask": true})["id"].(string)
	stored := func() map[string]any {
		r, err := megamind.LegacyRecordForTest(a.app, "mm_requests", askToOAuth)
		require.NoError(t, err)
		return map[string]any{"result_owner_id": r.GetString("result_owner_id"), "result_via": r.GetString("result_via"), "result": r.GetString("result"),
			"from_owner_id": r.GetString("from_owner"), "from_via": r.GetString("from_via")}
	}
	require.Empty(t, stored()["result_owner_id"])
	replyResult := a.tool(t, oauth, "reply_request", map[string]any{"session_id": sessionOne, "id": askToOAuth, "status": "accepted", "result": "OAuth reply"})
	reply := check(pageItems(a.inbox(t, device, sessionTwo)), askToOAuth, a.user.Id, "oauth")
	require.Equal(t, "OAuth reply", reply["body"])
	require.NotContains(t, reply, "from_self")
	checkResult := func(item map[string]any) {
		t.Helper()
		require.Equal(t, peer.Id, item["from_owner_id"])
		require.Equal(t, "device", item["from_via"])
		require.Equal(t, "OAuth reply", item["result"])
		require.Equal(t, a.user.Id, item["result_owner_id"])
		require.Equal(t, "oauth", item["result_via"])
	}
	checkResult(replyResult)
	checkResult(stored())
	a.take(t, device, sessionTwo)
	statusUpdate := a.tool(t, oauth, "reply_request", map[string]any{"session_id": sessionOne, "id": askToOAuth, "status": "done"})
	checkResult(statusUpdate)
	statusOnly := findKind(t, pageItems(a.inbox(t, device, sessionTwo)), askToOAuth, "reply")
	require.Equal(t, "OAuth reply", statusOnly["body"])
	require.NotContains(t, statusOnly, "from_owner_id")
	require.NotContains(t, statusOnly, "from_via")
	checkResult(stored())

	// A goodbye carries the OAuth provenance into the history.
	bye := a.tool(t, oauth, "bye", map[string]any{"session_id": sessionOne, "summary": "bye summary"})
	one := omniJSON(t, a.request("GET", "/api/omni/sessions/"+sessionOne+"/history", a.token, nil), 200)
	oneItems := []map[string]any{}
	for _, raw := range one["items"].([]any) {
		oneItems = append(oneItems, raw.(map[string]any))
	}
	for _, entry := range []struct{ id, body string }{{bye["id"].(string), "bye summary"}} {
		item := check(oneItems, entry.id, a.user.Id, "oauth")
		require.Equal(t, entry.body, item["body"])
	}
	two := omniJSON(t, a.request("GET", "/api/omni/sessions/"+sessionTwo+"/history", a.token, nil), 200)
	twoItems := []map[string]any{}
	for _, raw := range two["items"].([]any) {
		twoItems = append(twoItems, raw.(map[string]any))
	}
	require.Equal(t, "answer", check(twoItems, finished["handoff_id"].(string), peer.Id, "device")["body"])
}

// The owner's sessions on two devices: what one sends the other gets as
// from_self, with its session as the source, in the inbox, the
// conversation and the history; a partner's item never is from_self, and
// cannot claim it; a status-only answer never attests the earlier result.
// (TestOmniSameOwnerSessionDelivery)
func TestPortedSameOwnerSessionDelivery(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enrollLabeled(t, "Gabriel device A")
	receiver, _ := a.enrollLabeled(t, "Gabriel device B")
	member, _, memberToken := omniChatPartner(t, a, "owner-test-member@example.com", "owner-test-member", "Member laptop")
	memberSession := "a3333333-3333-4333-8333-333333333333"
	for _, session := range []struct{ token, id, label string }{
		{sender, sessionOne, "Gabriel A"}, {receiver, sessionTwo, "Gabriel B"}, {memberToken, memberSession, "Member session"},
	} {
		omniHello(t, a, session.token, map[string]any{"session_id": session.id, "label": session.label + " session", "agent_protocol": "v7"})
	}
	check := func(item map[string]any, owner string, self bool) {
		t.Helper()
		require.Equal(t, owner, item["from_owner_id"], item)
		require.Equal(t, "device", item["from_via"], item)
		if self {
			require.Equal(t, true, item["from_self"], item)
		} else {
			require.NotContains(t, item, "from_self")
		}
	}
	message := a.send(t, sender, sessionOne, map[string]any{"to": sessionTwo, "body": "from A", "request_id": omniUUIDn(21)})["id"].(string)
	steer := a.tool(t, sender, "steer_session", map[string]any{"session_id": sessionOne, "session": sessionTwo, "input": "steer B"})
	require.Equal(t, true, steer["delivered"])
	ask := a.send(t, sender, sessionOne, map[string]any{"to": sessionTwo, "body": "check this", "request_id": omniUUIDn(22), "ask": true})["id"].(string)
	require.Equal(t, "invalid_request", a.sendError(t, memberToken, memberSession, map[string]any{"to": sessionTwo, "body": "from member", "request_id": omniUUIDn(23), "from_self": true}))
	other := a.send(t, memberToken, memberSession, map[string]any{"to": sessionTwo, "body": "from member", "request_id": omniUUIDn(23)})["id"].(string)
	inbox := pageItems(a.inbox(t, receiver, sessionTwo))
	for _, id := range []string{message, steer["id"].(string), ask} {
		check(findItem(t, inbox, id), a.user.Id, true)
	}
	check(findItem(t, inbox, other), member.Id, false)
	require.NotEmpty(t, findItem(t, inbox, message)["generation"])
	check(findItem(t, pageItems(a.tool(t, receiver, "read_inbox", map[string]any{"session_id": sessionTwo, "with": sessionOne})), message), a.user.Id, true)
	history := pageItems(a.tool(t, receiver, "read_session", map[string]any{"session_id": sessionTwo, "session": sessionTwo, "view": "history"}))
	require.Equal(t, true, findItem(t, history, ask)["from_self"])

	report := a.send(t, receiver, sessionTwo, map[string]any{"to": sessionOne, "body": "child report", "request_id": omniUUIDn(24)})["id"].(string)
	checkSource := func(item map[string]any, session, label string) {
		t.Helper()
		from, ok := item["from"].(map[string]any)
		require.True(t, ok, "%v", item)
		require.Equal(t, session, from["session_id"])
		require.Equal(t, label, from["label"])
	}
	checkSource(findItem(t, pageItems(a.inbox(t, sender, sessionOne)), report), sessionTwo, "Gabriel B session")
	history = pageItems(a.tool(t, receiver, "read_session", map[string]any{"session_id": sessionTwo, "session": sessionTwo, "view": "history"}))
	checkSource(findItem(t, history, steer["id"].(string)), sessionOne, "Gabriel A session")
	checkSource(findItem(t, history, report), sessionTwo, "Gabriel B session")
	require.Equal(t, "steer", findItem(t, history, steer["id"].(string))["kind"])
	reportItem := findItem(t, history, report)
	require.Equal(t, "report", reportItem["kind"])
	require.Equal(t, sessionOne, reportItem["to_session_id"])
	require.NotEmpty(t, reportItem["from"].(map[string]any)["handle"])
	foreign, err := json.Marshal(a.tool(t, memberToken, "read_session", map[string]any{"session_id": memberSession, "session": sessionTwo, "view": "history"}))
	require.NoError(t, err)
	require.NotContains(t, string(foreign), "child report")

	a.take(t, sender, sessionOne)
	a.tool(t, receiver, "reply_request", map[string]any{"session_id": sessionTwo, "id": ask, "status": "accepted", "result": "checking"})
	reply := findKind(t, pageItems(a.inbox(t, sender, sessionOne)), ask, "reply")
	check(reply, a.user.Id, true)
	checkSource(reply, sessionTwo, "Gabriel B session")

	a.tool(t, receiver, "reply_request", map[string]any{"session_id": sessionTwo, "id": ask, "status": "done"})
	await := a.tool(t, sender, "wait_for", map[string]any{"session_id": sessionOne, "ids": []any{ask}, "timeout_s": 0})
	result := await["ready"].([]any)[0].(map[string]any)
	require.Equal(t, "checking", result["result"])
	require.Equal(t, true, result["from_self"])
	require.NotContains(t, result, "from_owner_id")
	require.NotContains(t, result, "from_via")
}

func requestRecord(t *testing.T, a *omniTestAPI, id any) *core.Record {
	t.Helper()
	r, err := megamind.LegacyRecordForTest(a.app, "mm_requests", id.(string))
	require.NoError(t, err)
	return r
}

// An ask to @handle (any case) is the person's: it reaches their personal
// list; an unknown handle is not found; a retry after the handle changed
// replays the same request. (TestOmniRequestCreateByHandleReachesPersonalInbox,
// TestOmniRequestCreateByHandleReplaysAfterHandleChange)
func TestPortedRequestByHandle(t *testing.T) {
	a := newOmniTestAPI(t)
	source, _ := a.enroll(t)
	partner, _, target := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, source, map[string]any{"session_id": sessionOne, "label": "First session"})
	item := omniUserRequestCreate(t, a, source, sessionOne, "@ENZO", 1)
	require.Equal(t, partner.Id, requestRecord(t, a, item["id"]).GetString("to_owner"))
	listed := omniJSON(t, a.request("GET", "/api/omni/me/requests?box=inbox", target, nil), 200)
	require.Len(t, listed["items"], 1)
	require.Equal(t, item["id"], listed["items"].([]any)[0].(map[string]any)["id"])
	require.Equal(t, "not_found", a.toolError(t, source, "delegate_task", map[string]any{"session_id": sessionOne, "to": "@unknown", "title": "User request", "body": "Please review", "request_id": requestIDTwo}))
	partner.Set("handle", "enzo2")
	require.NoError(t, a.app.Save(partner))
	retry := omniUserRequestCreate(t, a, source, sessionOne, "@enzo", 1)
	require.Equal(t, item["id"], retry["id"])
}

// Accepting from the app hands the request to the person's session: it
// reads it once, and carries it to done. (TestOmniUserRequestAppAcceptDeliversToSession)
func TestPortedUserRequestAppAcceptDeliversToSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "accept-target@example.com", "accept-target", "Recipient Mac")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Recipient session", "agent_protocol": "v7"})
	id := omniUserRequestCreate(t, a, sender, sessionOne, "@accept-target", 1)["id"].(string)
	accepted := omniJSON(t, a.request("POST", "/api/omni/me/requests/"+id+"/reply", receiver, map[string]any{"status": "accepted"}), 200)
	require.Equal(t, "device", accepted["reply_via"])
	require.Equal(t, "accepted", accepted["status"])
	items := a.take(t, receiver, sessionTwo)
	require.Equal(t, []any{"request:" + id}, refsOf(items))
	r := requestRecord(t, a, id)
	require.False(t, r.GetDateTime("delivered_at").IsZero())
	require.False(t, r.GetDateTime("acked_at").IsZero())
	require.Equal(t, sessionTwo, r.GetString("inbox_handled_by_session"))
	require.Equal(t, "accepted", r.GetString("status"))
	done := a.tool(t, receiver, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "done", "result": "Finished"})
	require.Equal(t, sessionTwo, done["handled_by_session"])
}

// The personal request list (REST): every ask of the person, paged without
// skipping equal timestamps, nobody else's, labels of live sessions only,
// strict query checks, tenant and revocation enforced. (TestOmniUserRequestsList)
func TestPortedUserRequestsList(t *testing.T) {
	a, source, target, device := omniUserRequestsSetup(t)
	init := omniJSON(t, a.request("POST", "/api/omni/mcp", source, omniRPCBody("initialize", map[string]any{})), 200)
	require.Equal(t, true, init["result"].(map[string]any)["capabilities"].(map[string]any)["omni"].(map[string]any)["user_requests"])
	ids := []string{}
	for i, to := range []string{sessionTwo, "device:" + device, "actor:pb:" + a.user.Id} {
		item := omniUserRequestCreate(t, a, source, sessionOne, to, i+1)
		require.Equal(t, a.user.Id, requestRecord(t, a, item["id"]).GetString("to_owner"))
		ids = append(ids, item["id"].(string))
	}
	ids = append(ids, omniUserRequestCreate(t, a, target, sessionTwo, sessionOne, 4)["id"].(string))
	for _, id := range ids {
		_, err := a.app.DB().NewQuery("UPDATE items SET created = '2026-01-01 00:00:00.123Z' WHERE id = {:id}").Bind(map[string]any{"id": id}).Execute()
		require.NoError(t, err)
	}
	for _, auth := range []string{a.token, source} {
		listed := omniJSON(t, a.request("GET", "/api/omni/me/requests?box=inbox&status=open", auth, nil), 200)
		require.Len(t, listed["items"], 4)
		require.Nil(t, listed["next_cursor"])
		for _, item := range listed["items"].([]any) {
			request := item.(map[string]any)
			require.Equal(t, "omni-user", request["to_owner_name"])
			label := ""
			if request["id"] == ids[0] || request["id"] == ids[3] {
				label = "Session for user requests"
			}
			require.Equal(t, label, request["to_label"])
		}
	}
	for _, box := range []string{"inbox", "outbox", "all"} {
		seen := []string{}
		path := "/api/omni/me/requests?box=" + box + "&limit=1"
		for {
			page := omniJSON(t, a.request("GET", path, a.token, nil), 200)
			for _, item := range page["items"].([]any) {
				seen = append(seen, item.(map[string]any)["id"].(string))
			}
			if page["next_cursor"] == nil {
				break
			}
			require.Less(t, len(seen), 5)
			path = "/api/omni/me/requests?box=" + box + "&limit=1&cursor=" + url.QueryEscape(page["next_cursor"].(string))
		}
		require.ElementsMatch(t, ids, seen)
	}
	_, otherToken, _ := omniChatPartner(t, a, "other-inbox@example.com", "other-inbox", "Other user Mac")
	for _, box := range []string{"inbox", "outbox", "all"} {
		require.Empty(t, omniJSON(t, a.request("GET", "/api/omni/me/requests?box="+box, otherToken, nil), 200)["items"])
	}
	agent, err := a.app.FindFirstRecordByData("mm_agents", "session_id", sessionTwo)
	require.NoError(t, err)
	require.NoError(t, a.app.Delete(agent))
	listed := omniJSON(t, a.request("GET", "/api/omni/me/requests?box=inbox", source, nil), 200)
	require.Len(t, listed["items"], 4)
	for _, item := range listed["items"].([]any) {
		if item.(map[string]any)["id"] == ids[0] {
			require.Empty(t, item.(map[string]any)["to_label"])
		}
	}
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	omniJSON(t, a.request("GET", "/api/omni/me/requests", source, nil), 200)
	for _, query := range []string{"box=other", "status=bogus", "limit=0", "limit=101", "limit=x", "cursor=bad", "cursor=2026-13-40"} {
		omniJSON(t, a.request("GET", "/api/omni/me/requests?"+query, source, nil), 400)
	}
	omniJSON(t, a.request("GET", "/api/omni/me/requests?cursor=2027-01-01T00:00:00Z", source, nil), 200)
	omniJSON(t, a.request("GET", "/api/omni/me/requests", "", nil), 401)
	wrongTenant := a.request("GET", "/api/arca/me/requests", source, nil)
	require.Equal(t, 404, wrongTenant.Code)
	require.NotContains(t, wrongTenant.Body.String(), ids[0])
	omniJSON(t, a.request("POST", "/api/omni/devices/"+device+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("GET", "/api/omni/me/requests", target, nil), 401)
}

// Handing back the same page twice rewrites nothing. (TestOmniAcknowledgeOnlyWritesOnChange;
// its approval half went with approvals)
func TestPortedReceiptOnlyWritesOnChange(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	omniHello(t, a, tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})
	id := a.delegate(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "title": "Ack twice", "body": "please accept", "request_id": requestIDOne})["id"].(string)
	a.tool(t, tokenTwo, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
	page := a.inbox(t, tokenOne, sessionOne)
	require.Len(t, pageItems(page), 1)
	a.receipt(t, tokenOne, sessionOne, page)
	stamp := requestRecord(t, a, id).GetDateTime("updated").String()
	time.Sleep(1100 * time.Millisecond) // PB stores updated with second precision
	a.receipt(t, tokenOne, sessionOne, page)
	require.Equal(t, stamp, requestRecord(t, a, id).GetDateTime("updated").String(), "a repeated receipt rewrote the request")
}

// The event stream outlives the server's write timeout: a message sent
// later still arrives. (TestOmniEventStreamClearsWriteDeadline)
func TestPortedEventStreamClearsWriteDeadline(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	omniHello(t, a, tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})
	server := httptest.NewUnstartedServer(a.mux)
	server.Config.WriteTimeout = 300 * time.Millisecond
	server.StartTLS()
	defer server.Close()
	req, err := http.NewRequest("GET", server.URL+"/api/omni/events", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+tokenTwo)
	res, err := server.Client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	reader := bufio.NewReader(res.Body)
	preamble, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, preamble, ": connected")
	time.Sleep(600 * time.Millisecond)
	sent := a.send(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "body": "late hint", "request_id": requestIDOne})
	lines := make(chan string, 4)
	go func() {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				close(lines)
				return
			}
			lines <- line
		}
	}()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-lines:
			require.True(t, ok, "stream closed after the server WriteTimeout")
			if strings.HasPrefix(line, "data: ") {
				require.Contains(t, line, sent["id"].(string))
				return
			}
		case <-deadline:
			t.Fatal("no event delivered after the server WriteTimeout")
		}
	}
}

// Sixty already-notified answers never hide a fresh one.
// (TestOmniInboxNoStarvationFromNotifiedRecords; its approval half went with approvals)
func TestPortedInboxNoStarvationFromNotifiedRecords(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	omniHello(t, a, tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})
	for i := range 60 {
		a.seedRequest(t, map[string]any{"request_id": omniUUIDn(500 + i), "status": "done", "notified_status": "done", "updated_at": time.Now().Add(-time.Duration(60-i) * time.Minute)})
	}
	id := a.delegate(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "title": "Fresh request", "body": "answer me", "request_id": requestIDOne})["id"]
	a.tool(t, tokenTwo, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
	found := false
	for _, item := range pageItems(a.inbox(t, tokenOne, sessionOne)) {
		found = found || item["id"] == id && item["kind"] == "reply"
	}
	require.True(t, found, "new request update starved by notified records")
}

// Quantity limits: 100 open requests to one destination close it until one
// is done; 200 handoffs per session per rolling day.
// (TestOmniQuantityLimits; its approval half went with approvals)
func TestPortedQuantityLimits(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	omniHello(t, a, tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})
	for i := range 100 {
		a.seedRequest(t, map[string]any{"request_id": omniUUIDn(1000 + i), "status": "sent", "from_session": sessionTwo, "to_value": sessionTwo})
	}
	require.Equal(t, "rate_limited", a.toolError(t, tokenOne, "delegate_task", map[string]any{"session_id": sessionOne, "to": sessionTwo, "title": "One too many", "body": "no room", "request_id": requestIDOne}))
	closed, err := a.app.FindFirstRecordByFilter("items", "client_id = {:r}", map[string]any{"r": sessionTwo + ":" + omniUUIDn(1000)})
	require.NoError(t, err)
	closed.Set("state", "done")
	require.NoError(t, a.app.Save(closed))
	a.delegate(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "title": "Now it fits", "body": "room again", "request_id": requestIDOne})
	for range 200 {
		_, err := megamind.SeedLegacyForTest(a.app, "mm_handoffs", map[string]any{"session": sessionOne, "summary": "seeded", "created_at": time.Now().Add(-time.Hour)})
		require.NoError(t, err)
	}
	require.Equal(t, "rate_limited", a.toolError(t, tokenOne, "bye", map[string]any{"session_id": sessionOne, "summary": "one handoff too many"}))
	_, err = a.app.DB().NewQuery("UPDATE items SET created = {:at} WHERE id = (SELECT id FROM items WHERE kind = 'handoff' AND from_session = {:s} LIMIT 1)").
		Bind(dbx.Params{"at": time.Now().Add(-48 * time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), "s": sessionOne}).Execute()
	require.NoError(t, err)
	require.NotEmpty(t, a.tool(t, tokenOne, "bye", map[string]any{"session_id": sessionOne, "summary": "fits again"})["id"])
}

// Only the request's asker and addressee may thread on it.
// (TestOmniRelatedRequestBelongsToCaller; its approval half went with approvals)
func TestPortedRelatedRequestBelongsToCaller(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	_, _, tokenThree := omniChatPartner(t, a, "bystander@example.com", "bystander", "Third workstation")
	sessionThree := omniUUIDn(33)
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	omniHello(t, a, tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})
	omniHello(t, a, tokenThree, map[string]any{"session_id": sessionThree, "project_id": "mainframe", "harness": "pi", "label": "Bystander session here"})
	id := a.delegate(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "title": "Private thread", "body": "between one and two", "request_id": requestIDOne})["id"].(string)
	require.Equal(t, "not_found", a.sendError(t, tokenThree, sessionThree, map[string]any{"to": sessionOne, "body": "butting in", "request_id": omniUUIDn(41), "reply_to": id}))
	a.send(t, tokenTwo, sessionTwo, map[string]any{"to": sessionOne, "body": "on it", "request_id": omniUUIDn(43), "reply_to": id})
}
