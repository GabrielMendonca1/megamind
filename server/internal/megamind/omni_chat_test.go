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

// TestOmniChatRateLimit covers the 30 posts per minute per author.
func TestOmniChatRateLimit(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "hello", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	for i := range 30 {
		a.tool(t, token, "send_message", map[string]any{"session_id": sessionOne, "to": "#omni",
			"body": fmt.Sprintf("mensagem %d", i), "request_id": omniUUIDn(100 + i)})
	}
	require.Equal(t, "rate_limited", a.toolError(t, token, "send_message", map[string]any{
		"session_id": sessionOne, "to": "#omni", "body": "uma a mais", "request_id": omniUUIDn(200)}))
	// The web surface shares the per-author window.
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni", "body": "pelo site"}), 429)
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
	for _, item := range a.tool(t, token, "list_sessions", map[string]any{})["people"].([]any) {
		handles = append(handles, item.(map[string]any)["handle"].(string))
	}
	return handles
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
	a.tool(t, other, "hello", map[string]any{"session_id": chatSessionEnzoOld, "project_id": "catalog-test", "harness": "pi", "label": "Catalog test session"})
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
	a.tool(t, other, "hello", map[string]any{"session_id": "01950000-0000-7000-8000-000000000101", "project_id": "desktop", "harness": "desktop", "label": "Enzo Desktop"})
	a.tool(t, other, "hello", map[string]any{"session_id": "01950000-0000-7000-8000-000000000102", "project_id": "catalog-v2", "harness": "pi", "label": "Main Branch Agent", "branch": "main"})
	a.tool(t, other, "hello", map[string]any{"session_id": "01950000-0000-7000-8000-000000000103", "project_id": "catalog-v2", "harness": "pi", "label": "Feat Branch Agent", "branch": "feat/x"})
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
