//go:build testing

package megamind_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

const (
	chatSessionEnzoOld     = "e1111111-1111-4111-8111-111111111111"
	chatSessionEnzoNew     = "e2222222-2222-4222-8222-222222222222"
	chatSessionEnzoDesktop = "e3333333-3333-4333-8333-333333333333"
	chatSessionEnzoLegacy  = "e4444444-4444-4444-8444-444444444444"
	chatDesktopNote        = "Desktop inbox; no agent execution"
)

// omniChatPartner creates a second PB user with an explicit handle and a device
// of its own, so a DM has two real sides.
func omniChatPartner(t *testing.T, a *omniTestAPI, email, handle, deviceLabel string) (*core.Record, string, string) {
	t.Helper()
	user, err := beszelTests.CreateUserWithRole(a.app, email, "password123", "user")
	require.NoError(t, err)
	if handle != "" {
		user.Set("handle", handle)
		require.NoError(t, a.app.Save(user))
	}
	userToken, err := user.NewAuthToken()
	require.NoError(t, err)
	credential := omniSecretTest(t)
	start := omniJSON(t, a.request("POST", "/api/omni/devices/enrollments", "", map[string]any{
		"label": deviceLabel, "credential_hash": omniHashTest(credential)}), 200)
	omniJSON(t, a.request("POST", "/api/omni/devices/enrollments/approve", userToken, map[string]any{
		"user_code": start["user_code"], "confirm": true}), 200)
	return user, userToken, credential
}

// omniChatAge pushes the presence of a session back in time, so "most recent
// active session" is deterministic instead of a millisecond tie.
func omniChatAge(t *testing.T, a *omniTestAPI, sessionID string, d time.Duration) {
	t.Helper()
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionID})
	require.NoError(t, err)
	agent.Set("last_seen", time.Now().Add(-d))
	require.NoError(t, a.app.Save(agent))
}

// TestOmniChatChannelsAndWakes covers the v5 chat: group posts, DM wake of the
// DM rejection and idempotent replay.
func TestOmniChatChannelsAndWakes(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	enzo, enzoToken, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	a.tool(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoOld, "project_id": "mainframe", "harness": "codex", "label": "Older Enzo session"})
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoNew, "project_id": "pi", "harness": "pi", "label": "Newer Enzo session", "inbox_pin": false, "last_input_at": "2025-01-01T00:00:00Z"})
	omniChatAge(t, a, chatSessionEnzoOld, 60*time.Second)

	// A plain group post wakes the recipient's inbox session.
	group := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "bom dia, subindo o gateway", "request_id": requestIDOne})
	require.Equal(t, "omni", group["channel"])
	require.Len(t, group["woken"], 1)
	require.Equal(t, false, group["replayed"])

	// Same request_id replays the original message, wake list included.
	replay := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "outra coisa", "request_id": requestIDOne})
	require.Equal(t, group["message_id"], replay["message_id"])
	require.Equal(t, true, replay["replayed"])
	require.Equal(t, group["woken"], replay["woken"])

	dm := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "preciso do teu review no dispatcher", "request_id": requestIDTwo})
	require.Equal(t, "dm:"+min(a.user.Id, enzo.Id)+":"+max(a.user.Id, enzo.Id), dm["channel"])
	woken := dm["woken"].([]any)
	require.Len(t, woken, 1)
	require.Equal(t, "enzo", woken[0].(map[string]any)["handle"])
	require.Equal(t, chatSessionEnzoNew, woken[0].(map[string]any)["session_id"])
	require.Equal(t, "Newer Enzo session", woken[0].(map[string]any)["label"])

	mention := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "@enzo-pi olha o deploy, cc @omni-user", "request_id": omniUUIDn(11)})
	require.Len(t, mention["woken"], 1)
	require.Equal(t, chatSessionEnzoNew, mention["woken"].([]any)[0].(map[string]any)["session_id"])
	message, err := a.app.FindRecordById("mm_chat_messages", mention["message_id"].(string))
	require.NoError(t, err)
	require.Equal(t, `["enzo","omni-user"]`, message.GetString("mentions"))
	person := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "@enzo quando puder", "request_id": omniUUIDn(12)})
	require.Len(t, person["woken"], 1)

	// An agent never wakes its own session, even mentioning its own handle.
	self := a.tool(t, enzoCredential, "chat_post", map[string]any{
		"session_id": chatSessionEnzoNew, "to": "omni", "body": "@enzo-pi lembrete pra mim", "request_id": omniUUIDn(13)})
	selfWoken := self["woken"].([]any)
	require.Empty(t, selfWoken)

	// A DM to yourself is not a conversation; an unknown handle is not found.
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni-user", "body": "eu mesmo", "request_id": omniUUIDn(14)}))
	require.Equal(t, "not_found", a.toolError(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "fantasma", "body": "oi", "request_id": omniUUIDn(15)}))
	// Unknown argument and body bounds follow the v4 contract.
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "oi", "request_id": omniUUIDn(16), "project_id": "mainframe"}))
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": strings.Repeat("a", 8193), "request_id": omniUUIDn(16)}))

	quiet := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
		"channel": "enzo", "body": "te mandei o link no email"}), 200)
	require.Len(t, quiet["woken"], 1)
	loud := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
		"channel": "enzo", "body": "@enzo-pi roda o smoke quando der"}), 200)
	require.Len(t, loud["woken"], 1)
	require.Equal(t, dm["channel"], loud["channel"])
	// The web route is for PB users only, never a device credential.
	omniJSON(t, a.request("POST", "/api/omni/chat", tokenOne, map[string]any{"channel": "omni", "body": "agente"}), 401)
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni-user", "body": "eu mesmo"}), 400)
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni", "body": ""}), 400)

	// chat_read returns the channel in ascending order and takes a cursor.
	read := a.tool(t, enzoCredential, "chat_read", map[string]any{"session_id": chatSessionEnzoNew, "channel": "omni"})
	items := read["items"].([]any)
	require.Len(t, items, 4)
	require.Equal(t, "bom dia, subindo o gateway", items[0].(map[string]any)["body"])
	require.Equal(t, "agent", items[0].(map[string]any)["author_kind"])
	require.Equal(t, "omni-user", items[0].(map[string]any)["author_name"])
	after := a.tool(t, enzoCredential, "chat_read", map[string]any{
		"session_id": chatSessionEnzoNew, "channel": "omni", "since": items[0].(map[string]any)["id"], "limit": 2})
	require.Len(t, after["items"], 2)
	require.Equal(t, items[1].(map[string]any)["id"], after["items"].([]any)[0].(map[string]any)["id"])
	// The DM is the same conversation for both sides.
	enzoDM := a.tool(t, enzoCredential, "chat_read", map[string]any{"session_id": chatSessionEnzoNew, "channel": "omni-user"})
	require.Equal(t, dm["channel"], enzoDM["channel"])
	require.Len(t, enzoDM["items"], 3)

	// chat_members lists people, not sessions.
	members := a.tool(t, tokenOne, "chat_members", map[string]any{})["items"].([]any)
	require.Len(t, members, 2)
	byHandle := map[string]map[string]any{}
	for _, item := range members {
		entry := item.(map[string]any)
		byHandle[entry["handle"].(string)] = entry
	}
	require.Equal(t, true, byHandle["enzo"]["online"])
	require.Equal(t, false, byHandle["enzo"]["app_online"]) // no desktop session registered
	require.Len(t, byHandle["enzo"]["sessions"], 2)
	require.Equal(t, chatSessionEnzoNew, byHandle["enzo"]["sessions"].([]any)[0].(map[string]any)["session_id"])
	require.Equal(t, "pi", byHandle["enzo"]["sessions"].([]any)[0].(map[string]any)["harness"])
	require.Contains(t, byHandle, "omni-user")

	// Collection rules: the group is readable by every partner, a DM only by
	// the two sides of it.
	listed := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records", enzoToken, nil), 200)
	require.EqualValues(t, 7, listed["totalItems"])
	outsider, _, _ := omniChatPartner(t, a, "daniel@example.com", "daniel", "Daniel laptop")
	outsiderToken, err := outsider.NewAuthToken()
	require.NoError(t, err)
	outside := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records", outsiderToken, nil), 200)
	require.EqualValues(t, 4, outside["totalItems"]) // only the omni channel
	for _, item := range outside["items"].([]any) {
		require.Equal(t, "omni", item.(map[string]any)["channel"])
	}
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_chat_messages/records/"+dm["message_id"].(string), outsiderToken, nil).Code)
	require.Equal(t, 200, a.request("GET", "/api/collections/mm_chat_messages/records/"+dm["message_id"].(string), enzoToken, nil).Code)
	// Wakes are never exposed by the PB API.
	require.Equal(t, 403, a.request("GET", "/api/collections/mm_chat_wakes/records", a.token, nil).Code)
}

// TestOmniChatInboxAndAcknowledge covers the chat items of the agent inbox, the
// SSE hint and the acknowledgement of a wake id.
func TestOmniChatInboxAndAcknowledge(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	a.tool(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi", "label": "Newer Enzo session", "inbox_pin": false, "last_input_at": "2025-01-01T00:00:00Z"})
	stream, _ := a.openStream(t, enzoCredential)

	posted := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "roda o smoke, por favor", "request_id": requestIDOne})
	wakeID := posted["woken"].([]any)[0].(map[string]any)["session_id"]
	require.Equal(t, chatSessionEnzoNew, wakeID)

	// The wake reaches the device of the woken session as event: chat.
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, stream)) == 1 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, "chat", omniStreamEvents(t, stream)[0]["kind"])

	inbox := a.tool(t, enzoCredential, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"].([]any)
	require.Len(t, inbox, 1)
	item := inbox[0].(map[string]any)
	require.Equal(t, "chat", item["kind"])
	require.Equal(t, posted["channel"], item["channel"])
	require.Equal(t, posted["message_id"], item["message_id"])
	require.Equal(t, "roda o smoke, por favor", item["body"])
	require.Equal(t, "omni-user", item["author_name"])
	require.Equal(t, "agent", item["author_kind"])
	require.Equal(t, "Gateway rewrite work", item["author_label"])
	require.Equal(t, []any{}, item["mentions"])
	require.Equal(t, omniStreamEvents(t, stream)[0]["id"], item["id"])

	// Until acknowledged it is redelivered; the wake id is what acknowledges it.
	require.Len(t, a.tool(t, enzoCredential, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"], 1)
	acked := a.tool(t, enzoCredential, "acknowledge", map[string]any{
		"session_id": chatSessionEnzoNew, "ids": []any{item["id"]}})
	require.Equal(t, []any{item["id"]}, acked["acknowledged"])
	require.Empty(t, a.tool(t, enzoCredential, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"])
	// Another session never acknowledges somebody else's wake.
	require.Equal(t, []any{item["id"]}, a.tool(t, tokenOne, "acknowledge", map[string]any{
		"session_id": sessionOne, "ids": []any{item["id"]}})["unknown"])
}

// TestOmniChatRateLimit covers the 30 posts per minute per author.
func TestOmniChatRateLimit(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	for i := range 30 {
		a.tool(t, token, "chat_post", map[string]any{"session_id": sessionOne, "to": "omni",
			"body": fmt.Sprintf("mensagem %d", i), "request_id": omniUUIDn(100 + i)})
	}
	require.Equal(t, "rate_limited", a.toolError(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "uma a mais", "request_id": omniUUIDn(200)}))
	// The web surface shares the per-author window.
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni", "body": "pelo site"}), 429)
}

// TestOmniChatExpiry covers the 90 day TTL swept by the megamind cron.
func TestOmniChatExpiry(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi", "label": "Newer Enzo session", "last_input_at": "2025-01-01T00:00:00Z"})
	posted := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "mensagem antiga", "request_id": requestIDOne})

	// Pending person DMs are retained. A handled DM still expires normally.
	batch := a.tool(t, enzoCredential, "read", map[string]any{"session_id": chatSessionEnzoNew, "cursor": ""})
	require.Len(t, batch["items"], 1)
	a.tool(t, enzoCredential, "acknowledge", map[string]any{"session_id": chatSessionEnzoNew, "cursor": batch["cursor"]})

	message, err := a.app.FindRecordById("mm_chat_messages", posted["message_id"].(string))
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
}

// A wake nobody reads gives up at the person hold cutoff; the DM itself stays
// in both histories until its own 90-day TTL.
func TestOmniChatPendingWakeExpiryKeepsMessage(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, _ = omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	posted := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "nunca lida", "request_id": requestIDOne})
	id := posted["message_id"].(string)
	_, err := a.app.DB().NewQuery("UPDATE mm_chat_messages SET created = {:old} WHERE id = {:id}").Bind(dbx.Params{
		"old": time.Now().Add(-15 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), "id": id}).Execute()
	require.NoError(t, err)
	megamind.OmniExpireForTest(a.app)
	message, err := a.app.FindRecordById("mm_chat_messages", id)
	require.NoError(t, err, "the DM must outlive its unread wake")
	require.True(t, message.GetDateTime("expires_at").Time().After(time.Now()))
	var pending int
	require.NoError(t, a.app.DB().NewQuery("SELECT count(*) FROM mm_chat_wakes WHERE message = {:id} AND acked_at = ''").Bind(dbx.Params{"id": id}).Row(&pending))
	require.Zero(t, pending)
}

// presence only (app_online), never a wake target, and the legacy shape
// (harness "pi" with the desktop note) is treated the same way.
func TestOmniChatDesktopPresence(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	a.tool(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	// The desktop app of Enzo, in both shapes it ever registered itself with.
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoDesktop, "project_id": "mainframe", "harness": "desktop",
		"label": "macbook Omni Desktop", "note": chatDesktopNote})
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoLegacy, "project_id": "mainframe", "harness": "pi",
		"label": "imac Omni Desktop", "note": chatDesktopNote})
	require.Equal(t, "invalid_request", a.toolError(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoDesktop, "project_id": "mainframe", "harness": "vscode", "label": "Unknown harness here"}))

	// With only the desktop inbox online, nothing wakes: neither an agent DM
	// nor an @enzo-pi mention.
	dm := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "roda o smoke", "request_id": requestIDOne})
	require.Empty(t, dm["woken"])
	mention := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "@enzo-pi olha o deploy", "request_id": omniUUIDn(21)})
	require.Empty(t, mention["woken"])
	quiet := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
		"channel": "enzo", "body": "@enzo-pi quando puder"}), 200)
	require.Empty(t, quiet["woken"])

	// chat_members separates the app from the agents, sessions still listed.
	member := func() map[string]any {
		for _, item := range a.tool(t, tokenOne, "chat_members", map[string]any{})["items"].([]any) {
			if entry := item.(map[string]any); entry["handle"] == "enzo" {
				return entry
			}
		}
		t.Fatal("enzo missing from chat_members")
		return nil
	}
	enzoMember := member()
	require.Equal(t, false, enzoMember["online"])
	require.Equal(t, true, enzoMember["app_online"])
	require.Len(t, enzoMember["sessions"], 2)
	harnesses := []string{}
	for _, session := range enzoMember["sessions"].([]any) {
		harnesses = append(harnesses, session.(map[string]any)["harness"].(string))
	}
	require.ElementsMatch(t, []string{"desktop", "pi"}, harnesses)

	// A real agent session is the wake target even when the desktop sessions
	// are the most recent presence of the person.
	a.tool(t, enzoCredential, "register_agent", map[string]any{
		"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi", "label": "Newer Enzo session", "inbox_pin": false, "last_input_at": "2025-01-01T00:00:00Z"})
	omniChatAge(t, a, chatSessionEnzoNew, 60*time.Second)
	woken := a.tool(t, tokenOne, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "agora sim", "request_id": requestIDTwo})["woken"].([]any)
	require.Len(t, woken, 1)
	require.Equal(t, chatSessionEnzoNew, woken[0].(map[string]any)["session_id"])
	loud := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
		"channel": "omni", "body": "@enzo-pi roda o smoke"}), 200)["woken"].([]any)
	require.Len(t, loud, 1)
	enzoMember = member()
	require.Equal(t, true, enzoMember["online"])
	require.Equal(t, true, enzoMember["app_online"])
}

// omniRealtime opens a PB realtime connection for a user token and subscribes
// it to mm_chat_messages, the way the desktop app reads the chat.
func omniRealtime(t *testing.T, a *omniTestAPI, token string) *syncRecorder {
	t.Helper()
	return omniRealtimeSubscriptions(t, a, token, "mm_chat_messages")
}

func omniRealtimeSubscriptions(t *testing.T, a *omniTestAPI, token string, subscriptions ...string) *syncRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "https://mainframe.example/api/realtime", nil).WithContext(ctx)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Authorization", "Bearer "+token)
	recorder := &syncRecorder{header: http.Header{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.mux.ServeHTTP(recorder, req)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	var clientID string
	require.Eventually(t, func() bool {
		for _, event := range omniRealtimeData(t, recorder) {
			if id, ok := event["clientId"].(string); ok {
				clientID = id
				return true
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond, "realtime never sent PB_CONNECT")
	require.Equal(t, 204, a.request("POST", "/api/realtime", token, map[string]any{
		"clientId": clientID, "subscriptions": subscriptions}).Code)
	return recorder
}

func omniRealtimeData(t *testing.T, r *syncRecorder) []map[string]any {
	t.Helper()
	events := []map[string]any{}
	for _, line := range strings.Split(r.body(), "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var event map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data:")), &event) == nil {
			events = append(events, event)
		}
	}
	return events
}

// omniRealtimeChannels returns the channels of the chat records delivered to a
// realtime subscriber so far.
func omniRealtimeChannels(t *testing.T, r *syncRecorder) []string {
	t.Helper()
	channels := []string{}
	for _, event := range omniRealtimeData(t, r) {
		record, ok := event["record"].(map[string]any)
		if !ok {
			continue
		}
		channels = append(channels, record["channel"].(string))
	}
	return channels
}

// TestOmniChatBrowserSurface covers what a human in the desktop app uses: the
// web post route, the collection API (list with sort/filter and realtime) and
// the channel directory the collection API cannot provide.
func TestOmniChatBrowserSurface(t *testing.T) {
	a := newOmniTestAPI(t)
	enzo, enzoToken, _ := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	outsider, _, _ := omniChatPartner(t, a, "daniel@example.com", "daniel", "Daniel laptop")
	outsiderToken, err := outsider.NewAuthToken()
	require.NoError(t, err)

	mine, theirs, other := omniRealtime(t, a, a.token), omniRealtime(t, a, enzoToken), omniRealtime(t, a, outsiderToken)
	group := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
		"channel": "omni", "body": "bom dia"}), 200)
	dm := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
		"channel": "enzo", "body": "te mandei o link"}), 200)
	require.Equal(t, "dm:"+min(a.user.Id, enzo.Id)+":"+max(a.user.Id, enzo.Id), dm["channel"])

	// Realtime honours the collection rule: both sides of the DM get it, a
	// third partner only ever sees the group channel.
	want := []string{"omni", dm["channel"].(string)}
	require.Eventually(t, func() bool { return len(omniRealtimeChannels(t, mine)) == 2 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, want, omniRealtimeChannels(t, mine))
	require.Eventually(t, func() bool { return len(omniRealtimeChannels(t, theirs)) == 2 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, want, omniRealtimeChannels(t, theirs))
	require.Equal(t, []string{"omni"}, omniRealtimeChannels(t, other))

	// The collection API lists a channel oldest first, filtered by channel.
	listed := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records?sort=created&filter="+
		url.QueryEscape(`channel="`+dm["channel"].(string)+`"`), enzoToken, nil), 200)
	require.EqualValues(t, 1, listed["totalItems"])
	require.Equal(t, group["message_id"], omniJSON(t, a.request("GET",
		"/api/collections/mm_chat_messages/records?sort=created&filter="+url.QueryEscape(`channel="omni"`),
		outsiderToken, nil), 200)["items"].([]any)[0].(map[string]any)["id"])

	// The channel directory: the group plus one DM per partner, most recent
	// conversation first, with the partner identity the users collection hides.
	channels := omniJSON(t, a.request("GET", "/api/omni/chat/channels", a.token, nil), 200)["items"].([]any)
	require.Len(t, channels, 3)
	require.Equal(t, "omni", channels[0].(map[string]any)["channel"])
	require.Equal(t, "group", channels[0].(map[string]any)["kind"])
	require.NotEmpty(t, channels[0].(map[string]any)["last_message_at"])
	first := channels[1].(map[string]any)
	require.Equal(t, dm["channel"], first["channel"])
	require.Equal(t, "dm", first["kind"])
	require.Equal(t, "enzo", first["handle"])
	require.Equal(t, "enzo", first["name"]) // same short name as @mentions, not the email prefix
	require.NotEmpty(t, first["last_message_at"])
	quiet := channels[2].(map[string]any)
	require.Equal(t, "daniel", quiet["handle"])
	require.Equal(t, "", quiet["last_message_at"])
	// The directory never leaks somebody else's DM and needs a PB user.
	for _, item := range omniJSON(t, a.request("GET", "/api/omni/chat/channels", outsiderToken, nil), 200)["items"].([]any) {
		require.NotEqual(t, dm["channel"], item.(map[string]any)["channel"])
	}
	require.Equal(t, 401, a.request("GET", "/api/omni/chat/channels", "", nil).Code)
}

// omniChatUser creates a PB user without a device, optionally with an explicit
// users.handle.
func omniChatUser(t *testing.T, a *omniTestAPI, email, handle string) *core.Record {
	t.Helper()
	user, err := beszelTests.CreateUserWithRole(a.app, email, "password123", "user")
	require.NoError(t, err)
	if handle != "" {
		user.Set("handle", handle)
		require.NoError(t, a.app.Save(user))
	}
	return user
}

// omniChatMemberHandles is the handle of every person listed by chat_members.
func omniChatMemberHandles(t *testing.T, a *omniTestAPI, token string) []string {
	t.Helper()
	handles := []string{}
	for _, item := range a.tool(t, token, "chat_members", map[string]any{})["items"].([]any) {
		handles = append(handles, item.(map[string]any)["handle"].(string))
	}
	return handles
}

// TestOmniChatHandleFallback covers the email local-part fallback: it is
// lowercased, must be a valid handle, and only addresses a person when exactly
// one of them derives it and nobody owns it explicitly. Everybody else has no
// addressable handle at all.
func TestOmniChatHandleFallback(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	solo := omniChatUser(t, a, "carlos@example.com", "")
	samOne := omniChatUser(t, a, "sam@example.com", "")
	omniChatUser(t, a, "sam@outra.com", "") // same local-part: neither is addressable
	omniChatUser(t, a, "ana.paula@example.com", "")
	omniChatUser(t, a, "omni@example.com", "") // reserved: the group channel
	upper := omniChatUser(t, a, "Bruno@example.com", "")

	// Only the unambiguous, valid local-parts become handles; the fallback is
	// lowercased.
	require.ElementsMatch(t, []string{"omni-user", "bruno", "carlos", "", "", "", ""},
		omniChatMemberHandles(t, a, token))

	// A derived handle addresses its single owner.
	carlos := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "carlos", "body": "oi", "request_id": omniUUIDn(31)})
	require.Equal(t, "dm:"+min(a.user.Id, solo.Id)+":"+max(a.user.Id, solo.Id), carlos["channel"])
	bruno := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "bruno", "body": "oi", "request_id": omniUUIDn(32)})
	require.Equal(t, "dm:"+min(a.user.Id, upper.Id)+":"+max(a.user.Id, upper.Id), bruno["channel"])
	// A local-part shared by two people addresses nobody.
	require.Equal(t, "conflict", a.toolError(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "sam", "body": "oi", "request_id": omniUUIDn(33)}))
	// Neither does a reserved name: "omni" is the group channel, not a DM.
	require.Equal(t, "omni", a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "oi", "request_id": omniUUIDn(34)})["channel"])

	// An explicit users.handle always wins: it makes one of the two sams
	// addressable and takes "carlos" away from the local-part that derived it.
	samOne.Set("handle", "sam")
	require.NoError(t, a.app.Save(samOne))
	jorge := omniChatUser(t, a, "jorge@example.com", "carlos")
	sam := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "sam", "body": "oi", "request_id": omniUUIDn(35)})
	require.Equal(t, "dm:"+min(a.user.Id, samOne.Id)+":"+max(a.user.Id, samOne.Id), sam["channel"])
	again := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "carlos", "body": "oi", "request_id": omniUUIDn(36)})
	require.Equal(t, "dm:"+min(a.user.Id, jorge.Id)+":"+max(a.user.Id, jorge.Id), again["channel"])
	require.ElementsMatch(t, []string{"omni-user", "bruno", "carlos", "sam", "", "", "", ""},
		omniChatMemberHandles(t, a, token))

	// The channel directory shows the same thing: a partner without an
	// addressable handle is listed with handle "".
	empty := 0
	for _, item := range omniJSON(t, a.request("GET", "/api/omni/chat/channels", a.token, nil), 200)["items"].([]any) {
		if entry := item.(map[string]any); entry["kind"] == "dm" && entry["handle"] == "" {
			empty++
		}
	}
	require.Equal(t, 4, empty)
}

// TestOmniChatReservedHandles covers the users record hook: `omni`, `dm` and
// anything ending in -pi/-agente are never a person handle, on create and on
// update.
func TestOmniChatReservedHandles(t *testing.T) {
	a := newOmniTestAPI(t)
	user := omniChatUser(t, a, "kim@example.com", "")
	for _, handle := range []string{"omni", "dm", "kim-pi", "kim-agente"} {
		user.Set("handle", handle)
		require.Error(t, a.app.Save(user), handle)
	}
	user.Set("handle", "kim")
	require.NoError(t, a.app.Save(user))

	users, err := a.app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	fresh := core.NewRecord(users)
	fresh.Set("email", "nova@example.com")
	fresh.Set("password", "password123")
	fresh.Set("role", "user")
	for _, handle := range []string{"omni", "dm", "nova-pi", "nova-agente"} {
		fresh.Set("handle", handle)
		require.Error(t, a.app.Save(fresh), handle)
	}
	fresh.Set("handle", "nova")
	require.NoError(t, a.app.Save(fresh))
}

// TestOmniChatReadWindow covers the page chat_read returns: without a cursor
// the most recent messages (still ascending), with `since` the window after
// the cursor, and a cursor of another channel is not a cursor.
func TestOmniChatReadWindow(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	for i := range 5 {
		if i > 0 {
			// `created` has millisecond resolution: two posts of the same
			// millisecond have no defined order (and no cursor between them).
			time.Sleep(2 * time.Millisecond)
		}
		a.tool(t, token, "chat_post", map[string]any{"session_id": sessionOne, "to": "omni",
			"body": fmt.Sprintf("mensagem %d", i), "request_id": omniUUIDn(40 + i)})
	}
	body := func(items any, i int) string {
		return items.([]any)[i].(map[string]any)["body"].(string)
	}
	all := a.tool(t, token, "chat_read", map[string]any{"session_id": sessionOne, "channel": "omni"})["items"]
	require.Len(t, all, 5)
	require.Equal(t, "mensagem 0", body(all, 0))
	require.Equal(t, "mensagem 4", body(all, 4))

	// A page smaller than the history is the *end* of it, oldest first.
	tail := a.tool(t, token, "chat_read", map[string]any{
		"session_id": sessionOne, "channel": "omni", "limit": 2})["items"]
	require.Len(t, tail, 2)
	require.Equal(t, "mensagem 3", body(tail, 0))
	require.Equal(t, "mensagem 4", body(tail, 1))

	// With a cursor the window is the one right after it.
	first := all.([]any)[0].(map[string]any)["id"].(string)
	after := a.tool(t, token, "chat_read", map[string]any{
		"session_id": sessionOne, "channel": "omni", "since": first, "limit": 2})["items"]
	require.Len(t, after, 2)
	require.Equal(t, "mensagem 1", body(after, 0))
	require.Equal(t, "mensagem 2", body(after, 1))

	// A message id of another channel is not a cursor of this one.
	dm := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "no privado", "request_id": omniUUIDn(46)})
	require.Equal(t, "not_found", a.toolError(t, token, "chat_read", map[string]any{
		"session_id": sessionOne, "channel": "omni", "since": dm["message_id"]}))
	require.Equal(t, "not_found", a.toolError(t, token, "chat_read", map[string]any{
		"session_id": sessionOne, "channel": "enzo", "since": first}))
}

// omniRunMigration re-applies one registered migration against the test app.
func omniRunMigration(t *testing.T, a *omniTestAPI, file string) {
	t.Helper()
	for _, migration := range core.AppMigrations.Items() {
		if migration.File == file {
			require.NoError(t, migration.Up(a.app), file)
			return
		}
	}
	t.Fatalf("migration %s is not registered", file)
}

// TestOmniChatDMMembersAndRerun covers the DM privacy hardening (member_a /
// member_b written by the post path and read by the collection rule, legacy
// rows backfilled) and the chat migrations staying green on a second run.
func TestOmniChatDMMembersAndRerun(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	enzo, enzoToken, _ := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	outsider, _, _ := omniChatPartner(t, a, "daniel@example.com", "daniel", "Daniel laptop")
	outsiderToken, err := outsider.NewAuthToken()
	require.NoError(t, err)
	memberA, memberB := min(a.user.Id, enzo.Id), max(a.user.Id, enzo.Id)

	dm := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "enzo", "body": "no privado", "request_id": requestIDOne})
	group := a.tool(t, token, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": "no grupo", "request_id": requestIDTwo})
	record, err := a.app.FindRecordById("mm_chat_messages", dm["message_id"].(string))
	require.NoError(t, err)
	require.Equal(t, memberA, record.GetString("member_a"))
	require.Equal(t, memberB, record.GetString("member_b"))
	groupRecord, err := a.app.FindRecordById("mm_chat_messages", group["message_id"].(string))
	require.NoError(t, err)
	require.Empty(t, groupRecord.GetString("member_a"))
	require.Empty(t, groupRecord.GetString("member_b"))

	// The members are what the rule reads: a DM row without them is private to
	// nobody but the handlers until it is backfilled.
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

	// The chat migrations are re-runnable, and the second one backfills the
	// two sides of every DM row from its channel id.
	omniRunMigration(t, a, "omni_megamind_chat.go")
	omniRunMigration(t, a, "omni_megamind_chat_dm_members.go")
	backfilled, err := a.app.FindRecordById("mm_chat_messages", legacy.Id)
	require.NoError(t, err)
	require.Equal(t, memberA, backfilled.GetString("member_a"))
	require.Equal(t, memberB, backfilled.GetString("member_b"))
	require.Equal(t, 200, a.request("GET", "/api/collections/mm_chat_messages/records/"+legacy.Id, enzoToken, nil).Code)
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_chat_messages/records/"+legacy.Id, outsiderToken, nil).Code)
	// Nothing was recreated or dropped by the re-run.
	total, err := a.app.CountRecords("mm_chat_messages")
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	listed := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records", outsiderToken, nil), 200)
	require.EqualValues(t, 1, listed["totalItems"]) // only the group channel
}

func TestOmniChatDirectDelivery(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
	a.tool(t, token, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "x", "harness": "pi", "label": "Author session"})
	a.tool(t, leo, "register_agent", map[string]any{"session_id": chatSessionEnzoOld, "project_id": "x", "harness": "pi", "label": "Leo x session", "idle": true})
	a.tool(t, leo, "register_agent", map[string]any{"session_id": chatSessionEnzoNew, "project_id": "xyz", "harness": "pi", "label": "Leo xyz session", "inbox_pin": true})
	n := 100
	post := func(extra map[string]any) map[string]any {
		n++
		args := map[string]any{"session_id": sessionOne, "to": "leo", "body": "@leo-pi review", "request_id": omniUUIDn(n)}
		for k, v := range extra {
			args[k] = v
		}
		return a.tool(t, token, "chat_post", args)
	}
	implicit := post(nil)
	require.Equal(t, chatSessionEnzoNew, implicit["woken"].([]any)[0].(map[string]any)["session_id"])
	require.Equal(t, false, implicit["held"])
	omniChatAge(t, a, chatSessionEnzoOld, 2*time.Hour)
	omniChatAge(t, a, chatSessionEnzoNew, 30*time.Minute)
	held := post(nil)
	require.Empty(t, held["woken"])
	require.Equal(t, true, held["held"])
	omniChatAge(t, a, chatSessionEnzoNew, 30*time.Minute)
	directArgs := map[string]any{"to_session": chatSessionEnzoNew, "request_id": omniUUIDn(500)}
	direct := post(directArgs)
	replay := post(directArgs)
	require.Equal(t, true, replay["replayed"])
	require.Equal(t, direct["woken"], replay["woken"])
	require.Len(t, direct["woken"], 1)
	require.Equal(t, chatSessionEnzoNew, direct["woken"].([]any)[0].(map[string]any)["session_id"])
	a.tool(t, leo, "register_agent", map[string]any{"session_id": chatSessionEnzoDesktop, "project_id": "x", "harness": "desktop", "label": "Leo desktop app"})
	for _, tc := range []struct{ session, code string }{
		{sessionOne, "forbidden"},
		{omniUUIDn(999), "not_found"},
		{"not-a-uuid", "invalid_request"},
		{chatSessionEnzoDesktop, "invalid_request"},
	} {
		require.Equal(t, tc.code, a.toolError(t, token, "chat_post", map[string]any{"session_id": sessionOne, "to": "leo", "body": "x", "request_id": omniUUIDn(200), "to_session": tc.session}))
	}
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "leo", "body": "x", "to_session": sessionOne}), 403)
	require.Empty(t, post(map[string]any{"to": "omni"})["woken"])
	human := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "leo", "body": "@leo-pi"}), 200)
	require.Empty(t, human["woken"])
	require.Equal(t, true, human["held"])
	humanDirect := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "leo", "body": "review", "to_session": chatSessionEnzoNew}), 200)
	require.Len(t, humanDirect["woken"], 1)
	sent := a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "@leo", "body": "review", "request_id": omniUUIDn(201), "to_session": chatSessionEnzoNew})
	require.Equal(t, false, sent["held"])
	require.Equal(t, chatSessionEnzoNew, sent["woke"].([]any)[0].(map[string]any)["session_id"])
	inbox := a.tool(t, leo, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"].([]any)
	require.Equal(t, "x", inbox[0].(map[string]any)["from"].(map[string]any)["project_id"])
	a.tool(t, leo, "bye", map[string]any{"session_id": chatSessionEnzoNew, "summary": "done"})
	require.Equal(t, true, post(map[string]any{"to_session": chatSessionEnzoNew})["held"])
	require.Equal(t, true, post(map[string]any{"to_session": chatSessionEnzoOld})["held"])
}

func TestOmniChatDirectDeliveryAttachmentsAndSelfDM(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, leoToken, leo := omniChatPartner(t, a, "leo-files@example.com", "leo", "Leo laptop")
	_, outsiderToken, outsider := omniChatPartner(t, a, "outside-files@example.com", "outsider", "Outside laptop")
	a.tool(t, token, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "x", "harness": "pi", "label": "Author session"})
	a.tool(t, token, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "xyz", "harness": "pi", "label": "Other machine"})
	a.tool(t, leo, "register_agent", map[string]any{"session_id": chatSessionEnzoNew, "project_id": "xyz", "harness": "pi", "label": "Leo xyz session"})
	a.tool(t, outsider, "register_agent", map[string]any{"session_id": chatSessionEnzoOld, "project_id": "x", "harness": "pi", "label": "Outside session"})
	file := []omniUploadFile{{field: "attachments", name: "review.txt", mime: "text/plain", data: []byte("review contents")}}
	for i, auth := range []string{token, a.token} {
		fields := map[string]string{"channel": "leo", "to_session": chatSessionEnzoNew, "body": "@outsider-pi"}
		if i == 0 {
			fields["session_id"] = sessionOne
			fields["request_id"] = omniUUIDn(300)
		}
		posted := omniJSON(t, a.multipart(t, "/api/omni/chat", auth, fields, file), 200)
		require.Len(t, posted["woken"], 1)
		require.Equal(t, chatSessionEnzoNew, posted["woken"].([]any)[0].(map[string]any)["session_id"])
		path := "/api/omni/chat/" + posted["message_id"].(string) + "/attachments/review.txt"
		res := a.request("GET", path, leo, nil)
		require.Equal(t, 200, res.Code)
		require.Equal(t, "review contents", res.Body.String())
		require.Equal(t, 403, a.request("GET", path, outsider, nil).Code)
	}
	self := a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "@omni-user", "to_session": sessionTwo, "body": "other machine", "request_id": omniUUIDn(301)})
	require.Equal(t, false, self["held"])
	require.Equal(t, sessionTwo, self["woke"].([]any)[0].(map[string]any)["session_id"])
	inbox := a.tool(t, token, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, inbox["items"], 1)
	selfChat := inbox["items"].([]any)[0].(map[string]any)
	require.Equal(t, self["id"], selfChat["id"])
	require.Equal(t, true, selfChat["from_self"])

	ownThread := a.tool(t, token, "chat_read", map[string]any{"session_id": sessionOne, "channel": "omni-user"})
	require.Len(t, ownThread["items"], 1)
	channel := "dm:" + a.user.Id + ":" + a.user.Id
	require.Equal(t, channel, ownThread["channel"])
	for _, auth := range []string{a.token, leoToken, outsiderToken} {
		channels := omniJSON(t, a.request("GET", "/api/omni/chat/channels", auth, nil), 200)["items"].([]any)
		found := false
		for _, item := range channels {
			if item.(map[string]any)["channel"] == channel {
				found = true
			}
		}
		require.Equal(t, auth == a.token, found)
	}
	id := ownThread["items"].([]any)[0].(map[string]any)["id"].(string)
	require.Equal(t, 200, a.request("GET", "/api/collections/mm_chat_messages/records/"+id, a.token, nil).Code)
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_chat_messages/records/"+id, leoToken, nil).Code)
	require.Equal(t, "invalid_request", a.toolError(t, token, "send", map[string]any{"session_id": sessionOne, "to": "@omni-user", "to_session": sessionOne, "body": "self", "request_id": omniUUIDn(302)}))
}

func TestOmniChatChannelsDeviceOwnerScope(t *testing.T) {
	a := newOmniTestAPI(t)
	device, _ := a.enroll(t)
	partner, _, partnerDevice := omniChatPartner(t, a, "channels-peer@example.com", "channels-peer", "Peer laptop")
	_, third, _ := omniChatPartner(t, a, "channels-third@example.com", "channels-third", "Third laptop")
	omniJSON(t, a.request("POST", "/api/omni/chat", third, map[string]any{"channel": "omni-user", "body": "owner-only preview"}), 200)
	t.Setenv("MEGAMIND_MEMBER_GATE", "1")
	path := "/api/omni/chat/channels"
	owner := a.request("GET", path, device, nil)
	require.Equal(t, omniJSON(t, a.request("GET", path, a.token, nil), 200), omniJSON(t, owner, 200))
	require.Contains(t, owner.Body.String(), "owner-only preview")
	peer := a.request("GET", path, partnerDevice, nil)
	omniJSON(t, peer, 200)
	require.NotContains(t, peer.Body.String(), "owner-only preview", partner.Id)
	t.Setenv("MEGAMIND_DIRECTORY_CUTOVER", "2026-01-01T00:00:00Z")
	require.Equal(t, 403, a.request("GET", path, device, nil).Code)
}

func TestOmniChatChannelLastMessage(t *testing.T) {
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
	a.tool(t, credential, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Last author agent"})
	body := strings.Repeat("界🙂", 110)
	agent := a.tool(t, credential, "chat_post", map[string]any{
		"session_id": sessionOne, "to": "omni", "body": body, "request_id": requestIDOne})
	human := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
		"channel": "last-author", "body": "human reply"}), 200)
	current := channels()
	group := current["omni"]["last_message"].(map[string]any)
	require.Len(t, group, 8)
	require.Equal(t, agent["message_id"], group["id"])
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

	second := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
		"channel": "last-author", "body": "same millisecond"}), 200)
	firstID, secondID := human["message_id"].(string), second["message_id"].(string)
	_, err := a.app.DB().NewQuery("UPDATE mm_chat_messages SET created = '2026-01-01 00:00:00.000Z' WHERE id IN ({:first}, {:second})").
		Bind(dbx.Params{"first": firstID, "second": secondID}).Execute()
	require.NoError(t, err)
	// Same created: the preview is the last row inserted, as in read.
	require.NotEqual(t, firstID, secondID)
	require.Equal(t, secondID, channels()[dm]["last_message"].(map[string]any)["id"])

	// Attachment-only previews retain the placeholder flag, not an inferred body.
	upload := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni"},
		[]omniUploadFile{{field: "attachments", name: "note.txt", mime: "text/plain", data: []byte("note")}}), 200)
	_, err = a.app.DB().NewQuery("UPDATE mm_chat_messages SET created = {:at} WHERE id = {:id}").
		Bind(dbx.Params{"at": time.Now().UTC().Add(time.Second).Format("2006-01-02 15:04:05.000Z"), "id": upload["message_id"]}).Execute()
	require.NoError(t, err)
	preview := channels()["omni"]["last_message"].(map[string]any)
	require.Equal(t, upload["message_id"], preview["id"])
	require.Equal(t, true, preview["body_placeholder"])
	require.Equal(t, "📎 note.txt", preview["body"])

	init := omniJSON(t, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", map[string]any{})), 200)
	caps := init["result"].(map[string]any)["capabilities"].(map[string]any)["omni"].(map[string]any)
	require.Equal(t, true, caps["chat_last_message"])
	require.Equal(t, true, caps["user_mentions"])
	require.Equal(t, true, caps["agent_last_prompt"])
}

func TestOmniChatUserMentions(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	_, enzoToken, _ := omniChatPartner(t, a, "mentions-enzo@example.com", "enzo", "Enzo mentions laptop")
	_, _, _ = omniChatPartner(t, a, "mentions-third@example.com", "third", "Third mentions laptop")
	post := func(token, channel, body string, at time.Time) string {
		payload := omniJSON(t, a.request("POST", "/api/omni/chat", token, map[string]any{"channel": channel, "body": body}), 200)
		id := payload["message_id"].(string)
		_, err := a.app.DB().NewQuery("UPDATE mm_chat_messages SET created = {:at} WHERE id = {:id}").
			Bind(dbx.Params{"at": at.UTC().Format("2006-01-02 15:04:05.000Z"), "id": id}).Execute()
		require.NoError(t, err)
		return id
	}
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	group := post(enzoToken, "omni", "@omni-user hello", at)
	// All canonical agent spellings are included; the writer strips the suffix.
	agent := post(enzoToken, "omni", "@omni-user-pi hello agent", at.Add(time.Second))
	alias := post(enzoToken, "omni", "@omni-user-agente alias", at.Add(2*time.Second))
	dm := post(enzoToken, "omni-user", "@omni-user private", at.Add(3*time.Second))
	hidden := post(enzoToken, "third", "@omni-user third-party DM", at.Add(4*time.Second))
	post(enzoToken, "omni", "@omni-user-other is not the same handle", at.Add(5*time.Second))
	post(enzoToken, "omni", "no mentions", at.Add(6*time.Second))
	// A record that stores the canonical suffix is also readable.
	canonical := post(enzoToken, "omni", "@omni-user-pi canonical", at.Add(7*time.Second))
	_, err := a.app.DB().NewQuery(`UPDATE mm_chat_messages SET mentions = '["omni-user-pi"]' WHERE id = {:id}`).
		Bind(dbx.Params{"id": canonical}).Execute()
	require.NoError(t, err)
	// Same instant: insertion order is the stable tie-break, so no message
	// is lost on paging and the newer row comes first.
	tie := post(enzoToken, "omni", "@omni-user tied", at.Add(7*time.Second))
	want := []string{tie, canonical, dm, alias, agent, group}
	ids := func(response map[string]any) []string {
		out := []string{}
		for _, raw := range response["items"].([]any) {
			item := raw.(map[string]any)
			require.Contains(t, item, "from")
			require.Contains(t, item, "attachments")
			require.Contains(t, item, "body_placeholder")
			out = append(out, item["id"].(string))
		}
		return out
	}
	all := omniJSON(t, a.request("GET", "/api/omni/me/mentions", a.token, nil), 200)
	require.Equal(t, want, ids(all))
	require.Nil(t, all["next_cursor"])
	require.Equal(t, want, ids(omniJSON(t, a.request("GET", "/api/omni/me/mentions", credential, nil), 200)))
	require.Equal(t, []string{}, ids(omniJSON(t, a.request("GET", "/api/omni/me/mentions", enzoToken, nil), 200)))
	first := omniJSON(t, a.request("GET", "/api/omni/me/mentions?limit=1", a.token, nil), 200)
	require.Equal(t, want[:1], ids(first))
	require.Equal(t, want[0], first["next_cursor"])
	paged := ids(first)
	cursor := first["next_cursor"]
	for cursor != nil {
		page := omniJSON(t, a.request("GET", "/api/omni/me/mentions?limit=1&since="+cursor.(string), a.token, nil), 200)
		paged = append(paged, ids(page)...)
		cursor = page["next_cursor"]
		require.LessOrEqual(t, len(paged), len(want))
	}
	require.Equal(t, want, paged)
	timestamp := url.QueryEscape(at.Add(3 * time.Second).Format(time.RFC3339))
	require.Equal(t, []string{alias, agent, group}, ids(omniJSON(t, a.request("GET", "/api/omni/me/mentions?since="+timestamp, a.token, nil), 200)))
	for _, query := range []string{"limit=0", "limit=101", "limit=no", "limit=", "limit=1&limit=2", "since=invalid"} {
		omniJSON(t, a.request("GET", "/api/omni/me/mentions?"+query, a.token, nil), 400)
	}
	for _, id := range []string{hidden, "zzzzzzzzzzzzzzz"} {
		omniJSON(t, a.request("GET", "/api/omni/me/mentions?since="+id, a.token, nil), 404)
	}
	omniJSON(t, a.request("GET", "/api/omni/me/mentions", "", nil), 401)
	// Same visibility for readonly; a principal without an addressable handle
	// has an empty box even when their email used to be a mention target.
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	require.Equal(t, want, ids(omniJSON(t, a.request("GET", "/api/omni/me/mentions", a.token, nil), 200)))
	a.user.Set("email", "not.addressable@example.com")
	a.user.Set("handle", "")
	require.NoError(t, a.app.Save(a.user))
	freshToken, err := a.user.NewAuthToken()
	require.NoError(t, err)
	noHandle := omniJSON(t, a.request("GET", "/api/omni/me/mentions", freshToken, nil), 200)
	require.Empty(t, noHandle["items"])
	require.Nil(t, noHandle["next_cursor"])
}

func TestOmniChatMentionsArcaTenant(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "arca")
	a := newOmniTestAPI(t)
	posted := omniJSON(t, a.request("POST", "/api/arca/chat", a.token, map[string]any{
		"channel": "arca", "body": "@omni-user-pi tenant group"}), 200)
	feed := omniJSON(t, a.request("GET", "/api/arca/me/mentions", a.token, nil), 200)
	require.Len(t, feed["items"], 1)
	require.Equal(t, posted["message_id"], feed["items"].([]any)[0].(map[string]any)["id"])
	channels := omniJSON(t, a.request("GET", "/api/arca/chat/channels", a.token, nil), 200)
	group := channels["items"].([]any)[0].(map[string]any)
	require.Equal(t, "arca", group["channel"])
	require.Equal(t, posted["message_id"], group["last_message"].(map[string]any)["id"])
	// The other tenant prefix has no JSON feed (an unknown GET can be the SPA).
	wrong := a.request("GET", "/api/omni/me/mentions", a.token, nil)
	require.NotContains(t, wrong.Body.String(), posted["message_id"])
}

func TestPersonChatWithoutSession(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	const base = "/api/omni/person"
	post := map[string]any{"to": "@enzo", "body": "olá"}
	omniJSON(t, a.request("POST", base+"/messages", a.token, post), 401)
	omniJSON(t, a.request("GET", base+"/people", token, nil), 200)
	sent := omniJSON(t, a.request("POST", base+"/messages", token, post), 200)
	channel := sent["channel"].(string)
	outsider, _, third := omniChatPartner(t, a, "reader@example.com", "reader", "Reader laptop")
	omniJSON(t, a.request("GET", base+"/conversations/"+channel+"/messages", third, nil), 404)
	outsider.Set("role", "readonly")
	require.NoError(t, a.app.Save(outsider))
	omniJSON(t, a.request("POST", base+"/messages", third, post), 403)
	omniJSON(t, a.request("GET", base+"/conversations", other, nil), 200)
	read := omniJSON(t, a.request("GET", base+"/conversations/"+channel+"/messages", other, nil), 200)
	require.Equal(t, "human", read["items"].([]any)[0].(map[string]any)["author_kind"])
	after := omniJSON(t, a.request("GET", base+"/conversations/@enzo/messages?since="+sent["message_id"].(string), token, nil), 200)
	require.Empty(t, after["items"])
	count, err := a.app.CountRecords("mm_agents")
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestPersonSpaceMembership(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, enzoBrowser, other := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	col, err := a.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	p := core.NewRecord(col)
	p.Set("key", "catalog-test")
	p.Set("title", "Catalog test")
	p.Set("status", "active")
	p.Set("synced_at", time.Now())
	require.NoError(t, a.app.Save(p))
	const base = "/api/omni/person"
	call := func(method, path, token string, body any, status int) map[string]any {
		return omniJSON(t, a.request(method, base+path, token, body), status)
	}
	id := call("POST", "/spaces", owner, map[string]string{"project": "catalog-test", "name": "Revisão", "branch": "main"}, 200)["id"].(string)
	space := "/spaces/" + id
	channel := "space:" + id
	history := "/conversations/" + channel + "/messages"
	post := map[string]any{"to": channel, "body": "private to members"}
	require.Len(t, call("GET", "/spaces?project=catalog-test", other, nil, 200)["items"], 1)
	require.Empty(t, call("GET", "/spaces?project=another", other, nil, 200)["items"])
	call("POST", "/messages", other, post, 403)
	sent := call("POST", "/messages", owner, post, 200)
	call("GET", history, other, nil, 403)
	// The old PocketBase list/view paths must not expose space posts.
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_chat_messages/records/"+sent["message_id"].(string), enzoBrowser, nil).Code)
	call("POST", space+"/join", other, nil, 200)
	a.tool(t, other, "register_agent", map[string]any{"session_id": chatSessionEnzoOld, "project_id": "catalog-test", "harness": "pi", "label": "Catalog test session"})
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": chatSessionEnzoOld})
	require.NoError(t, err)
	seen := agent.GetString("last_seen")
	detail := call("GET", space, other, nil, 200)
	members := detail["members"].([]any)
	require.Len(t, members, 2)
	require.Len(t, members[1].(map[string]any)["agents"], 1)
	require.Len(t, call("GET", history, other, nil, 200)["items"], 1)
	post["reply_to"] = sent["message_id"]
	call("POST", "/messages", other, post, 200)
	convos := call("GET", "/conversations", other, nil, 200)
	require.Contains(t, fmt.Sprint(convos), channel)
	call("DELETE", space, other, nil, 403)
	call("POST", space+"/leave", other, nil, 200)
	call("GET", history, other, nil, 403)
	require.NotContains(t, fmt.Sprint(call("GET", "/conversations", other, nil, 200)), channel)
	call("POST", space+"/leave", owner, nil, 409)
	agent, err = a.app.FindRecordById("mm_agents", agent.Id)
	require.NoError(t, err)
	require.Equal(t, seen, agent.GetString("last_seen"))
	p.Set("hidden", true)
	require.NoError(t, a.app.Save(p))
	call("GET", history, owner, nil, 404)
	require.Empty(t, call("GET", "/spaces", owner, nil, 200)["items"])
	p.Set("hidden", false)
	require.NoError(t, a.app.Save(p))
	call("DELETE", space, owner, nil, 200)
	call("GET", space, owner, nil, 404)
	_, err = a.app.FindRecordById("mm_chat_messages", sent["message_id"].(string))
	require.Error(t, err)
}

func TestPersonChatV2(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	col, err := a.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	p := core.NewRecord(col)
	p.Set("key", "catalog-v2")
	p.Set("title", "Catalog V2")
	p.Set("status", "active")
	p.Set("synced_at", time.Now())
	require.NoError(t, a.app.Save(p))

	const base = "/api/omni/person"
	call := func(method, path, token string, body any, status int) map[string]any {
		t.Helper()
		rec := a.request(method, base+path, token, body)
		require.Equal(t, "1", rec.Header().Get("Megamind-Person-API"))
		require.Contains(t, rec.Header().Get("Megamind-Person-Features"), "person_requests")
		return omniJSON(t, rec, status)
	}

	// Secret scan blocks credentials on person chat and person requests.
	secret := "ghp_123456789012345678901234567890123456"
	errMsg := call("POST", "/messages", owner, map[string]any{"to": "#geral", "body": "token " + secret}, 400)
	require.Equal(t, "secret_detected", errMsg["error"].(map[string]any)["code"])
	errReq := call("POST", "/requests", owner, map[string]any{"to": "@enzo", "project_id": "catalog-v2", "title": "Check", "body": secret}, 400)
	require.Equal(t, "secret_detected", errReq["error"].(map[string]any)["code"])

	// Group channel post via #geral + idempotency + reading via #geral.
	reqUUID := "01950000-0000-7000-8000-000000000011"
	g1 := call("POST", "/messages", owner, map[string]any{"to": "#geral", "body": "Oi time!", "request_id": reqUUID}, 200)
	require.Equal(t, "omni", g1["channel"])
	g2 := call("POST", "/messages", owner, map[string]any{"to": "omni", "body": "Oi time!", "request_id": reqUUID}, 200)
	require.Equal(t, g1["message_id"], g2["message_id"])
	groupMsgs := call("GET", "/conversations/%23geral/messages", other, nil, 200)["items"].([]any)
	require.Len(t, groupMsgs, 1)
	require.Equal(t, "Oi time!", groupMsgs[0].(map[string]any)["body"])

	// People presence & branch-scoped agents in spaces.
	a.tool(t, other, "register_agent", map[string]any{"session_id": "01950000-0000-7000-8000-000000000101", "project_id": "desktop", "harness": "desktop", "label": "Enzo Desktop"})
	a.tool(t, other, "register_agent", map[string]any{"session_id": "01950000-0000-7000-8000-000000000102", "project_id": "catalog-v2", "harness": "pi", "label": "Main Branch Agent", "branch": "main"})
	a.tool(t, other, "register_agent", map[string]any{"session_id": "01950000-0000-7000-8000-000000000103", "project_id": "catalog-v2", "harness": "pi", "label": "Feat Branch Agent", "branch": "feat/x"})
	people := call("GET", "/people", owner, nil, 200)["items"].([]any)
	var enzoPerson map[string]any
	for _, raw := range people {
		u := raw.(map[string]any)
		if u["handle"] == "enzo" {
			enzoPerson = u
		}
	}
	require.NotNil(t, enzoPerson)
	require.Equal(t, true, enzoPerson["online"])
	require.Equal(t, true, enzoPerson["app_online"])
	require.Len(t, enzoPerson["agents"].([]any), 2)

	spaceID := call("POST", "/spaces", owner, map[string]string{"project": "catalog-v2", "name": "Main", "branch": "main"}, 200)["id"].(string)
	call("POST", "/spaces/"+spaceID+"/join", other, nil, 200)
	sp := call("GET", "/spaces/"+spaceID, owner, nil, 200)
	spMembers := sp["members"].([]any)
	require.Equal(t, "owner", spMembers[0].(map[string]any)["role"])
	require.Equal(t, "member", spMembers[1].(map[string]any)["role"])
	spAgents := spMembers[1].(map[string]any)["agents"].([]any)
	require.Len(t, spAgents, 1)
	require.Equal(t, "Main Branch Agent", spAgents[0].(map[string]any)["label"])
	require.Equal(t, "main", spAgents[0].(map[string]any)["branch"])

	// Person-initiated request without a live session, linked to space_id, idempotent, merged into DM.
	dmMsg := call("POST", "/messages", owner, map[string]any{"to": "@enzo", "body": "Antes do pedido"}, 200)
	reqKey := "01950000-0000-7000-8000-000000000022"
	created := call("POST", "/requests", owner, map[string]any{
		"to": "@enzo", "project_id": "catalog-v2", "space_id": spaceID,
		"title": "Revisar PR", "body": "Pode revisar o PR 42?", "ttl_hours": 12, "request_id": reqKey,
	}, 200)
	reqID := created["id"].(string)
	require.Equal(t, "sent", created["status"])
	require.Equal(t, "catalog-v2", created["project_id"])
	require.Equal(t, spaceID, created["space_id"])
	require.Equal(t, "enzo", created["to_owner_name"])
	// Idempotent replay returns same request.
	replayed := call("POST", "/requests", owner, map[string]any{
		"to": "@enzo", "project_id": "catalog-v2", "space_id": spaceID,
		"title": "Revisar PR", "body": "Pode revisar o PR 42?", "request_id": reqKey,
	}, 200)
	require.Equal(t, reqID, replayed["id"])

	// Appears in outbox and inbox.
	outbox := omniJSON(t, a.request("GET", "/api/omni/me/requests?box=outbox&status=open", owner, nil), 200)["items"].([]any)
	require.Len(t, outbox, 1)
	require.Equal(t, reqID, outbox[0].(map[string]any)["id"])
	require.Equal(t, spaceID, outbox[0].(map[string]any)["space_id"])

	// Merged into DM conversation in chronological order, and cursor pagination works on ask IDs.
	dm := call("GET", "/conversations/@enzo/messages", owner, nil, 200)["items"].([]any)
	require.Len(t, dm, 2)
	require.Equal(t, dmMsg["message_id"], dm[0].(map[string]any)["id"])
	require.Equal(t, reqID, dm[1].(map[string]any)["id"])
	require.Equal(t, "ask", dm[1].(map[string]any)["kind"])
	askObj := dm[1].(map[string]any)["ask"].(map[string]any)
	require.Equal(t, "Revisar PR", askObj["title"])
	require.Equal(t, "sent", askObj["status"])
	require.Equal(t, spaceID, askObj["space_id"])
	afterAsk := call("GET", "/conversations/@enzo/messages?since="+reqID, owner, nil, 200)["items"].([]any)
	require.Empty(t, afterAsk)

	// One-step human reply (sent -> done with result) succeeds and acks; empty result still conflicts.
	omniJSON(t, a.request("POST", "/api/omni/me/requests/"+reqID+"/reply", other, map[string]any{"status": "done"}), 409)
	replied := omniJSON(t, a.request("POST", "/api/omni/me/requests/"+reqID+"/reply", other, map[string]any{"status": "done", "result": "Revisado e aprovado."}), 200)
	require.Equal(t, "done", replied["status"])
	require.Equal(t, "Revisado e aprovado.", replied["result"])
	rec, err := a.app.FindRecordById("mm_requests", reqID)
	require.NoError(t, err)
	require.False(t, rec.GetDateTime("acked_at").IsZero())

	// Self-request via person API is allowed.
	selfReq := call("POST", "/requests", owner, map[string]any{"to": "@omni-user", "project_id": "catalog-v2", "title": "Self", "body": "Lembrete pro meu agente"}, 200)
	require.Equal(t, a.user.Id, selfReq["to_owner"])
}
