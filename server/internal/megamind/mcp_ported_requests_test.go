//go:build testing

package megamind_test

import (
	"encoding/json"
	"net/url"
	"testing"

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
	stored, err := a.app.FindRecordById("mm_requests", id)
	require.NoError(t, err)
	require.Equal(t, "mainframe", stored.GetString("project"))
	replay := a.delegate(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "title": "Review the dispatcher", "body": "duplicate", "request_id": requestIDOne})
	require.Equal(t, id, replay["id"])
	stored, err = a.app.FindRecordById("mm_requests", id)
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
	handoff, err := a.app.FindRecordById("mm_handoffs", handoffID)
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
	count, err := a.app.CountRecords("mm_handoffs")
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
	stored, err := a.app.FindRecordById("mm_requests", created["id"].(string))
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
		r, err := a.app.FindRecordById("mm_requests", askToOAuth)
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
