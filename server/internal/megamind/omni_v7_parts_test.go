//go:build testing

package megamind_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniV7DesktopAndAgentPartProvenance(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_DESKTOP_HUMAN_INGRESS_OMNI", "1")
	api := newOmniTestAPI(t)
	alice, _ := api.enroll(t)
	_, _, bob := omniChatPartner(t, api, "part-target@example.com", "part-target", "Receiver laptop")
	omniHello(t, api, alice, map[string]any{"session_id": sessionOne, "label": "Sender desktop", "harness": "desktop"})
	omniHello(t, api, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	human := api.tool(t, alice, "send", map[string]any{"session_id": sessionOne, "request_id": requestIDOne, "to": "@part-target", "body": "Please check status", "human": true})
	batch := api.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, batch["items"], 1)
	item := batch["items"].([]any)[0].(map[string]any)
	require.Equal(t, "chat:"+human["id"].(string), item["reply_ref"])
	require.Equal(t, "direct_human", item["parts"].([]any)[0].(map[string]any)["provenance"])
	api.tool(t, bob, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	response := api.tool(t, bob, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "request_id": requestIDTwo, "reply_to": item["reply_ref"], "body": "Status checked", "turn_origin": map[string]any{"kind": "member", "tenant": "omni", "reply_ref": item["reply_ref"]}}})
	message := response["message"].(map[string]any)
	require.Equal(t, item["reply_ref"], message["thread"])
	require.Equal(t, "member_agent", message["parts"].([]any)[0].(map[string]any)["provenance"])
	require.Equal(t, "forbidden", api.toolError(t, bob, "send", map[string]any{"session_id": sessionTwo, "request_id": omniUUIDn(999), "to": "@part-target", "body": "Not desktop", "human": true}))
}

func TestOmniV7HiddenOriginReturnsReplyWithoutSharingSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	api := newOmniTestAPI(t)
	alice, _ := api.enroll(t)
	_, _, bob := omniChatPartner(t, api, "hidden-target@example.com", "hidden-target", "Receiver laptop")
	require.Contains(t, omniHello(t, api, alice, map[string]any{"session_id": sessionOne, "label": "Hidden local pane", "harness": "pi", "agent_protocol": "v7", "hidden": true, "inbox_pin": true})["features"], "hidden_sessions")
	omniHello(t, api, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	who, err := json.Marshal(api.tool(t, bob, "who", map[string]any{}))
	require.NoError(t, err)
	require.NotContains(t, string(who), sessionOne)
	require.Equal(t, "not_found", api.toolError(t, bob, "send", map[string]any{"session_id": sessionTwo, "request_id": omniUUIDn(718), "to": sessionOne, "body": "Not a reply"}))
	send := func(token string, a map[string]any) map[string]any {
		return api.tool(t, token, "send", map[string]any{"v7": a})
	}
	first := send(alice, map[string]any{"session_id": sessionOne, "request_id": requestIDOne, "to": "@hidden-target", "body": "Hello from personal"})
	typed := first["message"].(map[string]any)
	require.NotContains(t, typed["author"], "session")
	require.NotContains(t, typed, "room")
	response := send(bob, map[string]any{"session_id": sessionTwo, "request_id": requestIDTwo, "reply_to": typed["id"], "body": "Reply to personal"})
	require.NotContains(t, response["delivery"], "session_id")
	read := api.tool(t, alice, "read", map[string]any{"session_id": sessionOne, "cursor": ""})
	require.Len(t, read["items"], 1)
	require.Equal(t, "Reply to personal", read["items"].([]any)[0].(map[string]any)["body"])
}

func TestOmniV7TaskClaimAndRollback(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	api := newOmniTestAPI(t)
	alice, _ := api.enroll(t)
	_, _, bob := omniChatPartner(t, api, "task-target@example.com", "task-target", "Receiver laptop")
	omniHello(t, api, alice, map[string]any{"session_id": sessionOne, "label": "Task author", "agent_protocol": "v7"})
	omniHello(t, api, bob, map[string]any{"session_id": sessionTwo, "project_id": "pi", "label": "Task claimant", "agent_protocol": "v7"})
	task := func(token string, args map[string]any) map[string]any {
		return api.tool(t, token, "reply", map[string]any{"v7": args})["task"].(map[string]any)
	}
	opened := task(alice, map[string]any{"session_id": sessionOne, "op": "open", "room": "mainframe", "title": "Review changes", "body": "Check the fixture", "to": "@task-target"})
	require.Equal(t, "open", opened["state"])
	claiming := map[string]any{"session_id": sessionTwo, "op": "claim", "id": opened["id"], "revision": opened["revision"], "bound_repo": "github.com/omni-tech/infra"}
	claimed := task(bob, claiming)
	require.Equal(t, "claimed", claimed["state"])
	require.Equal(t, "conflict", api.toolError(t, bob, "reply", map[string]any{"v7": claiming}))
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "0")
	require.Empty(t, api.tool(t, bob, "requests_list", map[string]any{"session_id": sessionTwo, "box": "inbox"})["items"])
	require.Equal(t, "not_found", api.toolError(t, bob, "reply", map[string]any{"session_id": sessionTwo, "id": opened["id"], "status": "done"}))
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	board := api.tool(t, bob, "read", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "view": "board", "id": "mainframe"}})
	require.Equal(t, claimed, board["items"].([]any)[0])
}

func TestOmniV7HiddenExplicitDirectReplies(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	alice, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "explicit-target@example.com", "explicit-target", "Receiver laptop")
	omniHello(t, a, alice, map[string]any{"session_id": sessionOne, "harness": "pi", "agent_protocol": "v7", "hidden": true, "label": "Private pane"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "harness": "pi", "agent_protocol": "v7", "label": "Receiving agent"})
	bobAgent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = '"+sessionTwo+"'")
	require.NoError(t, err)
	send := func(token string, args map[string]any) map[string]any {
		return a.tool(t, token, "send", map[string]any{"v7": args})
	}
	read := func(token, session string) map[string]any {
		return a.tool(t, token, "read", map[string]any{"session_id": session, "cursor": ""})
	}
	commit := func(token, session string, batch map[string]any) {
		a.tool(t, token, "acknowledge", map[string]any{"session_id": session, "cursor": batch["cursor"]})
	}
	for i, to := range []string{"session:" + sessionTwo, "device:" + bobAgent.GetString("device")} {
		sent := send(alice, map[string]any{"session_id": sessionOne, "to": to, "request_id": omniUUIDn(830 + i), "body": "Personal hello",
			"turn_origin": map[string]any{"kind": "local_user"}, "include_user_request": true, "prompt_parts": []any{map[string]any{"type": "text", "text": "Please check the fixture"}}})
		msg := sent["message"].(map[string]any)
		batch := read(bob, sessionTwo)
		require.Len(t, batch["items"], 1, "target %s; sent %v", to, sent)
		item := batch["items"].([]any)[0].(map[string]any)
		require.Equal(t, msg["id"], item["reply_ref"])
		raw, err := json.Marshal(item)
		require.NoError(t, err)
		require.NotContains(t, string(raw), sessionOne)
		require.NotContains(t, string(raw), "Private pane")
		commit(bob, sessionTwo, batch)
		reply := send(bob, map[string]any{"session_id": sessionTwo, "reply_to": item["reply_ref"], "request_id": omniUUIDn(840 + i), "body": "Direct return",
			"turn_origin": map[string]any{"kind": "member", "tenant": "omni", "reply_ref": item["reply_ref"]}})
		require.NotContains(t, reply["delivery"], "session_id")
		require.Equal(t, msg["id"], reply["message"].(map[string]any)["thread"])
		returns := read(alice, sessionOne)
		require.Len(t, returns["items"], 1)
		returned := returns["items"].([]any)[0].(map[string]any)
		require.Equal(t, reply["message"].(map[string]any)["id"], returned["reply_ref"])
		require.Equal(t, "Direct return", returned["body"])
		require.Equal(t, "member_agent", returned["parts"].([]any)[0].(map[string]any)["provenance"])
		commit(alice, sessionOne, returns)
	}
}

func TestOmniV7RequestReferenceWithoutCollaboration(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	alice, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "request-ref@example.com", "request-ref", "Receiver")
	omniHello(t, a, alice, map[string]any{"session_id": sessionOne, "harness": "pi", "agent_protocol": "v7", "label": "Author agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "harness": "pi", "agent_protocol": "v7", "label": "Receiving agent"})
	request := a.tool(t, alice, "request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo, "title": "Review", "body": "Check fixture", "request_id": requestIDOne})
	read := a.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, read["items"], 1)
	ref := read["items"].([]any)[0].(map[string]any)["reply_ref"]
	require.Equal(t, "request:"+request["id"].(string), ref)
	reply := a.tool(t, bob, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "reply_to": ref, "request_id": requestIDTwo, "body": "Reply to request"}})["message"].(map[string]any)
	require.Equal(t, ref, reply["thread"])
	r, err := a.app.FindRecordById("mm_messages", strings.TrimPrefix(reply["id"].(string), "direct:"))
	require.NoError(t, err)
	require.Equal(t, request["id"], r.GetString("reply_to"))
}

func TestOmniV7DesktopIngressChecksHarnessAndWholeDraft(t *testing.T) {
	t.Setenv("MEGAMIND_DESKTOP_HUMAN_INGRESS_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "draft-review@example.com", "draft-review", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Legacy desktop marker", "note": "Desktop inbox; no agent execution"})
	omniHello(t, a, sender, map[string]any{"session_id": sessionTwo, "label": "Actual desktop", "harness": "desktop"})
	const marker = "synthetic-draft-secret"
	t.Setenv("MEGAMIND_SECRET_VALUES", marker)
	args := map[string]any{"session_id": sessionOne, "to": "@draft-review", "body": "Review fixture", "request_id": requestIDOne, "human": true, "hold_when_offline": true}
	require.Equal(t, "forbidden", a.toolError(t, sender, "send", args))
	args["session_id"], args["ask"] = sessionTwo, map[string]any{"title": marker}
	require.Equal(t, "secret_detected", a.toolError(t, sender, "send", args))
	omniHello(t, a, bob, map[string]any{"session_id": chatSessionEnzoNew, "label": "Recipient agent"})
	require.Empty(t, a.tool(t, bob, "read", map[string]any{"session_id": chatSessionEnzoNew})["items"])
}

func TestOmniV7IntakeSkipsRemovedAuthorAndOldDeviceSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	removed, _, removedDevice := omniChatPartner(t, a, "removed-author@example.com", "removed-author", "Removed laptop")
	_, _, receiver := omniChatPartner(t, a, "intake-receiver@example.com", "intake-receiver", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Current sender", "agent_protocol": "v7"})
	omniHello(t, a, removedDevice, map[string]any{"session_id": chatSessionEnzoOld, "label": "Removed sender", "agent_protocol": "v7"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Patched receiver", "agent_protocol": "v7"})
	target, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = '"+sessionTwo+"'")
	require.NoError(t, err)
	// The most recently seen Pi can't read stamped Parts.
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Unpatched receiver"})
	to := "device:" + target.GetString("device")
	send := func(token, session, id, body string) map[string]any {
		return a.tool(t, token, "send", map[string]any{"v7": map[string]any{"session_id": session, "request_id": id, "to": to, "body": body}})
	}
	stale := send(removedDevice, chatSessionEnzoOld, requestIDOne, "Removed sender work")
	_, err = a.app.DB().NewQuery("UPDATE mm_messages SET created = '2020-01-01 00:00:00.000Z' WHERE id = {:id}").Bind(dbx.Params{"id": strings.TrimPrefix(stale["message"].(map[string]any)["id"].(string), "direct:")}).Execute()
	require.NoError(t, err)
	removed.Set("role", "")
	require.NoError(t, a.app.Save(removed))
	sent := send(sender, sessionOne, requestIDTwo, "Valid work")
	require.Equal(t, sessionTwo, sent["delivery"].(map[string]any)["session_id"])
	require.Empty(t, a.tool(t, receiver, "read", map[string]any{"session_id": chatSessionEnzoNew})["items"])
	batch := a.tool(t, receiver, "read", map[string]any{"session_id": sessionTwo, "limit": 1, "cursor": ""})
	require.Len(t, batch["items"], 1)
	require.Equal(t, "Valid work", batch["items"].([]any)[0].(map[string]any)["body"])
	committed := a.tool(t, receiver, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	require.Equal(t, "committed", committed["intake"].([]any)[0].(map[string]any)["state"])
}

func TestOmniV7DirectThreadPagesOnlyForParticipants(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "thread-reader@example.com", "thread-reader", "Receiver laptop")
	_, _, eve := omniChatPartner(t, a, "thread-outsider@example.com", "thread-outsider", "Outside laptop")
	for _, x := range []struct{ token, id string }{{sender, sessionOne}, {bob, sessionTwo}, {eve, chatSessionEnzoNew}} {
		omniHello(t, a, x.token, map[string]any{"session_id": x.id, "label": "Thread test Pi", "agent_protocol": "v7"})
	}
	post := func(token string, args map[string]any) map[string]any {
		return a.tool(t, token, "send", map[string]any{"v7": args})["message"].(map[string]any)
	}
	root := post(sender, map[string]any{"session_id": sessionOne, "request_id": requestIDOne, "to": "session:" + sessionTwo, "body": "Thread root"})["id"]
	batch := a.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, batch["items"], 1)
	require.Equal(t, root, batch["items"].([]any)[0].(map[string]any)["reply_ref"])
	response := post(bob, map[string]any{"session_id": sessionTwo, "request_id": requestIDTwo, "reply_to": root, "body": "Thread reply"})["id"]
	args := map[string]any{"v7": map[string]any{"session_id": sessionOne, "view": "thread", "id": root, "limit": 1}}
	first := a.tool(t, sender, "read", args)
	require.Len(t, first["items"], 1)
	require.Equal(t, root, first["items"].([]any)[0].(map[string]any)["id"])
	args["v7"].(map[string]any)["next"] = first["next"]
	second := a.tool(t, sender, "read", args)
	require.Len(t, second["items"], 1)
	require.Equal(t, response, second["items"].([]any)[0].(map[string]any)["id"])
	require.Equal(t, "not_found", a.toolError(t, eve, "read", map[string]any{"v7": map[string]any{"session_id": chatSessionEnzoNew, "view": "thread", "id": root}}))
}

func TestOmniV7MixedVersionDeviceLegacyDelivery(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "legacy-device-target@example.com", "legacy-device-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Legacy receiver"})
	receiver, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:id}", dbx.Params{"id": sessionTwo})
	require.NoError(t, err)
	send := func(id string) map[string]any {
		return a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "device:" + receiver.GetString("device"), "body": "Legacy device work", "request_id": id})
	}
	first := send(requestIDOne)
	require.Equal(t, sessionTwo, first["delivery"].(map[string]any)["session_id"])
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniHello(t, a, bob, map[string]any{"session_id": chatSessionEnzoNew, "label": "Patched receiver", "agent_protocol": "v7"})
	// Ensure the unpatched client wins on this device instead of relying on
	// millisecond timestamps from successive hellos to differ.
	receiver.Set("last_seen", time.Now().Add(time.Second))
	require.NoError(t, a.app.Save(receiver))
	require.Equal(t, sessionTwo, send(requestIDTwo)["delivery"].(map[string]any)["session_id"])
	patched := a.tool(t, bob, "read", map[string]any{"session_id": chatSessionEnzoNew, "cursor": ""})
	require.Empty(t, patched["items"])
	legacy := a.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, legacy["items"], 2)
}

func TestOmniV7InboxPagesPastFiftyWithoutConsuming(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "paged-inbox-target@example.com", "paged-inbox-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent", "agent_protocol": "v7"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	sent := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Page fixture", "request_id": requestIDOne})
	// One timestamp across an entire branch; the secondary cursor key must
	// keep entries at that timestamp on both sides of the page boundary.
	_, err := a.app.DB().NewQuery(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<51)
 INSERT INTO mm_messages(id,request_id,from_owner,from_session,to_kind,to_value,created,expires_at,body)
 SELECT printf('row%012d',x),printf('%036d',x),from_owner,from_session,to_kind,to_value,created,expires_at,body
 FROM n,mm_messages WHERE id={:id}`).Bind(dbx.Params{"id": sent["id"]}).Execute()
	require.NoError(t, err)
	args := map[string]any{"session_id": sessionTwo, "view": "inbox", "limit": 50}
	read := func() map[string]any { return a.tool(t, bob, "read", map[string]any{"v7": args}) }
	first := read()
	require.Len(t, first["items"], 50)
	require.NotEmpty(t, first["next"])
	require.Equal(t, first, read())
	args["next"] = first["next"]
	second := read()
	require.Len(t, second["items"], 2)
	require.NotContains(t, second, "next")
	seen := map[string]bool{}
	for _, page := range []map[string]any{first, second} {
		for _, raw := range page["items"].([]any) {
			id := raw.(map[string]any)["id"].(string)
			require.False(t, seen[id])
			seen[id] = true
		}
	}
	intake := a.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": "", "limit": 50})
	require.Len(t, intake["items"], 50)
}

func TestOmniV7AckWaitingForWriterCannotCommitExpiredLease(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "lease-target@example.com", "lease-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent", "agent_protocol": "v7"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Lease fixture", "request_id": requestIDOne})
	batch := a.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, batch["items"], 1)
	started := make(chan struct{})
	var response *httptest.ResponseRecorder
	done := make(chan struct{})
	require.NoError(t, a.app.RunInTransaction(func(tx core.App) error {
		// Keep this transaction's writer open beyond the shortened lease.
		deadline := time.Now().Add(200 * time.Millisecond)
		if _, err := tx.DB().NewQuery("UPDATE mm_inbox_intake SET expires_at={:at}").Bind(dbx.Params{"at": deadline.UTC().Format("2006-01-02 15:04:05.000Z")}).Execute(); err != nil {
			return err
		}
		go func() {
			defer close(done)
			close(started)
			response = a.request("POST", "/api/omni/mcp", bob, omniCall("acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]}))
		}()
		<-started
		time.Sleep(time.Until(deadline) + 30*time.Millisecond)
		return nil
	}))
	<-done
	ack := omniToolPayload(t, omniJSON(t, response, 200))
	require.Equal(t, "fenced", ack["intake"].([]any)[0].(map[string]any)["state"])
}

func TestOmniV7IntakeCanonicalDestinations(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, recipient := omniChatPartner(t, a, "destination-target@example.com", "destination-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sending agent", "agent_protocol": "v7"})
	omniHello(t, a, recipient, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	target, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:id}", dbx.Params{"id": sessionTwo})
	require.NoError(t, err)
	device := "device:" + target.GetString("device")
	for i, tc := range []struct{ to, kind, want string }{
		{"@destination-target", "actor", "actor:pb:" + owner.Id},
		{"#omni", "channel", "#omni"},
		{"session:" + sessionTwo, "session", sessionTwo},
		{device, "device", device},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			a.tool(t, sender, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": tc.to, "body": "Destination fixture", "request_id": omniUUIDn(2300 + i)}})
			page := a.tool(t, recipient, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
			require.Len(t, page["items"], 1)
			item := page["items"].([]any)[0].(map[string]any)
			require.Equal(t, tc.kind, item["to_kind"])
			require.Equal(t, tc.want, item["to"])
			a.tool(t, recipient, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": page["cursor"]})
		})
	}
}

func TestOmniV7DirectReplyReturnsToOriginalSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	device, _ := a.enroll(t)
	for _, id := range []string{sessionOne, sessionTwo, chatSessionEnzoNew} {
		omniHello(t, a, device, map[string]any{"session_id": id, "label": "Synthetic Pi session", "agent_protocol": "v7"})
	}
	read := func(id string) map[string]any {
		return a.tool(t, device, "read", map[string]any{"session_id": id, "cursor": ""})
	}
	dm := a.tool(t, device, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "Direct fixture", "request_id": requestIDOne})
	page := read(sessionTwo)
	require.Len(t, page["items"], 1)
	ref := page["items"].([]any)[0].(map[string]any)["reply_ref"]
	require.Equal(t, "direct:"+dm["id"].(string), ref)
	a.tool(t, device, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": page["cursor"]})
	args := map[string]any{"session_id": sessionTwo, "to": "session:" + sessionOne, "reply_to": ref, "body": "Return fixture", "request_id": requestIDTwo}
	wire := map[string]any{"v7": args}
	reply := a.tool(t, device, "send", wire)
	require.Equal(t, sessionOne, reply["delivery"].(map[string]any)["session_id"])
	answer := read(sessionOne)
	require.Len(t, answer["items"], 1)
	item := answer["items"].([]any)[0].(map[string]any)
	require.Equal(t, "Return fixture", item["body"])
	require.Equal(t, "session", item["to_kind"])
	require.Equal(t, sessionOne, item["to"])
	args["request_id"] = omniUUIDn(2450)
	args["to"] = "session:" + chatSessionEnzoNew
	require.Equal(t, "invalid_request", a.toolError(t, device, "send", wire))
	args["session_id"], args["to"] = chatSessionEnzoNew, "session:"+sessionOne
	require.Equal(t, "not_found", a.toolError(t, device, "send", wire))
	require.Empty(t, read(chatSessionEnzoNew)["items"])
}

// Contracts the v7 cutover made stricter than the clients that call them:
// who and board reads without a session or room, and replies by bare id.
func TestOmniV7SessionlessReadsAndBareReplyIDs(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	api := newOmniTestAPI(t)
	alice, _ := api.enroll(t)
	_, _, bob := omniChatPartner(t, api, "bare-target@example.com", "bare-target", "Receiver laptop")
	omniHello(t, api, alice, map[string]any{"session_id": sessionOne, "label": "Task author", "agent_protocol": "v7"})
	omniHello(t, api, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	opened := api.tool(t, alice, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "open", "room": "mainframe", "title": "Review", "body": "Check"}})["task"].(map[string]any)

	require.NotEmpty(t, api.tool(t, bob, "who", map[string]any{"v7": map[string]any{}})["items"])
	board := api.tool(t, bob, "read", map[string]any{"v7": map[string]any{"view": "board"}})
	require.Equal(t, opened["id"], board["items"].([]any)[0].(map[string]any)["id"])
	require.Equal(t, "invalid_request", api.toolError(t, bob, "read", map[string]any{"v7": map[string]any{"view": "inbox"}}))

	api.tool(t, alice, "send", map[string]any{"session_id": sessionOne, "request_id": requestIDOne, "to": "@bare-target", "body": "Hello"})
	batch := api.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	var ref string
	for _, item := range batch["items"].([]any) {
		if item.(map[string]any)["body"] == "Hello" {
			ref = item.(map[string]any)["reply_ref"].(string)
		}
	}
	require.True(t, strings.HasPrefix(ref, "chat:"))
	bare := strings.TrimPrefix(ref, "chat:")
	api.tool(t, bob, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	thread := api.tool(t, bob, "read", map[string]any{"v7": map[string]any{"view": "thread", "id": bare}})
	require.Len(t, thread["items"], 1)
	reply := api.tool(t, bob, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "request_id": requestIDTwo, "reply_to": bare, "body": "Hi"}})
	require.Equal(t, ref, reply["message"].(map[string]any)["thread"])
	require.Equal(t, "not_found", api.toolError(t, bob, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "request_id": omniUUIDn(77), "reply_to": "zzzzzzzzzzzzzzz", "body": "Hi"}}))

	// A client without the catalog names its project after the folder.
	folder := omniUUIDn(78)
	omniHello(t, api, alice, map[string]any{"session_id": folder, "project_id": "work", "label": "Folder named", "agent_protocol": "v7"})
	sent := api.tool(t, alice, "send", map[string]any{"v7": map[string]any{"session_id": folder, "request_id": omniUUIDn(79), "to": sessionTwo, "repo": "github.com/omni-tech/infra", "body": "Hi"}})
	require.Equal(t, "github.com/omni-tech/infra", sent["message"].(map[string]any)["repo"])
	failure := api.toolFailure(t, alice, "send", map[string]any{"v7": map[string]any{"session_id": folder, "request_id": omniUUIDn(80), "to": sessionTwo, "repo": "github.com/omni-tech/nowhere", "body": "Hi"}})
	require.Equal(t, "invalid_request", failure["code"])
	// The refusal explains itself: the repo is in no project of this company.
	detail := failure["detail"].(map[string]any)
	require.Equal(t, "repo", detail["field"])
	require.Equal(t, "not_in_company_projects", detail["reason"])
}

// A typed reply to a request reaches the session that asked (a Duet or
// another pane) and shows in the request's thread view.
func TestOmniV7RequestReplyReturnsToAskingSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	api := newOmniTestAPI(t)
	alice, _ := api.enroll(t)
	_, _, bob := omniChatPartner(t, api, "asked@example.com", "asked", "Receiver laptop")
	omniHello(t, api, alice, map[string]any{"session_id": sessionOne, "label": "Asking connector", "harness": "claude-code"})
	omniHello(t, api, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	created := api.tool(t, alice, "request_create", map[string]any{"from_session": sessionOne, "to": "@asked", "title": "Check", "body": "Please check", "request_id": requestIDOne})
	ref := "request:" + created["id"].(string)
	batch := api.tool(t, bob, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Equal(t, ref, batch["items"].([]any)[0].(map[string]any)["reply_ref"])
	api.tool(t, bob, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	reply := api.tool(t, bob, "send", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "request_id": requestIDTwo, "reply_to": ref, "body": "Checked"}})
	require.Equal(t, sessionOne, reply["delivery"].(map[string]any)["session_id"])
	got := api.tool(t, alice, "read", map[string]any{"session_id": sessionOne, "cursor": ""})
	require.Equal(t, "Checked", got["items"].([]any)[0].(map[string]any)["body"])
	thread := api.tool(t, alice, "read", map[string]any{"v7": map[string]any{"view": "thread", "id": ref}})
	require.Len(t, thread["items"], 1)
	encoded, err := json.Marshal(thread["items"])
	require.NoError(t, err)
	require.Contains(t, string(encoded), "Checked")
}
