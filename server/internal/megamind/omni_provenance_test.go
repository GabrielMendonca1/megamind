//go:build testing

package megamind_test

import (
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOmniSenderProvenance(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	client := omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{
		"redirect_uris": []string{claudeCallback},
	}), 201)["client_id"].(string)
	q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"},
		"state": {"test"}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}}
	authorize := oauthBase + "/authorize?" + q.Encode()
	approved := omniJSON(t, oauthForm(a, authorize, a.token, url.Values{"action": {"approve"}}), 200)
	callback, err := url.Parse(approved["redirect_uri"].(string))
	require.NoError(t, err)
	oauth := omniJSON(t, oauthForm(a, oauthBase+"/token", "", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {claudeCallback},
		"code": {callback.Query().Get("code")}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"},
	}), 200)["access_token"].(string)
	peer, _, device := omniChatPartner(t, a, "peer@example.com", "peer", "Peer laptop")
	for token, session := range map[string]string{oauth: sessionOne, device: sessionTwo} {
		a.tool(t, token, "hello", map[string]any{"session_id": session, "project_id": "mainframe", "harness": "pi", "label": "Test session", "inbox_pin": false, "last_input_at": "2025-01-01T00:00:00Z"})
	}
	find := func(payload map[string]any, id string) map[string]any {
		t.Helper()
		for _, raw := range payload["items"].([]any) {
			item := raw.(map[string]any)
			if item["id"] == id {
				return item
			}
		}
		t.Fatalf("item %s not found in %v", id, payload)
		return nil
	}
	check := func(payload map[string]any, id, owner, via string) {
		t.Helper()
		item := find(payload, id)
		require.Equal(t, owner, item["from_owner_id"], item)
		require.Equal(t, via, item["from_via"], item)
	}
	chat := a.tool(t, oauth, "send", map[string]any{"session_id": sessionOne, "to": "@peer", "body": "chat", "request_id": omniUUIDn(1)})["id"].(string)
	message := a.tool(t, oauth, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "message", "request_id": omniUUIDn(2)})["id"].(string)
	ask := a.tool(t, oauth, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "question", "request_id": omniUUIDn(3), "ask": map[string]any{"title": "Question"}})["id"].(string)
	inbox := a.tool(t, device, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	for _, id := range []string{chat, message, ask} {
		check(inbox, id, a.user.Id, "oauth")
	}
	check(a.tool(t, device, "read", map[string]any{"session_id": sessionTwo, "with": sessionOne}), message, a.user.Id, "oauth")
	check(a.tool(t, device, "requests_list", map[string]any{"session_id": sessionTwo, "box": "inbox"}), ask, a.user.Id, "oauth")
	check(a.tool(t, oauth, "chat_read", map[string]any{"session_id": sessionOne, "channel": "peer"}), chat, a.user.Id, "oauth")
	require.NotContains(t, find(inbox, message), "from_self")

	ownDevice, _ := a.enrollLabeled(t, "OAuth owner's laptop")
	ownSession := "a3333333-3333-4333-8333-333333333333"
	omniHello(t, a, ownDevice, map[string]any{"session_id": ownSession, "label": "Owner agent"})
	ownerMessage := a.tool(t, oauth, "send", map[string]any{"session_id": sessionOne, "to": ownSession, "body": "OAuth owner input", "request_id": omniUUIDn(6)})["id"].(string)
	ownerInbox := a.tool(t, ownDevice, "read", map[string]any{"session_id": ownSession, "cursor": ""})
	check(ownerInbox, ownerMessage, a.user.Id, "oauth")
	require.Equal(t, true, find(ownerInbox, ownerMessage)["from_self"])

	for _, field := range []string{"from_owner_id", "from_via", "result_owner_id", "result_via"} {
		t.Run(field, func(t *testing.T) {
			args := map[string]any{"session_id": sessionTwo, "to": sessionOne, "body": "forged provenance", "request_id": omniUUIDn(4)}
			args[field] = "spoofed"
			require.Equal(t, "invalid_request", a.toolError(t, device, "send", args))
		})
	}
	a.tool(t, device, "reply", map[string]any{"session_id": sessionTwo, "id": ask, "status": "accepted"})
	finished := a.tool(t, device, "reply", map[string]any{"session_id": sessionTwo, "id": ask, "status": "done", "result": "answer"})
	inbox = a.tool(t, oauth, "read", map[string]any{"session_id": sessionOne, "cursor": ""})
	check(inbox, ask, peer.Id, "device")
	require.NotContains(t, find(inbox, ask), "from_self")

	// The request list stays attributed to the asker, while the reply delivered
	// to the asker uses the replying credential. A status-only update cannot
	// attach OAuth authority to a result inherited from the previous update.
	askToOAuth := a.tool(t, device, "send", map[string]any{"session_id": sessionTwo, "to": sessionOne, "body": "another question", "request_id": omniUUIDn(5), "ask": map[string]any{"title": "Question"}})["id"].(string)
	listed := func() map[string]any {
		return find(a.tool(t, device, "requests_list", map[string]any{"session_id": sessionTwo, "box": "outbox"}), askToOAuth)
	}
	require.NotContains(t, listed(), "result_owner_id")
	require.NotContains(t, listed(), "result_via")
	replyResult := a.tool(t, oauth, "reply", map[string]any{"session_id": sessionOne, "id": askToOAuth, "status": "accepted", "result": "OAuth reply"})
	inbox = a.tool(t, device, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	check(inbox, askToOAuth, a.user.Id, "oauth")
	reply := find(inbox, askToOAuth)
	require.Equal(t, "OAuth reply", reply["body"])
	require.NotContains(t, reply, "from_self")
	require.Equal(t, "Question", reply["ask"].(map[string]any)["title"])
	legacyUpdate := find(a.tool(t, device, "inbox", map[string]any{"session_id": sessionTwo}), askToOAuth)
	require.NotContains(t, legacyUpdate, "from_owner_id")
	require.NotContains(t, legacyUpdate, "from_via")
	checkResult := func(item map[string]any) {
		t.Helper()
		require.Equal(t, "another question", item["body"])
		require.Equal(t, peer.Id, item["from_owner_id"])
		require.Equal(t, "device", item["from_via"])
		require.Equal(t, "OAuth reply", item["result"])
		require.Equal(t, a.user.Id, item["result_owner_id"])
		require.Equal(t, "oauth", item["result_via"])
	}
	checkResult(replyResult)
	checkResult(listed())
	statusUpdate := a.tool(t, oauth, "request_update", map[string]any{"session_id": sessionOne, "id": askToOAuth, "status": "done"})
	checkResult(statusUpdate)
	inbox = a.tool(t, device, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	statusOnly := find(inbox, askToOAuth)
	require.Equal(t, "OAuth reply", statusOnly["body"])
	require.NotContains(t, statusOnly, "from_owner_id")
	require.NotContains(t, statusOnly, "from_via")
	checkResult(listed())

	handoff := a.tool(t, oauth, "handoff", map[string]any{"session_id": sessionOne, "summary": "handoff summary"})
	bye := a.tool(t, oauth, "bye", map[string]any{"session_id": sessionOne, "summary": "bye summary"})
	one := omniJSON(t, a.request("GET", "/api/omni/sessions/"+sessionOne+"/history", a.token, nil), 200)
	for _, entry := range []struct{ id, body string }{{handoff["id"].(string), "handoff summary"}, {bye["id"].(string), "bye summary"}} {
		check(one, entry.id, a.user.Id, "oauth")
		require.Equal(t, entry.body, find(one, entry.id)["body"])
	}
	two := omniJSON(t, a.request("GET", "/api/omni/sessions/"+sessionTwo+"/history", a.token, nil), 200)
	id := finished["handoff_id"].(string)
	check(two, id, peer.Id, "device")
	require.Equal(t, "answer", find(two, id)["body"])
}

func TestOmniSameOwnerSessionDelivery(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enrollLabeled(t, "Gabriel device A")
	receiver, _ := a.enrollLabeled(t, "Gabriel device B")
	member, _, memberToken := omniChatPartner(t, a, "owner-test-member@example.com", "owner-test-member", "Member laptop")
	memberSession := "a3333333-3333-4333-8333-333333333333"
	for _, session := range []struct{ token, id, label string }{
		{sender, sessionOne, "Gabriel A"}, {receiver, sessionTwo, "Gabriel B"}, {memberToken, memberSession, "Member session"},
	} {
		omniHello(t, a, session.token, map[string]any{"session_id": session.id, "label": session.label, "agent_protocol": "v7"})
	}
	find := func(payload map[string]any, id string) map[string]any {
		t.Helper()
		for _, raw := range payload["items"].([]any) {
			item := raw.(map[string]any)
			if item["id"] == id {
				return item
			}
		}
		t.Fatalf("item %s missing: %v", id, payload)
		return nil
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
	message := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "from A", "request_id": omniUUIDn(21)})["id"].(string)
	steer, _ := a.v8(t, sender, "session_steer", map[string]any{"session": sessionTwo, "input": "steer B", "session_id": sessionOne})
	require.Equal(t, true, steer["delivered"])
	ask := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "check this", "request_id": omniUUIDn(22), "ask": map[string]any{"title": "Check"}})["id"].(string)
	args := map[string]any{"session_id": memberSession, "to": sessionTwo, "body": "from member", "request_id": omniUUIDn(23), "from_self": true}
	require.Equal(t, "invalid_request", a.toolError(t, memberToken, "send", args))
	delete(args, "from_self")
	other := a.tool(t, memberToken, "send", args)["id"].(string)
	inbox := a.tool(t, receiver, "inbox", map[string]any{"session_id": sessionTwo})
	for _, id := range []string{message, steer["id"].(string), ask} {
		check(find(inbox, id), a.user.Id, true)
	}
	check(find(inbox, other), member.Id, false)
	intake, _ := a.v8(t, receiver, "inbox", map[string]any{"session_id": sessionTwo, "cursor": ""})
	for _, id := range []string{message, steer["id"].(string), ask} {
		check(find(intake, id), a.user.Id, true)
	}
	check(find(intake, other), member.Id, false)
	require.NotEmpty(t, find(intake, message)["generation"])
	thread, _ := a.v8(t, receiver, "inbox", map[string]any{"session_id": sessionTwo, "with": sessionOne})
	check(find(thread, message), a.user.Id, true)
	history, _ := a.v8(t, receiver, "session_read", map[string]any{"session": sessionTwo, "view": "history"})
	require.Equal(t, true, find(history, ask)["from_self"])

	report := a.tool(t, receiver, "send", map[string]any{"session_id": sessionTwo, "to": sessionOne, "body": "child report", "request_id": omniUUIDn(24)})["id"].(string)
	checkSource := func(item map[string]any, session, label string) {
		t.Helper()
		from, ok := item["from"].(map[string]any)
		require.True(t, ok, "%v", item)
		require.Equal(t, session, from["session_id"])
		require.Equal(t, label, from["label"])
	}
	checkSource(find(a.tool(t, sender, "inbox", map[string]any{"session_id": sessionOne}), report), sessionTwo, "Gabriel B")
	checkSource(find(a.tool(t, sender, "read", map[string]any{"session_id": sessionOne, "cursor": ""}), report), sessionTwo, "Gabriel B")
	history, _ = a.v8(t, receiver, "session_read", map[string]any{"session": sessionTwo, "view": "history"})
	checkSource(find(history, steer["id"].(string)), sessionOne, "Gabriel A")
	checkSource(find(history, report), sessionTwo, "Gabriel B")
	require.Equal(t, "steer", find(history, steer["id"].(string))["kind"])
	reportItem := find(history, report)
	require.Equal(t, "report", reportItem["kind"])
	require.Equal(t, report, reportItem["ref"])
	require.Equal(t, sessionOne, reportItem["to_session_id"])
	require.NotEmpty(t, reportItem["from"].(map[string]any)["handle"])
	foreign, _ := a.v8(t, memberToken, "session_read", map[string]any{"session": sessionTwo, "view": "history"})
	require.NotContains(t, fmt.Sprint(foreign["items"]), "child report")

	a.tool(t, receiver, "request_update", map[string]any{"session_id": sessionTwo, "id": ask, "status": "accepted", "result": "checking"})
	update := find(a.tool(t, sender, "inbox", map[string]any{"session_id": sessionOne}), ask)
	require.Equal(t, "request_update", update["kind"])
	require.Equal(t, true, update["from_self"])
	reply := find(a.tool(t, sender, "read", map[string]any{"session_id": sessionOne, "cursor": ""}), ask)
	require.Equal(t, "reply", reply["kind"])
	check(reply, a.user.Id, true)
	checkSource(update, sessionTwo, "Gabriel B")
	checkSource(reply, sessionTwo, "Gabriel B")

	// A status-only transition is from B, but cannot attest retained result text.
	a.tool(t, receiver, "request_update", map[string]any{"session_id": sessionTwo, "id": ask, "status": "done"})
	await, _ := a.v8(t, sender, "await", map[string]any{"ids": []string{ask}, "timeout_s": 0})
	result := await["ready"].([]any)[0].(map[string]any)
	require.Equal(t, "checking", result["result"])
	require.Equal(t, true, result["from_self"])
	require.NotContains(t, result, "from_owner_id")
	require.NotContains(t, result, "from_via")

}

func TestOmniHiddenThreadedRequestReplyRedactsOrigin(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enrollLabeled(t, "Sender laptop")
	private, _ := a.enrollLabeled(t, "Private laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane", "agent_protocol": "v7"})
	omniHello(t, a, private, map[string]any{"session_id": sessionTwo, "label": "Private pane", "agent_protocol": "v7", "hidden": true})
	ask := omniUserRequestCreate(t, a, sender, sessionOne, "@omni-user", 152)["id"].(string)
	a.tool(t, private, "send", map[string]any{"v7": map[string]any{
		"session_id": sessionTwo, "reply_to": "request:" + ask, "request_id": requestIDTwo, "body": "Private answer",
	}})
	redacted := map[string]any{"kind": "agent", "handle": "omni-user"}
	t.Run("request update", func(t *testing.T) {
		inbox := a.tool(t, sender, "inbox", map[string]any{"session_id": sessionOne})
		update := omniHistoryTestFind(t, inbox, ask, "request_update")
		require.Equal(t, "Private answer", update["result"])
		require.Equal(t, "done", update["status"])
		require.Equal(t, redacted, update["from"])
		require.Empty(t, update["handled_by_session"])
		read := a.tool(t, sender, "read", map[string]any{"session_id": sessionOne, "cursor": ""})
		require.Equal(t, redacted, omniHistoryTestFind(t, read, ask, "reply")["from"])
	})
	t.Run("history attribution", func(t *testing.T) {
		history, _ := a.v8(t, private, "session_read", map[string]any{"session": sessionTwo, "view": "history"})
		reply := omniHistoryTestFind(t, history, ask, "reply")
		require.Equal(t, "Private answer", reply["body"])
		require.Equal(t, redacted, reply["from"])
	})
}

func omniHistoryTestFind(t *testing.T, payload map[string]any, id, kind string) map[string]any {
	t.Helper()
	for _, raw := range payload["items"].([]any) {
		item := raw.(map[string]any)
		if item["id"] == id && item["kind"] == kind {
			return item
		}
	}
	t.Fatalf("%s %s missing: %v", kind, id, payload)
	return nil
}
