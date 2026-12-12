//go:build testing

package megamind_test

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniCommsHeldNotificationAndHandling(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, recipient := omniChatPartner(t, a, "target@example.com", "target", "Recipient device")
	hello := func(token, id, project, harness string) map[string]any {
		return a.tool(t, token, "hello", map[string]any{"session_id": id, "project_id": project, "label": harness + " session", "harness": harness, "inbox_pin": false, "last_input_at": "2025-01-01T00:00:00Z", "paths": []any{}})
	}
	require.Contains(t, hello(sender, sessionOne, "one", "pi")["features"], "held_delivery")
	hello(recipient, chatSessionEnzoDesktop, "desktop", "desktop")
	args := map[string]any{"session_id": sessionOne, "to": "@target", "request_id": requestIDOne, "body": "pending"}
	require.Equal(t, "no_active_session", a.toolError(t, sender, "send", args))
	args["hold_when_offline"] = true
	sent := a.tool(t, sender, "send", args)
	require.Equal(t, map[string]any{"state": "held"}, sent["delivery"])
	inbox := func(id string) map[string]any {
		return a.tool(t, recipient, "inbox", map[string]any{"session_id": id, "desktop_ack_notifies": id == chatSessionEnzoDesktop})
	}
	ack := func(id string, batch map[string]any) {
		a.tool(t, recipient, "acknowledge", map[string]any{"session_id": id, "cursor": batch["cursor"]})
	}
	desktop := inbox(chatSessionEnzoDesktop)
	offered := desktop["items"].([]any)
	require.Len(t, offered, 1)
	wake := offered[0].(map[string]any)["id"].(string)
	ack(chatSessionEnzoDesktop, desktop)
	record, err := a.app.FindRecordById("mm_chat_wakes", wake)
	require.NoError(t, err)
	require.False(t, record.GetDateTime("notified_at").IsZero())
	require.True(t, record.GetDateTime("acked_at").IsZero())
	require.True(t, record.GetDateTime("handled_at").IsZero())
	hello(recipient, sessionTwo, "different", "pi")
	pi := inbox(sessionTwo)
	require.Len(t, pi["items"], 1)
	ack(sessionTwo, pi)
	require.Empty(t, inbox(sessionTwo)["items"])
	cleared := inbox(chatSessionEnzoDesktop)["items"].([]any)
	require.Len(t, cleared, 1)
	require.Equal(t, sessionTwo, cleared[0].(map[string]any)["handled_by_session"])
	require.NotEmpty(t, cleared[0].(map[string]any)["handled_at"])
	require.Equal(t, true, cleared[0].(map[string]any)["handled"])
	ack(chatSessionEnzoDesktop, map[string]any{"cursor": inbox(chatSessionEnzoDesktop)["cursor"]})
	require.Empty(t, inbox(chatSessionEnzoDesktop)["items"])
}

func TestOmniCommsDirectAttachmentAccessAndRuneLimit(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, receiverBrowser, receiver := omniChatPartner(t, a, "target@example.com", "target", "Receiver device")
	_, _, third := omniChatPartner(t, a, "third@example.com", "third", "Third device")
	hello := omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	require.Contains(t, hello["features"], "session_attachments")
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Receiver session"})
	send := func(to, name string, request bool, status int) map[string]any {
		args := map[string]any{"session_id": sessionOne, "to": to, "body": "file", "request_id": omniUUIDn(701 + status)}
		if request {
			args["ask"] = map[string]any{"title": "Review"}
			args["request_id"] = omniUUIDn(702 + status)
		}
		raw, err := json.Marshal(args)
		require.NoError(t, err)
		return omniJSON(t, a.multipart(t, "/api/omni/send", sender, map[string]string{"args": string(raw)}, []omniUploadFile{{"attachments", name, "text/plain", []byte("file bytes")}}), status)
	}
	name := strings.Repeat("界", 196) + ".txt"
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = '"+sessionTwo+"'")
	require.NoError(t, err)
	for _, tc := range []struct {
		to, path string
		ask      bool
	}{{sessionTwo, "messages", false}, {"device:" + agent.GetString("device"), "requests", true}} {
		result := send(tc.to, name, tc.ask, 200)
		path := "/api/omni/" + tc.path + "/" + result["id"].(string) + "/attachments/" + url.PathEscape(name)
		for _, token := range []string{sender, receiver, receiverBrowser} {
			response := a.request("GET", path, token, nil)
			require.Equal(t, 200, response.Code, response.Body.String())
			require.Equal(t, "file bytes", response.Body.String())
		}
		omniJSON(t, a.request("GET", path, third, nil), 403)
	}
	read := a.tool(t, receiver, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})["items"].([]any)
	require.Len(t, read, 2)
	for _, item := range read {
		require.Equal(t, name, item.(map[string]any)["attachments"].([]any)[0].(map[string]any)["name"])
	}
	send(sessionTwo, "界"+name, false, 400)
}

func TestOmniCommsInboxRequiresReportedCapability(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "target@example.com", "target", "Recipient device")
	require.Contains(t, omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session", "agent_protocol": "v7"})["features"], "inbox_eligible_only")
	presence := func(id string, extra map[string]any) {
		args := map[string]any{"session_id": id, "label": "Recipient session"}
		for key, value := range extra {
			args[key] = value
		}
		omniHello(t, a, receiver, args)
	}
	presence(chatSessionEnzoOld, map[string]any{"inbox_pin": true})
	presence(chatSessionEnzoDesktop, map[string]any{"harness": "desktop", "inbox_pin": true})
	sent := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@target", "body": "Inbox election", "hold_when_offline": true, "request_id": omniUUIDn(401)})
	// Without an eligible session the old pinned Pi still receives the item.
	require.Equal(t, "queued", sent["delivery"].(map[string]any)["state"])
	require.Equal(t, chatSessionEnzoOld, sent["delivery"].(map[string]any)["session_id"])
	desktopBatch := func() map[string]any {
		return a.tool(t, receiver, "inbox", map[string]any{"session_id": chatSessionEnzoDesktop, "desktop_ack_notifies": true})
	}
	desktop := func() []any { return desktopBatch()["items"].([]any) }
	pending := desktopBatch()
	offer := pending["items"].([]any)
	require.Len(t, offer, 1)
	item := offer[0].(map[string]any)
	id := item["id"]
	require.Equal(t, "chat:"+sent["id"].(string), item["reply_ref"])
	// Simulate a wake from before recipient was persisted, with a historical session.
	_, err := a.app.DB().NewQuery("UPDATE mm_chat_wakes SET recipient = '', explicit = false, session = {:session} WHERE id = {:id}").Bind(dbx.Params{"session": chatSessionEnzoOld, "id": id}).Execute()
	require.NoError(t, err)
	presence(chatSessionEnzoNew, map[string]any{"agent_protocol": "v7"})
	read := func(session string) map[string]any {
		return a.tool(t, receiver, "read", map[string]any{"session_id": session, "cursor": ""})
	}
	ack := func(session string, batch map[string]any) map[string]any {
		return a.tool(t, receiver, "acknowledge", map[string]any{"session_id": session, "cursor": batch["cursor"]})
	}
	idAck := func() {
		a.tool(t, receiver, "acknowledge", map[string]any{"session_id": chatSessionEnzoDesktop, "ids": []any{id}})
	}
	first := read(chatSessionEnzoNew)
	require.Len(t, first["items"], 1)
	require.Equal(t, id, first["items"].([]any)[0].(map[string]any)["id"])
	idAck()
	require.Empty(t, desktop())
	presence(chatSessionEnzoOld, map[string]any{"agent_protocol": "v7", "inbox_pin": true})
	second := read(chatSessionEnzoOld)
	require.Len(t, second["items"], 1)
	require.NotEqual(t, first["cursor"], second["cursor"])
	require.Equal(t, "fenced", ack(chatSessionEnzoNew, first)["intake"].([]any)[0].(map[string]any)["state"])
	committed := ack(chatSessionEnzoOld, second)
	require.Equal(t, "committed", committed["intake"].([]any)[0].(map[string]any)["state"])
	require.Equal(t, committed, ack(chatSessionEnzoOld, second))
	require.Empty(t, read(chatSessionEnzoOld)["items"])
	cleared := desktop()
	require.Len(t, cleared, 1)
	require.Equal(t, id, cleared[0].(map[string]any)["id"])
	require.NotEmpty(t, item["offer_id"])
	require.NotEqual(t, item["offer_id"], cleared[0].(map[string]any)["offer_id"])
	require.Equal(t, true, cleared[0].(map[string]any)["handled"])
	ack(chatSessionEnzoDesktop, pending) // A pending cursor can't clear a handled offer.
	require.Len(t, desktop(), 1)
	idAck()
	require.Empty(t, desktop())
}

func TestOmniCommsFutureInputDoesNotKeepInbox(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "target@example.com", "target", "Recipient device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	report := func(session string, at time.Time) {
		omniHello(t, a, receiver, map[string]any{"session_id": session, "label": "Recipient session", "last_input_at": at.Format(time.RFC3339Nano)})
	}
	winner := func(i int) any {
		return a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@target", "body": "Inbox election", "request_id": omniUUIDn(i)})["delivery"].(map[string]any)["session_id"]
	}
	future := time.Now().Add(48 * time.Hour)
	report(chatSessionEnzoOld, future)
	report(chatSessionEnzoNew, time.Now().Add(time.Minute))
	find := func(session string) *core.Record {
		t.Helper()
		r, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
		require.NoError(t, err)
		return r
	}
	for _, session := range []string{chatSessionEnzoOld, chatSessionEnzoNew} {
		r := find(session)
		require.Equal(t, r.GetDateTime("last_seen"), r.GetDateTime("last_input_at"), "future input is clamped on save")
	}
	realInput := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	valid := find(chatSessionEnzoNew)
	valid.Set("last_input_at", realInput)
	require.NoError(t, a.app.Save(valid))
	// Simulate a far-future value accepted by a previous server.
	poisoned := find(chatSessionEnzoOld)
	poisoned.Set("last_input_at", future)
	require.NoError(t, a.app.Save(poisoned))
	require.Equal(t, chatSessionEnzoNew, winner(1), "far-future stored input must not win before repair")

	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoOld, "label": "Recipient session", "last_input_at": nil})
	require.True(t, find(chatSessionEnzoOld).GetDateTime("last_input_at").IsZero(), "heartbeat without input clears the invalid timestamp")
	require.Equal(t, chatSessionEnzoNew, winner(2), "real input outranks the repaired session's heartbeat")
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Recipient session", "last_input_at": nil})
	require.True(t, realInput.Equal(find(chatSessionEnzoNew).GetDateTime("last_input_at").Time()), "heartbeat preserves valid input")
}

func TestOmniCommsInboxPinsAndDigest(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "target@example.com", "target", "Recipient device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	presence := func(id, project, at string, pin, idle bool) {
		a.tool(t, receiver, "hello", map[string]any{"session_id": id, "project_id": project, "harness": "pi", "label": project + " session", "last_input_at": at, "inbox_pin": pin, "idle": idle})
	}
	presence(chatSessionEnzoOld, "older", "2026-11-29T00:00:00Z", false, true)
	presence(chatSessionEnzoNew, "newer", "2026-11-28T00:00:00Z", false, false)
	post := func(to, body string, i int) map[string]any {
		return a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": to, "body": body, "request_id": omniUUIDn(i)})
	}
	require.Equal(t, map[string]any{"state": "live", "session_id": chatSessionEnzoOld, "session_label": "older session"}, post("@target", "DM", 1)["delivery"])
	presence(chatSessionEnzoNew, "newer", "2026-11-28T00:00:00Z", true, false)
	require.Equal(t, map[string]any{"state": "queued", "session_id": chatSessionEnzoNew, "session_label": "newer session"}, post("#omni", "@target mention", 2)["delivery"])
	time.Sleep(2 * time.Millisecond) // PocketBase date precision is milliseconds.
	presence(chatSessionEnzoOld, "older", "2026-11-29T00:00:00Z", true, true)
	digest := post("#omni", "plain digest", 3)
	require.Equal(t, chatSessionEnzoOld, digest["delivery"].(map[string]any)["session_id"])
	ask := a.tool(t, sender, "request_create", map[string]any{"from_session": sessionOne, "to": "@target", "title": "Queue", "body": "ask", "request_id": omniUUIDn(4), "project_id": "unscoped"}) // no project: the pin decides
	require.Equal(t, chatSessionEnzoOld, ask["delivery"].(map[string]any)["session_id"])
	items := a.tool(t, receiver, "read", map[string]any{"session_id": chatSessionEnzoOld, "cursor": "", "kinds": []string{"channel"}})["items"].([]any)
	require.Len(t, items, 4)
	for _, raw := range items {
		item := raw.(map[string]any)
		if item["id"] == digest["id"] {
			require.Equal(t, "channel", item["kind"])
			require.Equal(t, false, item["explicit"])
		} else {
			require.Equal(t, true, item["explicit"])
		}
	}
	require.Empty(t, a.tool(t, sender, "inbox", map[string]any{"session_id": sessionOne})["items"])
}

func TestOmniCommsDesktopAckPagesIndependentlyOfPi(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	partner, _, receiver := omniChatPartner(t, a, "target@example.com", "target", "Receiver device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoDesktop, "label": "Desktop session", "harness": "desktop"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Receiver session", "inbox_pin": false})
	send := func(i int, project string) map[string]any {
		return a.tool(t, sender, "request_create", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + partner.Id, "project_id": project, "title": "Review pending", "body": "still pending for Pi", "request_id": omniUUIDn(i)})
	}
	for i := 1; i <= 50; i++ {
		a.tool(t, sender, "send_message", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + partner.Id, "body": "Older message", "request_id": omniUUIDn(i)})
	}
	// Keep the page boundary and request ordering distinct at SQLite’s millisecond precision.
	time.Sleep(2 * time.Millisecond)
	firstRequest := send(51, "mainframe")
	time.Sleep(2 * time.Millisecond)
	secondRequest := send(52, "mainframe")
	get := func(session string, opt bool, limit int) []any {
		args := map[string]any{"session_id": session, "limit": limit}
		if opt {
			args["desktop_ack_notifies"] = true
		}
		return a.tool(t, receiver, "inbox", args)["items"].([]any)
	}
	first := get(chatSessionEnzoDesktop, false, 1)
	require.Len(t, first, 1)
	ids := []any{}
	for _, raw := range first {
		item := raw.(map[string]any)
		if item["kind"] == "message" || item["kind"] == "chat" {
			continue
		} // app 2.0.103
		ids = append(ids, item["id"])
	}
	require.Equal(t, []any{firstRequest["id"]}, ids)
	ack := func(ids []any) {
		require.Equal(t, ids, a.tool(t, receiver, "acknowledge", map[string]any{"session_id": chatSessionEnzoDesktop, "ids": ids})["acknowledged"])
	}
	ack(ids)
	next := get(chatSessionEnzoDesktop, false, 50)
	require.Len(t, next, 1)
	require.Equal(t, secondRequest["id"], next[0].(map[string]any)["id"])
	r, err := a.app.FindRecordById("mm_requests", ids[0].(string))
	require.NoError(t, err)
	require.True(t, r.GetDateTime("acked_at").IsZero())
	require.False(t, r.GetDateTime("notified_at").IsZero())
	full := get(chatSessionEnzoDesktop, true, 50)
	require.Len(t, full, 50)
	require.Equal(t, "message", full[0].(map[string]any)["kind"])
	pi := a.tool(t, receiver, "inbox", map[string]any{"session_id": sessionTwo, "limit": 50})
	a.tool(t, receiver, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": pi["cursor"]})
	remaining := get(sessionTwo, false, 50)
	require.Len(t, remaining, 2)
	require.Equal(t, firstRequest["id"], remaining[0].(map[string]any)["id"], "the legacy desktop ack must not consume the Pi copy")
	// A request explicitly addressed to the desktop itself still consumes.
	own := a.tool(t, sender, "request_create", map[string]any{"from_session": sessionOne, "to": chatSessionEnzoDesktop, "title": "Desktop request", "body": "Only for this session", "request_id": omniUUIDn(53)})
	ack([]any{own["id"]})
	direct, err := a.app.FindRecordById("mm_requests", own["id"].(string))
	require.NoError(t, err)
	require.False(t, direct.GetDateTime("acked_at").IsZero())
	require.True(t, direct.GetDateTime("notified_at").IsZero())

}

func TestOmniCommsDigestCoalescesWithoutWakingOfflineActors(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, recipient := omniChatPartner(t, a, "target@example.com", "target", "Recipient device")
	_, _, offline := omniChatPartner(t, a, "offline@example.com", "offline", "Offline device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, recipient, map[string]any{"session_id": sessionTwo, "label": "Recipient session", "inbox_pin": false})
	stream := omniOpenEventStream(t, a, recipient, 6*time.Second)
	next := func() map[string]any {
		for {
			line, err := stream.ReadString('\n')
			require.NoError(t, err)
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var event map[string]any
				require.NoError(t, json.Unmarshal([]byte(data), &event))
				return event
			}
		}
	}
	post := func(id int, body string) map[string]any {
		return a.tool(t, sender, "chat_post", map[string]any{"session_id": sessionOne, "to": "omni", "body": body, "request_id": omniUUIDn(id)})
	}
	first := post(1, "first digest")
	require.Len(t, first["woken"], 1)
	require.Equal(t, "chat", next()["kind"])
	inbox := func(cursor string) map[string]any {
		return a.tool(t, recipient, "read", map[string]any{"session_id": sessionTwo, "cursor": cursor, "kinds": []string{"channel"}})
	}
	old := inbox("")
	legacy := func() []any {
		return a.tool(t, recipient, "inbox", map[string]any{"session_id": sessionTwo})["items"].([]any)
	}
	previous := legacy()[0].(map[string]any)["id"]
	second := post(2, "second digest")
	require.Len(t, second["woken"], 1)
	require.Equal(t, first["woken"], post(1, "retry original digest")["woken"])
	replacement := legacy()[0].(map[string]any)["id"]
	require.NotEqual(t, previous, replacement)
	ack := a.tool(t, recipient, "acknowledge", map[string]any{"session_id": sessionTwo, "ids": []any{previous}})
	require.Equal(t, []any{previous}, ack["unknown"])
	require.Empty(t, ack["acknowledged"])
	read := inbox(old["cursor"].(string))
	require.Len(t, read["items"], 1, "an old receipt must not consume an updated digest")
	require.Equal(t, second["message_id"], read["items"].([]any)[0].(map[string]any)["id"])
	post(3, "@target explicit mention")
	// The next event must be the mention, not a second digest within five seconds.
	latest := next()
	batch := a.tool(t, recipient, "inbox", map[string]any{"session_id": sessionTwo})["items"].([]any)
	require.Len(t, batch, 2)
	for _, raw := range batch {
		item := raw.(map[string]any)
		if item["explicit"] == true {
			require.Equal(t, item["id"], latest["id"])
		}
	}
	omniHello(t, a, offline, map[string]any{"session_id": chatSessionEnzoNew, "label": "Newly online session"})
	require.Empty(t, a.tool(t, offline, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"])
}

func TestOmniCommsDigestReplacementsLeaveOneWakePerSession(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, first := omniChatPartner(t, a, "first@example.com", "first", "First recipient device")
	_, _, second := omniChatPartner(t, a, "second@example.com", "second", "Second recipient device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, first, map[string]any{"session_id": sessionTwo, "label": "First recipient session", "inbox_pin": false})
	omniHello(t, a, second, map[string]any{"session_id": chatSessionEnzoNew, "label": "Second recipient session", "inbox_pin": false})

	const posts = 8
	for i := 1; i <= posts; i++ {
		posted := a.tool(t, sender, "chat_post", map[string]any{"session_id": sessionOne, "to": "omni", "body": "Channel update", "request_id": omniUUIDn(i)})
		require.Len(t, posted["woken"], 2)
	}
	for _, session := range []string{sessionTwo, chatSessionEnzoNew} {
		// Count superseded rows too: inbox length alone would miss retention.
		count, err := a.app.CountRecords("mm_chat_wakes", dbx.HashExp{"session": session})
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
	}
}

func TestOmniCommsReplyBeforeAckStillClearsDesktop(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, recipient := omniChatPartner(t, a, "target@example.com", "target", "Recipient device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, recipient, map[string]any{"session_id": sessionTwo, "label": "Recipient session", "inbox_pin": false})
	omniHello(t, a, recipient, map[string]any{"session_id": chatSessionEnzoDesktop, "label": "Desktop session", "harness": "desktop"})
	id := a.tool(t, sender, "request_create", map[string]any{"from_session": sessionOne, "to": "@target", "title": "Review", "body": "Please review", "request_id": requestIDOne})["id"]
	args := map[string]any{"session_id": chatSessionEnzoDesktop, "desktop_ack_notifies": true}
	batch := a.tool(t, recipient, "inbox", args)
	a.tool(t, recipient, "acknowledge", map[string]any{"session_id": chatSessionEnzoDesktop, "cursor": batch["cursor"]})
	pi := a.tool(t, recipient, "inbox", map[string]any{"session_id": sessionTwo})
	a.tool(t, recipient, "reply", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
	handled := a.tool(t, recipient, "inbox", args)["items"].([]any)
	require.Len(t, handled, 1)
	require.Equal(t, true, handled[0].(map[string]any)["handled"])
	require.Equal(t, sessionTwo, handled[0].(map[string]any)["handled_by_session"])
	a.tool(t, recipient, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": pi["cursor"]})
	r, err := a.app.FindRecordById("mm_requests", id.(string))
	require.NoError(t, err)
	require.Equal(t, "accepted", r.GetString("status"))
	require.Equal(t, sessionTwo, r.GetString("inbox_handled_by_session"))
}

func TestOmniCommsLegacySecretIngress(t *testing.T) {
	a := newOmniTestAPI(t)
	alice, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "secret-target@example.com", "secret-target", "Receiver")
	omniHello(t, a, alice, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent"})
	const marker = "synthetic-sensitive-fixture-value"
	t.Setenv("MEGAMIND_SECRET_VALUES", marker)
	require.Equal(t, "secret_detected", a.toolError(t, alice, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "request_id": requestIDOne, "body": marker}))
	require.Equal(t, "secret_detected", a.toolError(t, alice, "request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo, "request_id": requestIDOne, "title": marker, "body": "Fixture"}))
	require.Equal(t, "secret_detected", a.toolError(t, alice, "chat_post", map[string]any{"session_id": sessionOne, "to": "omni", "request_id": requestIDOne, "body": marker}))
	require.Equal(t, "secret_detected", a.toolError(t, alice, "hello", map[string]any{"session_id": sessionOne, "harness": "pi", "project_id": "mainframe", "label": marker}))
	args, err := json.Marshal(map[string]any{"session_id": sessionOne, "to": sessionTwo, "request_id": requestIDOne, "body": "Fixture"})
	require.NoError(t, err)
	resp := a.multipart(t, "/api/omni/send", alice, map[string]string{"args": string(args)}, []omniUploadFile{{"attachments", "fixture.txt", "text/plain", []byte(marker)}})
	require.NotContains(t, resp.Body.String(), marker)
	require.Equal(t, "secret_detected", omniJSON(t, resp, 400)["error"].(map[string]any)["code"])
	require.Empty(t, a.tool(t, bob, "read", map[string]any{"session_id": sessionTwo})["items"])
}

func TestOmniCommsFullWakeQueueRollsBackActionablePost(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "queue-receiver@example.com", "queue-receiver", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent"})
	seed := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@queue-receiver", "body": "Existing wake", "request_id": requestIDOne})
	_, err := a.app.DB().NewQuery(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 99)
 INSERT INTO mm_chat_wakes(id,message,session,device,recipient,explicit,created)
 SELECT printf('wake%011d',x),w.message,w.session,w.device,w.recipient,w.explicit,w.created FROM n,mm_chat_wakes w WHERE w.message={:message}`).Bind(dbx.Params{"message": seed["id"]}).Execute()
	require.NoError(t, err)
	// The aggregate person inbox cap rejects new DMs in legacy mode too.
	require.Equal(t, "rate_limited", a.toolError(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@queue-receiver", "body": "Legacy cap", "request_id": omniUUIDn(549)}))
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni", "body": "@queue-receiver Legacy browser cap"}), 200)
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	for i, to := range []string{"@queue-receiver", "#omni"} {
		args := map[string]any{"session_id": sessionOne, "to": to, "body": "@queue-receiver actionable", "request_id": omniUUIDn(550 + i)}
		require.Equal(t, "rate_limited", a.toolError(t, sender, "send", args))
		rows, err := a.app.CountRecords("mm_chat_messages", dbx.HashExp{"request_id": args["request_id"]})
		require.NoError(t, err)
		require.Zero(t, rows)
	}
	_, err = a.app.DB().NewQuery("DELETE FROM mm_chat_wakes WHERE id = 'wake00000000001'").Execute()
	require.NoError(t, err)
	sent := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@queue-receiver", "body": "@queue-receiver actionable", "request_id": omniUUIDn(550)})
	require.NotEqual(t, "held", sent["delivery"].(map[string]any)["state"])
}

func TestOmniCommsExplicitInactiveChatAfterCutover(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "inactive-target@example.com", "inactive-target", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Explicit target"})
	target, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:id}", dbx.Params{"id": sessionTwo})
	require.NoError(t, err)
	target.Set("closed", true)
	require.NoError(t, a.app.Save(target))
	args := map[string]any{"session_id": sessionOne, "to": "@inactive-target", "to_session": sessionTwo, "body": "Fixture", "request_id": requestIDOne}
	require.Equal(t, "held", a.tool(t, sender, "send", args)["delivery"].(map[string]any)["state"])
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniHello(t, a, bob, map[string]any{"session_id": chatSessionEnzoNew, "label": "Eligible alternative", "agent_protocol": "v7"})
	for i, closed := range []bool{true, false} {
		target.Set("closed", closed)
		seen := time.Now()
		if !closed {
			seen = seen.Add(-2 * time.Hour)
		}
		target.Set("last_seen", seen)
		require.NoError(t, a.app.Save(target))
		args["request_id"] = omniUUIDn(760 + i)
		require.Equal(t, "no_active_session", a.toolError(t, sender, "send", args))
		n, err := a.app.CountRecords("mm_chat_messages", dbx.HashExp{"request_id": args["request_id"]})
		require.NoError(t, err)
		require.Zero(t, n)
	}
}

func TestOmniCommsLegacyInboxWireParity(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, recipient := omniChatPartner(t, a, "wire-target@example.com", "wire-target", "Receiver laptop")
	author := omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, recipient, map[string]any{"session_id": sessionTwo, "label": "Receiving Pi", "inbox_pin": true})
	omniHello(t, a, recipient, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Released desktop"})
	target, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:id}", dbx.Params{"id": sessionTwo})
	require.NoError(t, err)
	deviceAddress := "device:" + target.GetString("device")
	// Compare encoded legacy fields exactly. Keep old fields even when also
	// present in the routing projection (raw requests already had to_kind).
	parity := func(want, got map[string]any, additive ...string) {
		t.Helper()
		for _, k := range additive {
			if _, old := want[k]; !old {
				delete(got, k)
			}
		}
		expected, err := json.Marshal(want)
		require.NoError(t, err)
		actual, err := json.Marshal(got)
		require.NoError(t, err)
		require.Equal(t, string(expected), string(actual))
	}
	index := func(batch map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, raw := range batch["items"].([]any) {
			item := raw.(map[string]any)
			out[item["id"].(string)] = item
		}
		return out
	}
	addresses := []string{"@wire-target", sessionTwo, deviceAddress}
	kinds := []string{"actor", "session", "device"}
	requests := make([]map[string]any, 0, len(addresses))
	for i, to := range addresses {
		requests = append(requests, a.tool(t, sender, "request_create", map[string]any{"from_session": sessionOne, "to": to, "body": "Review fixture", "title": "Review", "request_id": omniUUIDn(780 + i)}))
	}
	chatIDs := make([]string, 0, 2)
	for i, to := range []string{"@wire-target", "#omni"} {
		chat := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": to, "body": "@wire-target Chat fixture", "request_id": omniUUIDn(790 + i)})
		chatIDs = append(chatIDs, chat["id"].(string))
	}
	// A 2.0.104 notifier uses the raw inbox. The pane injector also reads the
	// raw inbox, but with the pane UUID: elected actor and matching session
	// items pass, whereas device items are never injected.
	desktop := index(a.tool(t, recipient, "inbox", map[string]any{"session_id": chatSessionEnzoDesktop, "desktop_ack_notifies": true}))
	pane := index(a.tool(t, recipient, "inbox", map[string]any{"session_id": sessionTwo}))
	read := index(a.tool(t, recipient, "read", map[string]any{"session_id": sessionTwo, "cursor": ""}))
	for i, created := range requests {
		id := created["id"].(string)
		wantRequest := make(map[string]any, len(created))
		for k, v := range created {
			if k != "delivery" && k != "replayed" {
				wantRequest[k] = v
			}
		}
		wantRequest["kind"] = "request"
		if i == 0 {
			wantRequest["explicit"] = true
		}
		wantTo := []string{"actor:pb:" + owner.Id, sessionTwo, deviceAddress}[i]
		routed := "direct"
		if i == 0 {
			routed = "elected"
		}
		require.Equal(t, wantTo, pane[id]["to"])
		require.Equal(t, kinds[i], pane[id]["to_kind"])
		require.Equal(t, routed, pane[id]["routed"])
		require.NotContains(t, pane[id], "to_session")
		parity(wantRequest, pane[id], "project", "routed", "reply_ref")
		if i != 1 {
			parity(wantRequest, desktop[id], "project", "routed", "reply_ref")
		} else {
			require.NotContains(t, desktop, id)
		}
		from := map[string]any{"kind": "agent", "session_id": sessionOne, "label": "Sender agent", "handle": author["you"].(map[string]any)["handle"]}
		wantRead := map[string]any{"id": id, "kind": "ask", "to": sessionTwo, "from": from, "body": "Review fixture", "created_at": created["created_at"], "from_owner_id": created["from_owner_id"], "from_via": "device", "ask": map[string]any{"title": "Review", "status": "sent"}, "expires_at": created["expires_at"]}
		if i == 0 {
			wantRead["explicit"] = true
		}
		parity(wantRead, read[id], "project", "routed", "to_kind", "reply_ref", "author_kind", "author_label", "author_name", "author_session", "company", "project_id", "reply_awaited", "title")
	}
	for i, id := range chatIDs {
		var wake map[string]any
		for _, item := range pane {
			if item["message_id"] == id {
				wake = item
				break
			}
		}
		require.NotNil(t, wake)
		from := map[string]any{"kind": "agent", "session_id": sessionOne, "label": "Sender agent", "handle": author["you"].(map[string]any)["handle"], "project_id": "mainframe"}
		want := map[string]any{"id": id, "kind": "message", "body": "@wire-target Chat fixture", "to": []string{sessionTwo, "#omni"}[i], "from": from,
			"created_at": wake["created_at"], "attachments": []any{}, "body_placeholder": false, "explicit": true, "from_owner_id": requests[0]["from_owner_id"], "from_via": "device"}
		parity(want, read[id], "project", "routed", "to_kind", "reply_ref", "author_kind", "author_label", "author_name", "author_session", "company", "project_id", "reply_awaited", "title")
	}
	requestID := requests[0]["id"].(string)
	updated := a.tool(t, recipient, "reply", map[string]any{"session_id": sessionTwo, "id": requestID, "status": "accepted", "result": "Reviewed"})
	update := index(a.tool(t, sender, "inbox", map[string]any{"session_id": sessionOne}))[requestID]
	require.Equal(t, updated["to"], update["to"])
	require.Equal(t, updated["to_kind"], update["to_kind"])
}
