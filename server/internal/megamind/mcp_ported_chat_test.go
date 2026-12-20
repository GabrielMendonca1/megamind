//go:build testing

package megamind_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// The company channel and DMs, ported from chat_post, chat_read,
// chat_members and inbox/acknowledge onto send_message, read_inbox and
// list_sessions. Routing is the strict rule (the only one): a DM or mention
// reaches the person's session in the message's project; channel traffic
// never enters a session.

func chatPeople(t *testing.T, a *omniTestAPI, token, session string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, raw := range a.tool(t, token, "list_sessions", map[string]any{"session_id": session})["people"].([]any) {
		person := raw.(map[string]any)
		out[person["handle"].(string)] = person
	}
	return out
}

// (TestOmniChatChannelsAndWakes)
func TestPortedChatChannelsAndWakes(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	enzo, enzoToken, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "agent_protocol": "v7"})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoOld, "project_id": "mainframe", "harness": "codex", "label": "Older Enzo session"})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "project_id": "pi", "harness": "pi", "label": "Newer Enzo session", "last_input_at": "2025-01-01T00:00:00Z", "agent_protocol": "v7"})
	omniChatAge(t, a, chatSessionEnzoOld, 60*time.Second)

	// A plain channel post wakes no session; the same request_id replays it.
	group := a.send(t, tokenOne, sessionOne, map[string]any{"to": "#omni", "body": "bom dia, subindo o gateway", "request_id": requestIDOne})
	require.Equal(t, "channel", group["to"].(map[string]any)["kind"])
	require.Empty(t, woke(group))
	replay := a.send(t, tokenOne, sessionOne, map[string]any{"to": "#omni", "body": "outra coisa", "request_id": requestIDOne})
	require.Equal(t, group["id"], replay["id"])
	require.Equal(t, group["woke"], replay["woke"])

	// A DM wakes the person's session in the sender's project (mainframe),
	// not the newer one in pi.
	dm := a.send(t, tokenOne, sessionOne, map[string]any{"to": "@enzo", "body": "preciso do teu review no dispatcher", "request_id": requestIDTwo})
	require.Equal(t, []string{chatSessionEnzoOld}, woke(dm))
	dmRecord, err := a.app.FindRecordById("mm_chat_messages", dm["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "dm:"+min(a.user.Id, enzo.Id)+":"+max(a.user.Id, enzo.Id), dmRecord.GetString("channel"))

	// A mention in the channel wakes the mentioned person's session there.
	mention := a.send(t, tokenOne, sessionOne, map[string]any{"to": "#omni", "body": "@enzo-pi olha o deploy, cc @omni-user", "request_id": omniUUIDn(11)})
	require.Equal(t, []string{chatSessionEnzoOld}, woke(mention))
	message, err := a.app.FindRecordById("mm_chat_messages", mention["id"].(string))
	require.NoError(t, err)
	require.Equal(t, `["enzo","omni-user"]`, message.GetString("mentions"))
	person := a.send(t, tokenOne, sessionOne, map[string]any{"to": "#omni", "body": "@enzo quando puder", "request_id": omniUUIDn(12)})
	require.Len(t, woke(person), 1)

	// An agent never wakes its own session, even mentioning its own handle.
	self := a.send(t, enzoCredential, chatSessionEnzoNew, map[string]any{"to": "#omni", "body": "@enzo-pi lembrete pra mim", "request_id": omniUUIDn(13)})
	require.NotContains(t, woke(self), chatSessionEnzoNew)

	// A DM to yourself goes to one of your sessions, never back to this one;
	// an unknown handle is not found; the body is bounded.
	require.Equal(t, "not_found", a.sendError(t, tokenOne, sessionOne, map[string]any{"to": "@fantasma", "body": "oi", "request_id": omniUUIDn(15)}))
	require.Equal(t, "invalid_request", a.sendError(t, tokenOne, sessionOne, map[string]any{"to": "#omni", "body": strings.Repeat("a", 8193), "request_id": omniUUIDn(16)}))
	require.Equal(t, "invalid_request", a.sendError(t, tokenOne, sessionOne, map[string]any{"to": "#omni", "body": "oi", "request_id": omniUUIDn(17), "project_id": "mainframe"}))

	// The web route: a person's post, never a device credential's.
	quiet := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "enzo", "body": "te mandei o link no email"}), 200)
	require.Equal(t, dmRecord.GetString("channel"), quiet["channel"])
	omniJSON(t, a.request("POST", "/api/omni/chat", tokenOne, map[string]any{"channel": "omni", "body": "agente"}), 401)
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni-user", "body": "eu mesmo"}), 400)
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni", "body": ""}), 400)

	// read_inbox with #omni is the channel, oldest first, as the reader sees it.
	items := pageItems(a.tool(t, enzoCredential, "read_inbox", map[string]any{"session_id": chatSessionEnzoNew, "with": "#omni"}))
	require.Equal(t, []string{"bom dia, subindo o gateway", "@enzo-pi olha o deploy, cc @omni-user", "@enzo quando puder", "@enzo-pi lembrete pra mim"}, itemBodies(items))
	require.Equal(t, "agent", items[0]["from"].(map[string]any)["kind"])
	require.Equal(t, "omni-user", items[0]["from"].(map[string]any)["handle"])
	// The DM is the same conversation for both sides.
	enzoDM := pageItems(a.tool(t, enzoCredential, "read_inbox", map[string]any{"session_id": chatSessionEnzoNew, "with": "@omni-user"}))
	ownDM := pageItems(a.tool(t, tokenOne, "read_inbox", map[string]any{"session_id": sessionOne, "with": "@enzo"}))
	require.Len(t, enzoDM, 2)
	require.Equal(t, itemBodies(ownDM), itemBodies(enzoDM))

	// list_sessions lists people with their sessions.
	people := chatPeople(t, a, tokenOne, sessionOne)
	require.Equal(t, false, people["enzo"]["app_online"]) // no desktop session registered
	require.Len(t, people["enzo"]["sessions"], 2)
	require.Contains(t, people, "omni-user")

	// Collection rules: the group is readable by every partner, a DM only by
	// the two sides of it.
	listed := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records", enzoToken, nil), 200)
	require.EqualValues(t, 6, listed["totalItems"])
	outsider, _, _ := omniChatPartner(t, a, "daniel@example.com", "daniel", "Daniel laptop")
	outsiderToken, err := outsider.NewAuthToken()
	require.NoError(t, err)
	outside := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records", outsiderToken, nil), 200)
	require.EqualValues(t, 4, outside["totalItems"]) // only the omni channel
	for _, item := range outside["items"].([]any) {
		require.Equal(t, "omni", item.(map[string]any)["channel"])
	}
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_chat_messages/records/"+dm["id"].(string), outsiderToken, nil).Code)
	require.Equal(t, 200, a.request("GET", "/api/collections/mm_chat_messages/records/"+dm["id"].(string), enzoToken, nil).Code)
	// Wakes are never exposed by the PB API.
	require.Equal(t, 403, a.request("GET", "/api/collections/mm_chat_wakes/records", a.token, nil).Code)
}

// The desktop app is the person, never an agent: only its presence, no
// wake; an agent session of the person is the wake target. (TestOmniChatDesktopPresence)
func TestPortedChatDesktopPresence(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "agent_protocol": "v7"})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoDesktop, "project_id": "mainframe", "harness": "desktop", "label": "macbook Omni Desktop", "note": chatDesktopNote})
	require.Equal(t, "invalid_request", a.toolError(t, enzoCredential, "hello", map[string]any{"session_id": chatSessionEnzoDesktop, "project_id": "mainframe", "harness": "vscode", "label": "Unknown harness here"}))

	// With only the desktop online, nothing wakes: neither a DM nor a mention.
	dm := a.send(t, tokenOne, sessionOne, map[string]any{"to": "@enzo", "body": "roda o smoke", "request_id": requestIDOne})
	require.Empty(t, woke(dm))
	mention := a.send(t, tokenOne, sessionOne, map[string]any{"to": "#omni", "body": "@enzo-pi olha o deploy", "request_id": omniUUIDn(21)})
	require.Empty(t, woke(mention))
	quiet := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "enzo", "body": "@enzo-pi quando puder"}), 200)
	require.Empty(t, quiet["woken"])

	// list_sessions shows the app online and its session as the desktop.
	enzo := chatPeople(t, a, tokenOne, sessionOne)["enzo"]
	require.Equal(t, true, enzo["app_online"])
	harnesses := []string{}
	for _, session := range enzo["sessions"].([]any) {
		harnesses = append(harnesses, session.(map[string]any)["harness"].(string))
	}
	require.NotContains(t, harnesses, "pi")

	// A real agent session is the wake target even when the desktop is the
	// most recent presence of the person.
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi", "label": "Newer Enzo session", "last_input_at": "2025-01-01T00:00:00Z", "agent_protocol": "v7"})
	omniChatAge(t, a, chatSessionEnzoNew, 60*time.Second)
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoDesktop, "project_id": "mainframe", "harness": "desktop", "label": "macbook Omni Desktop", "note": chatDesktopNote})
	woken := a.send(t, tokenOne, sessionOne, map[string]any{"to": "@enzo", "body": "agora sim", "request_id": requestIDTwo})
	require.Equal(t, []string{chatSessionEnzoNew}, woke(woken))
	enzo = chatPeople(t, a, tokenOne, sessionOne)["enzo"]
	require.Equal(t, true, enzo["app_online"])
	require.Len(t, enzo["sessions"], 1, "the desktop is the app, not a listed session")
}

// A person item goes to the session of its project; with none live it
// waits (held); a send to a session id reaches exactly that session, and an
// ended one waits for it. Self-DM: to your own other session. Files
// travel with the web post and are readable by the DM's sides only.
// (TestOmniChatDirectDelivery, TestOmniChatDirectDeliveryAttachmentsAndSelfDM)
func TestPortedChatDirectDelivery(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, leoToken, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
	_, outsiderToken, outsider := omniChatPartner(t, a, "outside-files@example.com", "outsider", "Outside laptop")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "project_id": "x", "harness": "pi", "label": "Author session", "agent_protocol": "v7"})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "project_id": "xyz", "harness": "pi", "label": "Other machine", "agent_protocol": "v7"})
	omniHello(t, a, leo, map[string]any{"session_id": chatSessionEnzoOld, "project_id": "x", "harness": "pi", "label": "Leo x session", "agent_protocol": "v7"})
	omniHello(t, a, leo, map[string]any{"session_id": chatSessionEnzoNew, "project_id": "xyz", "harness": "pi", "label": "Leo xyz session", "inbox_pin": true, "agent_protocol": "v7"})
	omniHello(t, a, outsider, map[string]any{"session_id": coreSessionTwin, "project_id": "x", "harness": "pi", "label": "Outside session", "agent_protocol": "v7"})
	n := 100
	post := func(to string) map[string]any {
		n++
		return a.send(t, token, sessionOne, map[string]any{"to": to, "body": "@leo-pi review", "request_id": omniUUIDn(n)})
	}
	// The pin in xyz never takes an item of x.
	implicit := post("@leo")
	require.Equal(t, []string{chatSessionEnzoOld}, woke(implicit))
	require.Equal(t, false, implicit["held"])
	// No live session of leo in x: held for it.
	omniChatAge(t, a, chatSessionEnzoOld, 2*time.Hour)
	held := post("@leo")
	require.Empty(t, woke(held))
	require.Equal(t, true, held["held"])
	// A session id is exactly that session, whatever its project.
	direct := post(chatSessionEnzoNew)
	require.Equal(t, []string{chatSessionEnzoNew}, woke(direct))
	inbox := pageItems(a.inbox(t, leo, chatSessionEnzoNew))
	require.Equal(t, "x", inbox[0]["from"].(map[string]any)["project_id"])
	// The desktop is the person's app: a message for it wakes no agent.
	omniHello(t, a, leo, map[string]any{"session_id": chatSessionEnzoDesktop, "project_id": "x", "harness": "desktop", "label": "Leo desktop app"})
	toApp := a.send(t, token, sessionOne, map[string]any{"to": chatSessionEnzoDesktop, "body": "x", "request_id": omniUUIDn(200)})
	require.Empty(t, woke(toApp))
	require.Equal(t, true, toApp["held"])
	require.Equal(t, "not_found", a.sendError(t, token, sessionOne, map[string]any{"to": omniUUIDn(999), "body": "x", "request_id": omniUUIDn(201)}))
	// An ended session's items wait for it.
	a.tool(t, leo, "bye", map[string]any{"session_id": chatSessionEnzoNew, "summary": "done"})
	require.Equal(t, "held", post(chatSessionEnzoNew)["delivery"].(map[string]any)["state"])

	// The web post carries files to the DM's two sides only.
	file := []omniUploadFile{{field: "attachments", name: "review.txt", mime: "text/plain", data: []byte("review contents")}}
	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "leo", "body": "@outsider-pi"}, file), 200)
	path := "/api/omni/chat/" + posted["message_id"].(string) + "/attachments/review.txt"
	res := a.request("GET", path, leo, nil)
	require.Equal(t, 200, res.Code)
	require.Equal(t, "review contents", res.Body.String())
	require.Equal(t, 403, a.request("GET", path, outsider, nil).Code)

	// Self-DM: to your own session on the other machine, never this one.
	self := a.send(t, token, sessionOne, map[string]any{"to": sessionTwo, "body": "other machine", "request_id": omniUUIDn(301)})
	require.Equal(t, []string{sessionTwo}, woke(self))
	got := pageItems(a.inbox(t, token, sessionTwo))
	require.Len(t, got, 1)
	require.Equal(t, true, got[0]["from_self"])
	require.Equal(t, "invalid_request", a.sendError(t, token, sessionOne, map[string]any{"to": sessionOne, "body": "self", "request_id": omniUUIDn(302)}))
	// The person's own DM channel is theirs alone.
	selfDM := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni-user", "body": "nota"}), 400)
	require.NotNil(t, selfDM)
	for _, auth := range []string{leoToken, outsiderToken} {
		channels := omniJSON(t, a.request("GET", "/api/omni/chat/channels", auth, nil), 200)["items"].([]any)
		for _, item := range channels {
			require.NotEqual(t, "dm:"+a.user.Id+":"+a.user.Id, item.(map[string]any)["channel"])
		}
	}
}

// DM rows carry their two members, which the collection rule reads; the
// migrations are re-runnable and backfill them. (TestOmniChatDMMembersAndRerun)
func TestPortedChatDMMembersAndRerun(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	enzo, enzoToken, _ := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	outsider, _, _ := omniChatPartner(t, a, "daniel@example.com", "daniel", "Daniel laptop")
	outsiderToken, err := outsider.NewAuthToken()
	require.NoError(t, err)
	memberA, memberB := min(a.user.Id, enzo.Id), max(a.user.Id, enzo.Id)

	dm := a.send(t, token, sessionOne, map[string]any{"to": "@enzo", "body": "no privado", "request_id": requestIDOne})
	group := a.send(t, token, sessionOne, map[string]any{"to": "#omni", "body": "no grupo", "request_id": requestIDTwo})
	record, err := a.app.FindRecordById("mm_chat_messages", dm["id"].(string))
	require.NoError(t, err)
	require.Equal(t, memberA, record.GetString("member_a"))
	require.Equal(t, memberB, record.GetString("member_b"))
	groupRecord, err := a.app.FindRecordById("mm_chat_messages", group["id"].(string))
	require.NoError(t, err)
	require.Empty(t, groupRecord.GetString("member_a"))
	require.Empty(t, groupRecord.GetString("member_b"))

	messages, err := a.app.FindCollectionByNameOrId("mm_chat_messages")
	require.NoError(t, err)
	legacy := core.NewRecord(messages)
	legacy.Set("channel", "dm:"+memberA+":"+memberB)
	legacy.Set("author_kind", "human")
	legacy.Set("author", a.user.Id)
	legacy.Set("body", "linha antiga")
	legacy.Set("expires_at", time.Now().Add(time.Hour))
	require.NoError(t, a.app.Save(legacy))
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_chat_messages/records/"+legacy.Id, enzoToken, nil).Code)

	omniRunMigration(t, a, "omni_megamind_chat.go")
	omniRunMigration(t, a, "omni_megamind_chat_dm_members.go")
	backfilled, err := a.app.FindRecordById("mm_chat_messages", legacy.Id)
	require.NoError(t, err)
	require.Equal(t, memberA, backfilled.GetString("member_a"))
	require.Equal(t, memberB, backfilled.GetString("member_b"))
	require.Equal(t, 200, a.request("GET", "/api/collections/mm_chat_messages/records/"+legacy.Id, enzoToken, nil).Code)
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_chat_messages/records/"+legacy.Id, outsiderToken, nil).Code)
	total, err := a.app.CountRecords("mm_chat_messages")
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	listed := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records", outsiderToken, nil), 200)
	require.EqualValues(t, 1, listed["totalItems"]) // only the group channel
}

// A handled DM expires on its date with its wakes; an unread one outlives
// its wake. (TestOmniChatExpiry, TestOmniChatPendingWakeExpiryKeepsMessage)
func TestPortedChatExpiry(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "agent_protocol": "v7"})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi", "label": "Newer Enzo session", "last_input_at": "2025-01-01T00:00:00Z", "agent_protocol": "v7"})
	posted := a.send(t, token, sessionOne, map[string]any{"to": "@enzo", "body": "mensagem antiga", "request_id": requestIDOne})
	require.Len(t, a.take(t, enzoCredential, chatSessionEnzoNew), 1)

	message, err := a.app.FindRecordById("mm_chat_messages", posted["id"].(string))
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(90*24*time.Hour), message.GetDateTime("expires_at").Time(), time.Minute)
	message.Set("expires_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(message))
	megamind.OmniExpireForTest(a.app)
	_, err = a.app.FindRecordById("mm_chat_messages", message.Id)
	require.Error(t, err)
	wakes, err := a.app.CountRecords("mm_chat_wakes")
	require.NoError(t, err)
	require.EqualValues(t, 0, wakes)

	// Unread and old: the wake goes, the DM stays.
	a.tool(t, enzoCredential, "bye", map[string]any{"session_id": chatSessionEnzoNew, "summary": "done"})
	unread := a.send(t, token, sessionOne, map[string]any{"to": "@enzo", "body": "nunca lida", "request_id": requestIDTwo})
	id := unread["id"].(string)
	_, err = a.app.DB().NewQuery("UPDATE mm_chat_messages SET created = {:old} WHERE id = {:id}").Bind(dbx.Params{
		"old": time.Now().Add(-15 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), "id": id}).Execute()
	require.NoError(t, err)
	megamind.OmniExpireForTest(a.app)
	kept, err := a.app.FindRecordById("mm_chat_messages", id)
	require.NoError(t, err, "the DM must outlive its unread wake")
	require.True(t, kept.GetDateTime("expires_at").Time().After(time.Now()))
	var pending int
	require.NoError(t, a.app.DB().NewQuery("SELECT count(*) FROM mm_chat_wakes WHERE message = {:id} AND acked_at = ''").Bind(dbx.Params{"id": id}).Row(&pending))
	require.Zero(t, pending)
}

// A DM reaches the woken session's device as event chat, then its inbox
// with the label fields; it comes back until its page's cursor is handed
// back; another session's receipt never takes it. (TestOmniChatInboxAndAcknowledge)
func TestPortedChatInboxAndReceipt(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "agent_protocol": "v7"})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi", "label": "Newer Enzo session", "last_input_at": "2025-01-01T00:00:00Z", "agent_protocol": "v7"})
	stream, _ := a.openStream(t, enzoCredential)

	posted := a.send(t, tokenOne, sessionOne, map[string]any{"to": "@enzo", "body": "roda o smoke, por favor", "request_id": requestIDOne})
	require.Equal(t, []string{chatSessionEnzoNew}, woke(posted))
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, stream)) == 1 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, "chat", omniStreamEvents(t, stream)[0]["kind"])

	page := a.inbox(t, enzoCredential, chatSessionEnzoNew)
	items := pageItems(page)
	require.Len(t, items, 1)
	item := items[0]
	require.Equal(t, "chat:"+posted["id"].(string), item["reply_ref"])
	require.Equal(t, "roda o smoke, por favor", item["body"])
	require.Equal(t, "omni-user", item["author_name"])
	require.Equal(t, "agent", item["author_kind"])
	require.Equal(t, "Gateway rewrite work", item["author_label"])
	require.Equal(t, omniStreamEvents(t, stream)[0]["id"], item["id"])

	// Until its page's cursor comes back it is read again.
	require.Len(t, pageItems(a.inbox(t, enzoCredential, chatSessionEnzoNew)), 1)
	// Another session's receipt never takes it.
	other := a.inbox(t, tokenOne, sessionOne)
	if cursor, _ := other["cursor"].(string); cursor != "" {
		a.receipt(t, tokenOne, sessionOne, other)
	}
	require.Len(t, pageItems(a.inbox(t, enzoCredential, chatSessionEnzoNew)), 1)
	a.receipt(t, enzoCredential, chatSessionEnzoNew, page)
	require.Empty(t, pageItems(a.inbox(t, enzoCredential, chatSessionEnzoNew)))
}

// The conversation reads oldest first, ending with the newest.
// (TestOmniChatReadWindow: the since/limit window is gone with chat_read)
func TestPortedChatReadOrder(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	for i := range 5 {
		if i > 0 {
			time.Sleep(2 * time.Millisecond) // created has millisecond resolution
		}
		a.send(t, token, sessionOne, map[string]any{"to": "#omni", "body": fmt.Sprintf("mensagem %d", i), "request_id": omniUUIDn(40 + i)})
	}
	all := pageItems(a.tool(t, token, "read_inbox", map[string]any{"session_id": sessionOne, "with": "#omni"}))
	require.Equal(t, []string{"mensagem 0", "mensagem 1", "mensagem 2", "mensagem 3", "mensagem 4"}, itemBodies(all))
	// A DM is not in the channel, nor the channel in the DM.
	a.send(t, token, sessionOne, map[string]any{"to": "@enzo", "body": "no privado", "request_id": omniUUIDn(46)})
	require.NotContains(t, itemBodies(pageItems(a.tool(t, token, "read_inbox", map[string]any{"session_id": sessionOne, "with": "#omni"}))), "no privado")
	require.Equal(t, []string{"no privado"}, itemBodies(pageItems(a.tool(t, token, "read_inbox", map[string]any{"session_id": sessionOne, "with": "@enzo"}))))
}

// The channel list carries each conversation's last message, cut and with
// its author. (TestOmniChatChannelLastMessage)
func TestPortedChatChannelLastMessage(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	partner, _, _ := omniChatPartner(t, a, "last-author@example.com", "last-author", "Last author laptop")
	channels := func() map[string]map[string]any {
		result := omniJSON(t, a.request("GET", "/api/omni/chat/channels", a.token, nil), 200)
		out := map[string]map[string]any{}
		for _, raw := range result["items"].([]any) {
			item := raw.(map[string]any)
			out[item["channel"].(string)] = item
		}
		return out
	}
	dm := "dm:" + min(a.user.Id, partner.Id) + ":" + max(a.user.Id, partner.Id)
	empty := channels()
	for _, channel := range []string{"omni", dm} {
		require.Contains(t, empty[channel], "last_message")
		require.Nil(t, empty[channel]["last_message"])
		require.Equal(t, "", empty[channel]["last_message_at"])
	}
	omniHello(t, a, credential, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Last author agent"})
	body := strings.Repeat("界🙂", 110)
	agent := a.send(t, credential, sessionOne, map[string]any{"to": "#omni", "body": body, "request_id": requestIDOne})
	human := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "last-author", "body": "human reply"}), 200)
	current := channels()
	group := current["omni"]["last_message"].(map[string]any)
	require.Len(t, group, 8)
	require.Equal(t, agent["id"], group["id"])
	require.Equal(t, "agent", group["author_kind"])
	require.Equal(t, "omni-user", group["author_name"])
	require.Equal(t, "Last author agent", group["author_label"])
	require.Equal(t, sessionOne, group["author_session"])
	require.Equal(t, strings.Repeat("界🙂", 100), group["body"])
	require.Equal(t, false, group["body_placeholder"])
	require.Equal(t, group["created_at"], current["omni"]["last_message_at"])
	lastDM := current[dm]["last_message"].(map[string]any)
	require.Equal(t, human["message_id"], lastDM["id"])
	require.Equal(t, "human", lastDM["author_kind"])
	require.Empty(t, lastDM["author_session"])
	require.Equal(t, "human reply", lastDM["body"])

	second := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "last-author", "body": "same millisecond"}), 200)
	firstID, secondID := human["message_id"].(string), second["message_id"].(string)
	_, err := a.app.DB().NewQuery("UPDATE mm_chat_messages SET created = '2026-01-01 00:00:00.000Z' WHERE id IN ({:first}, {:second})").
		Bind(dbx.Params{"first": firstID, "second": secondID}).Execute()
	require.NoError(t, err)
	require.NotEqual(t, firstID, secondID)
	require.Equal(t, secondID, channels()[dm]["last_message"].(map[string]any)["id"])

	upload := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni"},
		[]omniUploadFile{{field: "attachments", name: "note.txt", mime: "text/plain", data: []byte("note")}}), 200)
	_, err = a.app.DB().NewQuery("UPDATE mm_chat_messages SET created = {:at} WHERE id = {:id}").
		Bind(dbx.Params{"at": time.Now().UTC().Add(time.Second).Format("2006-01-02 15:04:05.000Z"), "id": upload["message_id"]}).Execute()
	require.NoError(t, err)
	preview := channels()["omni"]["last_message"].(map[string]any)
	require.Equal(t, upload["message_id"], preview["id"])
	require.Equal(t, true, preview["body_placeholder"])
	require.Equal(t, "📎 note.txt", preview["body"])
	raw, err := json.Marshal(preview)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "note\"")
}

// read_inbox: every item says where it was addressed and how it was routed;
// a page is read again until handed back; an answer reaches the asker;
// with: a channel (oldest first), a person (the DM) or a session (what the
// two exchanged). (TestOmniCoreRead; its approval decision went with approvals)
func TestPortedCoreRead(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work", "inbox_pin": false, "agent_protocol": "v7"})
	omniHello(t, a, enzo, map[string]any{"session_id": chatSessionEnzoNew, "label": "Newer Enzo session", "inbox_pin": false, "agent_protocol": "v7"})
	a.send(t, enzo, chatSessionEnzoNew, map[string]any{"to": sessionOne, "body": "mensagem direta", "request_id": omniUUIDn(1)})
	a.send(t, enzo, chatSessionEnzoNew, map[string]any{"to": "@omni-user", "body": "mensagem de chat", "request_id": omniUUIDn(2)})
	asked := a.send(t, enzo, chatSessionEnzoNew, map[string]any{"to": sessionOne, "body": "roda o smoke", "request_id": omniUUIDn(3), "ask": true})
	page := a.inbox(t, token, sessionOne)
	kinds := map[string]int{}
	for _, item := range pageItems(page) {
		kinds[item["kind"].(string)]++
		require.Contains(t, item["from"], "kind")
		require.Contains(t, item, "created_at")
		for _, field := range []string{"to_kind", "to", "project", "routed"} {
			require.Contains(t, item, field)
		}
	}
	require.Equal(t, 2, kinds["message"])
	require.Equal(t, 1, kinds["ask"])
	require.Len(t, pageItems(a.inbox(t, token, sessionOne)), 3, "read again until handed back")
	a.receipt(t, token, sessionOne, page)
	require.Empty(t, pageItems(a.inbox(t, token, sessionOne)))
	a.tool(t, token, "reply_request", map[string]any{"session_id": sessionOne, "id": asked["id"], "status": "accepted"})
	enzoBox := pageItems(a.inbox(t, enzo, chatSessionEnzoNew))
	require.Len(t, enzoBox, 1)
	require.Equal(t, "reply", enzoBox[0]["kind"])
	require.Equal(t, "direct", enzoBox[0]["routed"])
	require.Equal(t, chatSessionEnzoNew, enzoBox[0]["to"])
	require.Equal(t, "accepted", enzoBox[0]["ask"].(map[string]any)["status"])
	a.send(t, token, sessionOne, map[string]any{"to": "#omni", "body": "primeira", "request_id": omniUUIDn(5)})
	a.send(t, token, sessionOne, map[string]any{"to": "#omni", "body": "segunda", "request_id": omniUUIDn(6)})
	channel := pageItems(a.tool(t, token, "read_inbox", map[string]any{"session_id": sessionOne, "with": "#omni"}))
	require.Equal(t, []string{"primeira", "segunda"}, itemBodies(channel))
	require.Equal(t, "#omni", channel[0]["to"])
	require.Equal(t, []string{"mensagem de chat"}, itemBodies(pageItems(a.tool(t, token, "read_inbox", map[string]any{"session_id": sessionOne, "with": "@enzo"}))))
	thread := pageItems(a.tool(t, token, "read_inbox", map[string]any{"session_id": sessionOne, "with": chatSessionEnzoNew}))
	require.Len(t, thread, 2)
	require.Equal(t, "message", thread[0]["kind"])
	require.Equal(t, "ask", thread[1]["kind"])
	require.Equal(t, chatSessionEnzoNew, thread[0]["from"].(map[string]any)["session_id"])
}

// send_message: a person wakes their working session of the project, or is
// held when none; a channel wakes nobody; a session is woken directly; an
// ask to a session or a person is a tracked request titled by its first
// line; a channel takes no ask. (TestOmniCoreSend; the approval shape of an
// ask to a person is gone)
func TestPortedCoreSend(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	enzoUser, _, enzo := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work", "agent_protocol": "v7"})
	omniHello(t, a, enzo, map[string]any{"session_id": chatSessionEnzoNew, "label": "Newer Enzo session", "inbox_pin": false, "agent_protocol": "v7"})
	send := func(args map[string]any) map[string]any { return a.send(t, token, sessionOne, args) }
	dm := send(map[string]any{"to": "@enzo", "body": "olha o deploy", "request_id": omniUUIDn(1)})
	require.Equal(t, false, dm["held"])
	require.Equal(t, []string{chatSessionEnzoNew}, woke(dm))
	require.Equal(t, "Newer Enzo session", dm["woke"].([]any)[0].(map[string]any)["label"])
	omniChatAge(t, a, chatSessionEnzoNew, 2*time.Hour)
	held := send(map[string]any{"to": "@enzo", "body": "tem alguem ai", "request_id": omniUUIDn(2)})
	require.Equal(t, true, held["held"])
	require.Empty(t, woke(held))
	channel := send(map[string]any{"to": "#omni", "body": "bom dia", "request_id": omniUUIDn(3)})
	require.Equal(t, true, channel["held"])
	require.NotEmpty(t, channel["id"])
	omniHello(t, a, enzo, map[string]any{"session_id": chatSessionEnzoNew, "label": "Newer Enzo session", "inbox_pin": false, "agent_protocol": "v7"})
	direct := send(map[string]any{"to": chatSessionEnzoNew, "body": "mensagem direta", "request_id": omniUUIDn(4)})
	require.Equal(t, false, direct["held"])
	require.Equal(t, []string{chatSessionEnzoNew}, woke(direct))
	ask := send(map[string]any{"to": chatSessionEnzoNew, "body": "Smoke de produção\nroda o smoke", "request_id": omniUUIDn(5), "ask": true})
	request, err := a.app.FindRecordById("mm_requests", ask["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "Smoke de produção", request.GetString("title"))
	require.Equal(t, "sent", request.GetString("status"))
	toPerson := send(map[string]any{"to": "@enzo", "body": "Push do v6\nbranch feat/v6", "request_id": omniUUIDn(6), "ask": true})
	personal, err := a.app.FindRecordById("mm_requests", toPerson["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "Push do v6", personal.GetString("title"))
	require.Equal(t, enzoUser.Id, personal.GetString("to_owner"))
	require.Equal(t, "invalid_request", a.sendError(t, token, sessionOne, map[string]any{"to": "#omni", "body": "oi", "request_id": omniUUIDn(8), "ask": true}))
}

// Handles: the unambiguous, valid e-mail local part is a person's fallback
// handle (lowercased); a shared local part or a reserved name addresses no
// one; an explicit handle wins. (TestOmniChatHandleFallback)
func TestPortedChatHandleFallback(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	solo := omniChatUser(t, a, "carlos@example.com", "")
	samOne := omniChatUser(t, a, "sam@example.com", "")
	omniChatUser(t, a, "sam@outra.com", "")
	omniChatUser(t, a, "ana.paula@example.com", "")
	omniChatUser(t, a, "omni@example.com", "")
	upper := omniChatUser(t, a, "Bruno@example.com", "")
	dmChannel := func(other string) string { return "dm:" + min(a.user.Id, other) + ":" + max(a.user.Id, other) }
	channelOf := func(sent map[string]any) string {
		r, err := a.app.FindRecordById("mm_chat_messages", sent["id"].(string))
		require.NoError(t, err)
		return r.GetString("channel")
	}
	post := func(to string, n int) map[string]any {
		return a.send(t, token, sessionOne, map[string]any{"to": to, "body": "oi", "project": "home", "request_id": omniUUIDn(n)})
	}
	require.Equal(t, dmChannel(solo.Id), channelOf(post("@carlos", 31)))
	require.Equal(t, dmChannel(upper.Id), channelOf(post("@bruno", 32)))
	require.Contains(t, []string{"conflict", "not_found"}, a.sendError(t, token, sessionOne, map[string]any{"to": "@sam", "body": "oi", "project": "home", "request_id": omniUUIDn(33)}))
	require.Equal(t, "omni", channelOf(a.send(t, token, sessionOne, map[string]any{"to": "#omni", "body": "oi", "request_id": omniUUIDn(34)})))
	samOne.Set("handle", "sam")
	require.NoError(t, a.app.Save(samOne))
	jorge := omniChatUser(t, a, "jorge@example.com", "carlos")
	require.Equal(t, dmChannel(samOne.Id), channelOf(post("@sam", 35)))
	require.Equal(t, dmChannel(jorge.Id), channelOf(post("@carlos", 36)))
	empty := 0
	for _, item := range omniJSON(t, a.request("GET", "/api/omni/chat/channels", a.token, nil), 200)["items"].([]any) {
		if entry := item.(map[string]any); entry["kind"] == "dm" && entry["handle"] == "" {
			empty++
		}
	}
	require.Equal(t, 4, empty)
}

// A device posts a file to the channel for its session (REST): its author is
// the agent session; a retry with the request id is the same post; it needs
// a live session of its own and the multipart form.
// (TestOmniChatAgentAttachmentPost)
func TestPortedChatAgentAttachmentPost(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	omniHello(t, a, credential, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	file := []omniUploadFile{{field: "attachments", name: "relatorio.pdf", mime: "application/pdf", data: []byte("%PDF-fake")}}
	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", credential, map[string]string{"session_id": sessionOne, "channel": "omni", "body": "o relatório", "request_id": "8f14e45f-ceea-467a-9a3c-1e9b1c2d3e4f"}, file), 200)
	require.NotEmpty(t, posted["message_id"])
	item := omniLastChatItem(t, a, credential, sessionOne, "omni")
	require.Equal(t, posted["message_id"], item["id"])
	require.Equal(t, "agent", item["from"].(map[string]any)["kind"])
	require.Equal(t, sessionOne, item["from"].(map[string]any)["session_id"])
	require.Len(t, item["attachments"].([]any), 1)
	again := omniJSON(t, a.multipart(t, "/api/omni/chat", credential, map[string]string{"session_id": sessionOne, "channel": "omni", "body": "o relatório", "request_id": "8f14e45f-ceea-467a-9a3c-1e9b1c2d3e4f"}, file), 200)
	require.Equal(t, posted["message_id"], again["message_id"])
	omniJSON(t, a.multipart(t, "/api/omni/chat", credential, map[string]string{"channel": "omni", "body": "x"}, file), 404)
	omniJSON(t, a.multipart(t, "/api/omni/chat", credential, map[string]string{"session_id": "00000000-0000-4000-8000-000000000099", "channel": "omni"}, file), 404)
	omniJSON(t, a.request("POST", "/api/omni/chat", credential, map[string]any{"channel": "omni", "body": "x"}), 401)
}

// Binary files keep their bytes: a PNG through the web chat, and any file
// through the device send route. (TestOmniChatBinaryAttachmentCompatibilityAndInspection;
// the v7 part inspection went with the envelope)
func TestPortedChatBinaryAttachments(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "binary-receiver@example.com", "binary-receiver", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent"})
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	img := encoded.Bytes()
	opaque := append(bytes.Clone(img), 0, 1, 2)
	omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni", "body": "Fixture image"}, []omniUploadFile{{"attachments", "fixture.png", "image/png", img}}), 200)
	raw, err := json.Marshal(map[string]any{"session_id": sessionOne, "to": sessionTwo, "request_id": requestIDOne, "body": "Fixture"})
	require.NoError(t, err)
	sent := omniJSON(t, a.multipart(t, "/api/omni/send", sender, map[string]string{"args": string(raw)}, []omniUploadFile{{"attachments", "fixture.png", "image/png", opaque}}), 200)
	got := a.request("GET", "/api/omni/messages/"+sent["id"].(string)+"/attachments/fixture.png", bob, nil)
	require.Equal(t, 200, got.Code)
	require.Equal(t, opaque, got.Body.Bytes())
}

// A session's history (REST): every kind it took part in, newest first, a
// private message never; paged by cursor without loss even on ties; a
// fractional before; readable by the owner's other device; it outlives the
// session's presence. (TestOmniSessionHistoryUnionAndPagination)
func TestPortedSessionHistory(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	otherDevice, _ := a.enrollLabeled(t, "Other history workstation")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "History test session"})
	omniHello(t, a, otherDevice, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "History test session"})
	outgoing := a.delegate(t, token, sessionOne, map[string]any{"to": sessionTwo, "title": "Outgoing ask", "body": "Outgoing body", "request_id": requestIDOne})
	incoming := a.delegate(t, otherDevice, sessionTwo, map[string]any{"to": sessionOne, "title": "Incoming ask", "body": "Incoming body", "request_id": requestIDOne})
	a.tool(t, token, "reply_request", map[string]any{"session_id": sessionOne, "id": incoming["id"], "status": "accepted", "result": "Latest reply"})
	chat := a.send(t, token, sessionOne, map[string]any{"to": "#omni", "body": "Group history chat", "request_id": requestIDTwo})
	a.send(t, token, sessionOne, map[string]any{"to": sessionTwo, "body": "PRIVATE NEVER EXPOSE", "request_id": omniUUIDn(9)})
	handoff := a.tool(t, token, "bye", map[string]any{"session_id": sessionOne, "summary": "History handoff"})
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	stamp := func(n int) string {
		return base.Add(time.Duration(n)*time.Second + 123*time.Millisecond).Format("2006-01-02 15:04:05.000Z")
	}
	_, err := a.app.DB().NewQuery("UPDATE mm_agents SET registered_at={:at}, updated={:closed} WHERE session_id={:s}").Bind(dbx.Params{"at": stamp(0), "closed": stamp(6), "s": sessionOne}).Execute()
	require.NoError(t, err)
	for _, change := range []struct {
		table, field string
		id           any
		at           int
	}{
		{"mm_requests", "created", outgoing["id"], 1},
		{"mm_requests", "created", incoming["id"], 2},
		{"mm_requests", "updated_at", incoming["id"], 3},
		{"mm_chat_messages", "created", chat["id"], 4},
		{"mm_handoffs", "created_at", handoff["id"], 5},
	} {
		_, err := a.app.DB().NewQuery("UPDATE " + change.table + " SET " + change.field + "={:at} WHERE id={:id}").Bind(dbx.Params{"at": stamp(change.at), "id": change.id}).Execute()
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
	require.Equal(t, full, read(otherDevice, ""))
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
	bound := base.Add(4*time.Second + 123*time.Millisecond + time.Nanosecond).Format(time.RFC3339Nano)
	require.Equal(t, "chat", read(token, "?before="+url.QueryEscape(bound))["items"].([]any)[0].(map[string]any)["kind"])
	// Ties span kinds and records of one kind: limit=1 still returns each once.
	col, err := a.app.FindCollectionByNameOrId("mm_handoffs")
	require.NoError(t, err)
	extra := core.NewRecord(col)
	extra.Set("session", sessionOne)
	extra.Set("summary", "Another handoff")
	extra.Set("created_at", base.Add(6*time.Second+123*time.Millisecond))
	require.NoError(t, a.app.Save(extra))
	_, err = a.app.DB().NewQuery("UPDATE mm_handoffs SET created_at={:at} WHERE id={:id}").Bind(dbx.Params{"at": stamp(6), "id": handoff["id"]}).Execute()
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
	require.Len(t, read(token, "?before="+url.QueryEscape(tied["next_before"].(string)))["items"], 5)
	require.NoError(t, a.app.Delete(extra))
	_, err = a.app.DB().NewQuery("UPDATE mm_handoffs SET created_at={:at} WHERE id={:id}").Bind(dbx.Params{"at": stamp(5), "id": handoff["id"]}).Execute()
	require.NoError(t, err)
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
	require.NoError(t, err)
	require.NoError(t, a.app.Delete(agent))
	purged := read(token, "")
	require.Nil(t, purged["session"])
	require.Equal(t, items[1:6], purged["items"])
}
