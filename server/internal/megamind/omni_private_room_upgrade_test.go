//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/stretchr/testify/require"
)

const privateRoomChannelsMigration = "zzzzzzzzzzzzzzzzz_private_room_channels.go"

func privateRoomMigration(t *testing.T) *core.Migration {
	t.Helper()
	for _, m := range core.AppMigrations.Items() {
		if m.File == privateRoomChannelsMigration {
			return m
		}
	}
	t.Fatalf("migration %s is not registered", privateRoomChannelsMigration)
	return nil
}

// legacyChatRow stores a message the way a hub before private room channels
// did: on the group channel, with the private room's key in room_id.
func legacyChatRow(t *testing.T, a *omniTestAPI, author *core.Record, room, body string, extra map[string]any) *core.Record {
	t.Helper()
	col, err := a.app.FindCollectionByNameOrId("mm_chat_messages")
	require.NoError(t, err)
	r := core.NewRecord(col)
	r.Set("channel", megamind.Tenant())
	r.Set("author_kind", "agent")
	r.Set("author", author.Id)
	r.Set("author_name", author.GetString("handle"))
	r.Set("project", room)
	r.Set("room_id", room)
	r.Set("body", body)
	r.Set("expires_at", time.Now().Add(24*time.Hour))
	for k, v := range extra {
		r.Set(k, v)
	}
	require.NoError(t, a.app.Save(r))
	return r
}

func legacyWake(t *testing.T, a *omniTestAPI, message *core.Record, recipient, session string) *core.Record {
	t.Helper()
	col, err := a.app.FindCollectionByNameOrId("mm_chat_wakes")
	require.NoError(t, err)
	w := core.NewRecord(col)
	w.Set("message", message.Id)
	w.Set("recipient", recipient)
	w.Set("session", session)
	require.NoError(t, a.app.Save(w))
	return w
}

func listedBodies(t *testing.T, a *omniTestAPI, userToken string) string {
	t.Helper()
	listed := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records?perPage=200", userToken, nil), 200)
	raw, err := json.Marshal(listed["items"])
	require.NoError(t, err)
	return string(raw)
}

// Messages a pre-upgrade hub stored for a private room on the group channel
// move to the owner's private channel: other members lose them through the
// collection rule, the owner keeps them and can reply to them.
func TestOmniPrivateRoomLegacyRowsMigrate(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	member, memberToken, other := omniChatPartner(t, a, "legacy-mate@example.com", "legacymate", "Legacy mate laptop")
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner pane", "agent_protocol": "v7"})
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Mate pane", "agent_protocol": "v7"})

	file, err := filesystem.NewFileFromBytes([]byte("legacy attachment"), "legacy.txt")
	require.NoError(t, err)
	parent := legacyChatRow(t, a, a.user, megamind.SmokeRoom, "legacy-private-parent", map[string]any{"attachments": []any{file}})
	// Browser replies stored only reply_to (no room), v7 replies the thread.
	child := legacyChatRow(t, a, a.user, "", "legacy-private-child", map[string]any{"reply_to": parent.Id})
	grandchild := legacyChatRow(t, a, member, "", "legacy-private-grandchild", map[string]any{"reply_to": child.Id, "request_id": omniUUIDn(9605)})
	threaded := legacyChatRow(t, a, a.user, "", "legacy-private-threaded", map[string]any{"thread_id": "chat:" + parent.Id})
	team := legacyChatRow(t, a, a.user, "mainframe", "legacy-team-message", nil)
	teamReply := legacyChatRow(t, a, member, "", "legacy-team-reply", map[string]any{"reply_to": team.Id})
	// A hidden session's post to the private room was stored with no room.
	hiddenPost := legacyChatRow(t, a, a.user, "", "legacy-private-hidden", map[string]any{"private_session": omniUUIDn(9601)})
	hiddenReply := legacyChatRow(t, a, member, "", "legacy-private-hidden-reply", map[string]any{"reply_to": hiddenPost.Id})
	// Hidden posts from before the room existed, and posts this hub wrote
	// (stamped room_routed), stay on the group channel.
	hiddenBefore := legacyChatRow(t, a, a.user, "", "legacy-team-hidden-before", map[string]any{"private_session": omniUUIDn(9602)})
	_, err = a.app.DB().NewQuery("UPDATE mm_chat_messages SET created = '2000-01-01 00:00:00.000Z' WHERE id = {:id}").Bind(dbx.Params{"id": hiddenBefore.Id}).Execute()
	require.NoError(t, err)
	hiddenRouted := legacyChatRow(t, a, a.user, "", "legacy-team-hidden-routed", map[string]any{"private_session": omniUUIDn(9603), "room_routed": true})
	// The teammate's replay of the reply it wrote before the upgrade.
	_, err = a.app.DB().NewQuery("INSERT INTO mm_v7_send_replays(owner,request_id,message,delivery) VALUES ({:o},{:r},{:m},'{}')").
		Bind(dbx.Params{"o": member.Id, "r": omniUUIDn(9604), "m": "chat:" + grandchild.Id}).Execute()
	require.NoError(t, err)
	replay := map[string]any{"v7": map[string]any{"session_id": sessionTwo, "reply_to": "chat:" + child.Id, "request_id": omniUUIDn(9604), "body": "teammate reply"}}
	require.NotEmpty(t, a.tool(t, other, "send", replay)["message"], "pre-upgrade: the replay returns the reply")
	ownerWake := legacyWake(t, a, parent, a.user.Id, "")
	ownerSessionWake := legacyWake(t, a, parent, "", sessionOne)
	memberWake := legacyWake(t, a, parent, member.Id, "")
	memberSessionWake := legacyWake(t, a, child, "", sessionTwo)
	memberReplyWake := legacyWake(t, a, grandchild, member.Id, "")
	teamWake := legacyWake(t, a, team, member.Id, "")
	teamReplyWake := legacyWake(t, a, teamReply, a.user.Id, "")
	parent, err = a.app.FindRecordById("mm_chat_messages", parent.Id)
	require.NoError(t, err)
	attachments := parent.GetStringSlice("attachments")
	require.Len(t, attachments, 1)

	// The pre-upgrade state: the group rule exposes the rows to the member and
	// the owner's reply lands on another channel than its parent.
	require.Contains(t, listedBodies(t, a, memberToken), "legacy-private-parent")
	reply := map[string]any{"v7": map[string]any{"session_id": sessionOne, "reply_to": "chat:" + parent.Id, "request_id": omniUUIDn(9101), "body": "owner reply"}}
	require.Equal(t, "not_found", a.toolError(t, owner, "send", reply))

	migration := privateRoomMigration(t)
	require.NoError(t, migration.Up(a.app))
	require.NoError(t, migration.Up(a.app), "a second run changes nothing")

	channel := "private:" + a.user.Id + ":" + megamind.SmokeRoom
	for _, id := range []string{parent.Id, child.Id, grandchild.Id, threaded.Id, hiddenPost.Id, hiddenReply.Id} {
		r, err := a.app.FindRecordById("mm_chat_messages", id)
		require.NoError(t, err)
		require.Equal(t, channel, r.GetString("channel"))
		require.Equal(t, a.user.Id, r.GetString("member_a"))
		require.Equal(t, a.user.Id, r.GetString("member_b"))
	}
	moved, err := a.app.FindRecordById("mm_chat_messages", parent.Id)
	require.NoError(t, err)
	require.Equal(t, attachments, moved.GetStringSlice("attachments"))
	movedChild, err := a.app.FindRecordById("mm_chat_messages", child.Id)
	require.NoError(t, err)
	require.Equal(t, parent.Id, movedChild.GetString("reply_to"))
	require.Empty(t, movedChild.GetString("room_id"))
	for _, id := range []string{team.Id, teamReply.Id, hiddenBefore.Id, hiddenRouted.Id} {
		stayed, err := a.app.FindRecordById("mm_chat_messages", id)
		require.NoError(t, err)
		require.Equal(t, megamind.Tenant(), stayed.GetString("channel"))
	}
	for _, w := range []*core.Record{ownerWake, ownerSessionWake, teamWake, teamReplyWake} {
		_, err := a.app.FindRecordById("mm_chat_wakes", w.Id)
		require.NoError(t, err, "wake %s is kept", w.Id)
	}
	for _, w := range []*core.Record{memberWake, memberSessionWake, memberReplyWake} {
		_, err := a.app.FindRecordById("mm_chat_wakes", w.Id)
		require.Error(t, err, "wake %s of another member is gone", w.Id)
	}

	require.NotContains(t, listedBodies(t, a, memberToken), "legacy-private-")
	require.Contains(t, listedBodies(t, a, memberToken), "legacy-team-message")
	require.Contains(t, listedBodies(t, a, memberToken), "legacy-team-reply")
	require.Contains(t, listedBodies(t, a, memberToken), "legacy-team-hidden-before")
	require.Contains(t, listedBodies(t, a, memberToken), "legacy-team-hidden-routed")
	require.Equal(t, "not_found", a.toolError(t, other, "send", replay), "the replay no longer returns a private message")
	// The same through the chat post's own (author, request_id) replay, with
	// no v7 replay entry.
	chatReplay := map[string]any{"v7": map[string]any{"session_id": sessionTwo, "to": "#" + megamind.Tenant(), "request_id": omniUUIDn(9605), "body": "teammate again"}}
	require.Equal(t, "not_found", a.toolError(t, other, "send", chatReplay))
	require.Contains(t, listedBodies(t, a, a.token), "legacy-private-parent")
	sent := a.tool(t, owner, "send", reply)
	require.NotEmpty(t, sent["message"])
	require.Equal(t, "not_found", a.toolError(t, other, "read", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "view": "thread", "id": "chat:" + parent.Id}}))

	// Down leaves the rows private.
	require.NoError(t, migration.Down(a.app))
	r, err := a.app.FindRecordById("mm_chat_messages", parent.Id)
	require.NoError(t, err)
	require.Equal(t, channel, r.GetString("channel"))
}

// A legacy private-room row still on the group channel is never another
// member's channel preview or mention.
func TestOmniPrivateRoomLegacyRowsHiddenFromPreviewAndMentions(t *testing.T) {
	a := newOmniTestAPI(t)
	_, _ = a.enroll(t)
	_, memberToken, other := omniChatPartner(t, a, "preview-mate@example.com", "previewmate", "Preview mate laptop")
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	legacyChatRow(t, a, a.user, "mainframe", "team-visible-preview", nil)
	time.Sleep(5 * time.Millisecond)
	legacyChatRow(t, a, a.user, megamind.SmokeRoom, "secret-legacy-preview @previewmate", map[string]any{"mentions": []string{"previewmate"}})

	channels := omniJSON(t, a.request("GET", "/api/omni/chat/channels", memberToken, nil), 200)
	raw, err := json.Marshal(channels)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret-legacy-preview")
	require.Contains(t, string(raw), "team-visible-preview")

	mentions := omniJSON(t, a.request("GET", "/api/omni/me/mentions", other, nil), 200)
	raw, err = json.Marshal(mentions)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret-legacy-preview")

	// The owner still sees the row in both.
	owned := omniJSON(t, a.request("GET", "/api/omni/chat/channels", a.token, nil), 200)
	raw, err = json.Marshal(owned)
	require.NoError(t, err)
	require.Contains(t, string(raw), "secret-legacy-preview")
}

// A private room key of 63 characters with a 15-character owner id gives an
// 87-character channel; the post must be stored.
func TestOmniPrivateRoomLongKeyChannel(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	key := "r" + strings.Repeat("o", 62)
	require.Len(t, key, 63)
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, key, a.user.Email()))
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner pane", "agent_protocol": "v7"})
	a.tool(t, owner, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": "#" + key, "request_id": omniUUIDn(9201), "body": "long room post"}})
	r, err := a.app.FindFirstRecordByFilter("mm_chat_messages", "body = 'long room post'")
	require.NoError(t, err)
	require.Equal(t, "private:"+a.user.Id+":"+key, r.GetString("channel"))
	require.Len(t, r.GetString("channel"), 87)
}

// A hidden session's post to a private room stays on the room's private
// channel although its own room metadata is not stored.
func TestOmniPrivateRoomHiddenSessionPost(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, memberToken, other := omniChatPartner(t, a, "hidden-mate@example.com", "hiddenmate", "Hidden mate laptop")
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Hidden pane", "agent_protocol": "v7", "hidden": true})
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Mate pane", "agent_protocol": "v7"})
	a.tool(t, owner, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": "#" + megamind.SmokeRoom, "request_id": omniUUIDn(9301), "body": "hidden-private-post"}})
	r, err := a.app.FindFirstRecordByFilter("mm_chat_messages", "body = 'hidden-private-post'")
	require.NoError(t, err)
	require.Equal(t, "private:"+a.user.Id+":"+megamind.SmokeRoom, r.GetString("channel"))
	require.Equal(t, sessionOne, r.GetString("private_session"))
	require.NotContains(t, listedBodies(t, a, memberToken), "hidden-private-post")
	group, err := json.Marshal(a.tool(t, other, "chat_read", map[string]any{"session_id": sessionTwo, "channel": "omni"}))
	require.NoError(t, err)
	require.NotContains(t, string(group), "hidden-private-post")

	// The owner's other session replies to it on the same private channel.
	visibleSession := omniUUIDn(9350)
	omniHello(t, a, owner, map[string]any{"session_id": visibleSession, "label": "Owner pane", "agent_protocol": "v7"})
	a.tool(t, owner, "send", map[string]any{"v7": map[string]any{"session_id": visibleSession, "reply_to": "chat:" + r.Id, "request_id": omniUUIDn(9302), "body": "reply-to-hidden-post"}})
	reply, err := a.app.FindFirstRecordByFilter("mm_chat_messages", "body = 'reply-to-hidden-post'")
	require.NoError(t, err)
	require.Equal(t, r.GetString("channel"), reply.GetString("channel"))
	require.Equal(t, r.Id, reply.GetString("reply_to"))
}

// A send addressed to a private room cannot reply to a group-channel message:
// the reply would land on the group channel.
func TestOmniPrivateRoomAddressConflictsWithReply(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner pane", "agent_protocol": "v7"})
	public := a.tool(t, owner, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": "#mainframe", "request_id": omniUUIDn(9401), "body": "public parent"}})["message"].(map[string]any)
	require.Equal(t, "invalid_request", a.toolError(t, owner, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": "#" + megamind.SmokeRoom, "reply_to": public["id"], "request_id": omniUUIDn(9402), "body": "private-meant-reply"}}))
	count, err := a.app.CountRecords("mm_chat_messages", dbx.HashExp{"body": "private-meant-reply"})
	require.NoError(t, err)
	require.Zero(t, count)

	// The reverse: a catalog room address on a reply to a private post.
	private := a.tool(t, owner, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": "#" + megamind.SmokeRoom, "request_id": omniUUIDn(9403), "body": "private parent"}})["message"].(map[string]any)
	require.Equal(t, "invalid_request", a.toolError(t, owner, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": "#mainframe", "reply_to": private["id"], "request_id": omniUUIDn(9404), "body": "public-meant-reply"}}))
}

// A failed room lookup refuses the post instead of writing it on the group
// channel.
func TestOmniPrivateRoomLookupFailsClosed(t *testing.T) {
	a := newOmniTestAPI(t)
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	channel, code := megamind.OmniChatPostToRoomForTest(a.app, a.user, megamind.SmokeRoom, "routed post")
	require.Empty(t, code)
	require.Equal(t, "private:"+a.user.Id+":"+megamind.SmokeRoom, channel)

	_, err := a.app.DB().NewQuery("ALTER TABLE mm_projects RENAME TO mm_projects_unavailable").Execute()
	require.NoError(t, err)
	channel, code = megamind.OmniChatPostToRoomForTest(a.app, a.user, megamind.SmokeRoom, "unrouted post")
	_, restore := a.app.DB().NewQuery("ALTER TABLE mm_projects_unavailable RENAME TO mm_projects").Execute()
	require.NoError(t, restore)
	require.Equal(t, "upstream_unavailable", code, "posted on %q", channel)
	count, err := a.app.CountRecords("mm_chat_messages", dbx.HashExp{"body": "unrouted post"})
	require.NoError(t, err)
	require.Zero(t, count)
}

// Tasks of a private room are only for its owner: a teammate cannot be
// assigned one, and one assigned before the upgrade stays out of their inbox.
func TestOmniPrivateRoomTaskAssignee(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "task-mate@example.com", "taskmate", "Task mate laptop")
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner pane", "agent_protocol": "v7"})
	open := func(room, body string) map[string]any {
		return map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "open", "room": room, "title": "Task " + body, "body": body, "to": "@taskmate"}}
	}
	require.Equal(t, "forbidden", a.toolError(t, owner, "reply", open(megamind.SmokeRoom, "private-assigned")))

	// Handoff of a private Task to a teammate is refused as well.
	mine := a.tool(t, owner, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "open", "room": megamind.SmokeRoom, "title": "Mine", "body": "mine"}})["task"].(map[string]any)
	claimed := a.tool(t, owner, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "claim", "id": mine["id"], "revision": mine["revision"], "bound_repo": mine["repo"]}})["task"].(map[string]any)
	require.Equal(t, "forbidden", a.toolError(t, owner, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "handoff", "id": claimed["id"], "revision": claimed["revision"], "to": "@taskmate"}}))

	// Two catalog Tasks for the teammate; one is rewritten to the private
	// room as a pre-upgrade hub could have stored it.
	visible := a.tool(t, owner, "reply", open("mainframe", "catalog-task-body"))["task"].(map[string]any)
	legacy := a.tool(t, owner, "reply", open("mainframe", "legacy-private-task-body"))["task"].(map[string]any)
	_, err := a.app.DB().NewQuery("UPDATE mm_requests SET room_id = {:room}, project = {:room} WHERE id = {:id}").
		Bind(dbx.Params{"room": megamind.SmokeRoom, "id": legacy["id"]}).Execute()
	require.NoError(t, err)
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Mate pane", "agent_protocol": "v7"})
	inbox, err := json.Marshal(a.tool(t, other, "read", map[string]any{"session_id": sessionTwo, "cursor": ""}))
	require.NoError(t, err)
	require.Contains(t, string(inbox), "catalog-task-body")
	require.Contains(t, string(inbox), visible["id"].(string))
	require.NotContains(t, string(inbox), "legacy-private-task-body")
}

// An await probe re-reads its caller: a role change or operator_off set while
// the await is held stops it before it returns transcript turns.
func TestOmniAwaitRereadsPrincipal(t *testing.T) {
	a := newOmniTestAPI(t)
	_, deviceID := a.enroll(t)
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	command := func() *core.Record {
		r := core.NewRecord(col)
		r.Set("actor", a.user.Id)
		r.Set("device", deviceID)
		r.Set("kind", "transcript")
		r.Set("status", "done")
		r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "held-transcript-secret"}}})
		require.NoError(t, a.app.Save(r))
		return r
	}
	// Records as the await loaded them when the request started.
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)

	first := command()
	item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, first.Id)
	require.True(t, done)
	require.NotEmpty(t, item["turns"], "control: turns while authorized")
	stamped, err := a.app.FindRecordById("mm_device_commands", first.Id)
	require.NoError(t, err)
	require.False(t, stamped.GetDateTime("transcript_purge_at").IsZero(), "the first read is committed before turns are returned")

	fresh, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	fresh.Set("operator_off", true)
	require.NoError(t, a.app.Save(fresh))
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, command().Id)
	require.True(t, done)
	require.Equal(t, "forbidden", item["state"])
	require.NotContains(t, fmt.Sprint(item), "held-transcript-secret")

	fresh.Set("operator_off", false)
	require.NoError(t, a.app.Save(fresh))
	role, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	role.Set("role", "readonly")
	require.NoError(t, a.app.Save(role))
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, command().Id)
	require.True(t, done)
	require.Equal(t, "forbidden", item["state"])
	require.NotContains(t, fmt.Sprint(item), "held-transcript-secret")
}

// who keeps every owner's sessions however many sessions another owner has.
func TestOmniWhoPerOwnerSessionLimit(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "quiet-mate@example.com", "quietmate", "Quiet mate laptop")
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Quiet pane"})
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Busy pane"})
	omniChatAge(t, a, sessionTwo, 10*time.Minute)
	busy, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
	require.NoError(t, err)
	for i := 0; i < 450; i++ {
		clone := core.NewRecord(busy.Collection())
		clone.Load(busy.FieldsData())
		clone.Id = ""
		clone.Set("session_id", fmt.Sprintf("00000000-0000-4000-9000-%012d", i))
		clone.Set("label", fmt.Sprintf("Busy pane %d", i))
		require.NoError(t, a.app.Save(clone))
	}
	who := a.tool(t, owner, "who", map[string]any{})
	raw, err := json.Marshal(who)
	require.NoError(t, err)
	require.Contains(t, string(raw), sessionTwo)
	require.Equal(t, 100, strings.Count(string(raw), "Busy pane"))
}

// A Task of a private room assigned to a teammate before the upgrade never
// opens a session on the teammate's desktop: a queued command is cancelled
// at delivery and the sweep queues no new one.
func TestOmniPrivateRoomTaskNoDesktopOpen(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	t.Setenv("MEGAMIND_INBOX_OPEN_V2", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, desktop := omniChatPartner(t, a, "desk-mate@example.com", "deskmate", "Desk mate desktop")
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner pane", "agent_protocol": "v7"})
	omniHello(t, a, desktop, map[string]any{"session_id": omniUUIDn(9501), "label": "Desktop session", "harness": "desktop", "features": []string{"inbox_open_v2"}})
	poll := func() []any {
		return omniJSON(t, a.request("GET", "/api/omni/device/commands", desktop, nil), 200)["items"].([]any)
	}
	open := func(body string) string {
		return a.tool(t, owner, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "open", "room": "mainframe", "title": "Title " + body, "body": body, "to": "@deskmate"}})["task"].(map[string]any)["id"].(string)
	}
	queued := func(item string) int {
		n, err := a.app.CountRecords("mm_device_commands", dbx.NewExp("json_extract(args, '$.inbox_item') = {:item} AND status IN ('queued', 'running')", dbx.Params{"item": item}))
		require.NoError(t, err)
		return int(n)
	}
	legacy := open("legacy-private-desk")
	require.Equal(t, 1, queued(legacy), "control: a Task queues an open")
	_, err := a.app.DB().NewQuery("UPDATE mm_requests SET room_id = {:room}, project = {:room} WHERE id = {:id}").
		Bind(dbx.Params{"room": megamind.SmokeRoom, "id": legacy}).Execute()
	require.NoError(t, err)
	// The owner may show the room in their list: hidden is not privacy.
	_, err = a.app.DB().NewQuery("UPDATE mm_projects SET hidden = false WHERE key = {:room}").Bind(dbx.Params{"room": megamind.SmokeRoom}).Execute()
	require.NoError(t, err)
	raw, err := json.Marshal(poll())
	require.NoError(t, err)
	require.NotContains(t, string(raw), "legacy-private-desk")
	require.Zero(t, queued(legacy))
	megamind.OmniSpawnSweepForTest(a.app)
	require.Zero(t, queued(legacy), "the sweep queues no open for it")

	catalog := open("catalog-desk")
	items := poll()
	require.Len(t, items, 1)
	require.Equal(t, catalog, items[0].(map[string]any)["args"].(map[string]any)["inbox_item"])
}

// When the retention write of a transcript read fails, await does not report
// the command ready and returns no turns: on the first read and after expiry.
func TestOmniAwaitRetentionWriteFailure(t *testing.T) {
	a := newOmniTestAPI(t)
	_, deviceID := a.enroll(t)
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	refuse := true
	hook := a.app.OnRecordUpdate("mm_device_commands").BindFunc(func(e *core.RecordEvent) error {
		if refuse {
			return fmt.Errorf("write refused")
		}
		return e.Next()
	})
	t.Cleanup(func() { a.app.OnRecordUpdate("mm_device_commands").Unbind(hook) })
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	for _, purge := range []any{nil, time.Now().Add(-time.Minute)} {
		r := core.NewRecord(col)
		r.Set("actor", a.user.Id)
		r.Set("device", deviceID)
		r.Set("kind", "transcript")
		r.Set("status", "done")
		r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "unretained-transcript"}}})
		if purge != nil {
			r.Set("transcript_purge_at", purge)
		}
		require.NoError(t, a.app.Save(r))
		item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
		require.False(t, done, "purge %v", purge)
		require.NotContains(t, fmt.Sprint(item), "unretained-transcript")
	}
}

// A directory read failure while re-reading the caller is not a denial: the
// probe reports nothing and a later probe retries.
func TestOmniAwaitDirectoryFailureRetries(t *testing.T) {
	a := newOmniTestAPI(t)
	_, deviceID := a.enroll(t)
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	r := core.NewRecord(col)
	r.Set("actor", a.user.Id)
	r.Set("device", deviceID)
	r.Set("kind", "transcript")
	r.Set("status", "done")
	r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "retried-transcript"}}})
	require.NoError(t, a.app.Save(r))
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	t.Setenv("MEGAMIND_MEMBER_GATE", "1")
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_members RENAME TO mm_members_unavailable").Execute()
	require.NoError(t, err)
	item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_members_unavailable RENAME TO mm_members").Execute()
	require.NoError(t, err)
	require.False(t, done, "%v", item)
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	require.True(t, done)
	require.NotEmpty(t, item["turns"])
}

// Rows an older hub writes after the upgrade (a rollback) move at the next
// start, although the migration is already recorded as applied.
func TestOmniPrivateRoomRepairAtStart(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	// No projects file: the restart below must not start a background import.
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	// A group post this hub wrote from the owner's hidden session stays put.
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Hidden pane", "agent_protocol": "v7", "hidden": true})
	a.tool(t, owner, "send", map[string]any{"v7": map[string]any{"session_id": sessionOne, "to": "#" + megamind.Tenant(), "request_id": omniUUIDn(9701), "body": "routed-hidden-group-post"}})
	var applied int
	require.NoError(t, a.app.DB().NewQuery("SELECT count(*) FROM _migrations WHERE file = {:f}").Bind(dbx.Params{"f": privateRoomChannelsMigration}).Row(&applied))
	require.Equal(t, 1, applied)
	rollback := legacyChatRow(t, a, a.user, megamind.SmokeRoom, "rollback-private-post", nil)
	// Restart: the serve hooks run again on the same database.
	restart := func() error {
		router, err := apis.NewRouter(a.app)
		require.NoError(t, err)
		event := &core.ServeEvent{App: a.app, Router: router, Server: &http.Server{}}
		return a.app.OnServe().Trigger(event, func(e *core.ServeEvent) error { return nil })
	}
	// A repair that fails stops the start.
	_, err := a.app.DB().NewQuery("ALTER TABLE mm_chat_wakes RENAME TO mm_chat_wakes_unavailable").Execute()
	require.NoError(t, err)
	failed := restart()
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_chat_wakes_unavailable RENAME TO mm_chat_wakes").Execute()
	require.NoError(t, err)
	require.ErrorContains(t, failed, "private room channel repair")
	r, err := a.app.FindRecordById("mm_chat_messages", rollback.Id)
	require.NoError(t, err)
	require.Equal(t, megamind.Tenant(), r.GetString("channel"))
	require.NoError(t, restart())
	r, err = a.app.FindRecordById("mm_chat_messages", rollback.Id)
	require.NoError(t, err)
	require.Equal(t, "private:"+a.user.Id+":"+megamind.SmokeRoom, r.GetString("channel"))
	group, err := a.app.FindFirstRecordByFilter("mm_chat_messages", "body = 'routed-hidden-group-post'")
	require.NoError(t, err)
	require.Equal(t, megamind.Tenant(), group.GetString("channel"))
}

// A receipt issued for a private room's Task before the upgrade does not
// mark it handled for the teammate it was wrongly assigned to.
func TestOmniPrivateRoomTaskReceiptFenced(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "receipt-mate@example.com", "receiptmate", "Receipt mate laptop")
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner pane", "agent_protocol": "v7"})
	task := a.tool(t, owner, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "open", "room": "mainframe", "title": "Receipt task", "body": "receipt-task-body", "to": "@receiptmate"}})["task"].(map[string]any)
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Mate pane", "agent_protocol": "v7"})
	batch := a.tool(t, other, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	raw, err := json.Marshal(batch)
	require.NoError(t, err)
	require.Contains(t, string(raw), "receipt-task-body", "control: the receipt covers the Task")
	_, err = a.app.DB().NewQuery("UPDATE mm_requests SET room_id = {:room}, project = {:room} WHERE id = {:id}").
		Bind(dbx.Params{"room": megamind.SmokeRoom, "id": task["id"]}).Execute()
	require.NoError(t, err)
	a.tool(t, other, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	r, err := a.app.FindRecordById("mm_requests", task["id"].(string))
	require.NoError(t, err)
	require.True(t, r.GetDateTime("acked_at").IsZero())
	require.True(t, r.GetDateTime("handled_at").IsZero())
}

// A failed read of the caller's user record is not a denial either.
func TestOmniAwaitUserReadFailureRetries(t *testing.T) {
	a := newOmniTestAPI(t)
	_, deviceID := a.enroll(t)
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	r := core.NewRecord(col)
	r.Set("actor", a.user.Id)
	r.Set("device", deviceID)
	r.Set("kind", "transcript")
	r.Set("status", "done")
	r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "user-read-transcript"}}})
	require.NoError(t, a.app.Save(r))
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	_, err = a.app.DB().NewQuery("ALTER TABLE users RENAME TO users_unavailable").Execute()
	require.NoError(t, err)
	item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	_, err = a.app.DB().NewQuery("ALTER TABLE users_unavailable RENAME TO users").Execute()
	require.NoError(t, err)
	require.False(t, done, "%v", item)
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	require.True(t, done)
	require.NotEmpty(t, item["turns"])
}

// A hidden reply belongs to its parent's thread: with two private room
// owners, a guessed room never takes a thread whose room is known.
func TestOmniPrivateRoomRepairKeepsThreadOwner(t *testing.T) {
	a := newOmniTestAPI(t)
	users, err := a.app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	b := core.NewRecord(users)
	b.Set("id", "000000000000000") // sorts before the other owner's id
	b.SetEmail("b-owner@example.com")
	b.SetPassword("password123")
	b.Set("role", "user")
	require.NoError(t, a.app.Save(b))
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, "b-private", b.Email()))
	root := legacyChatRow(t, a, a.user, megamind.SmokeRoom, "a-root", nil)
	hiddenReply := legacyChatRow(t, a, b, "", "b-hidden-reply", map[string]any{"private_session": omniUUIDn(9801), "reply_to": root.Id})
	followUp := legacyChatRow(t, a, a.user, "", "a-follow-up", map[string]any{"reply_to": hiddenReply.Id})
	bTop := legacyChatRow(t, a, b, "", "b-hidden-top", map[string]any{"private_session": omniUUIDn(9802)})
	require.NoError(t, megamind.RepairPrivateRoomChannels(a.app))
	for _, id := range []string{root.Id, hiddenReply.Id, followUp.Id} {
		r, err := a.app.FindRecordById("mm_chat_messages", id)
		require.NoError(t, err)
		require.Equal(t, "private:"+a.user.Id+":"+megamind.SmokeRoom, r.GetString("channel"), id)
	}
	r, err := a.app.FindRecordById("mm_chat_messages", bTop.Id)
	require.NoError(t, err)
	require.Equal(t, "private:"+b.Id+":b-private", r.GetString("channel"))
}

// A hidden reply whose private parent expired before the upgrade cannot be
// told from a group reply, also when the expired parent is further up behind
// a surviving browser reply. Like a hidden top-level post of the owner, the
// owner's reply is kept to the owner's room with the replies under it;
// another member's reply has no owner to go to and is quarantined. Hidden
// replies whose ancestors all survive on the group channel stay there.
func TestOmniPrivateRoomRepairHiddenReplyOfExpiredParent(t *testing.T) {
	a := newOmniTestAPI(t)
	member, memberToken, _ := omniChatPartner(t, a, "expired-mate@example.com", "expiredmate", "Expired mate laptop")
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	parent := legacyChatRow(t, a, a.user, megamind.SmokeRoom, "expired-private-parent", nil)
	thread := "chat:" + parent.Id
	hiddenReply := legacyChatRow(t, a, a.user, "", "legacy-private-orphan-reply", map[string]any{"private_session": omniUUIDn(9811), "reply_to": parent.Id, "thread_id": thread})
	// Deleting a parent with files clears reply_to and keeps the thread.
	threadOnly := legacyChatRow(t, a, a.user, "", "legacy-private-orphan-thread", map[string]any{"private_session": omniUUIDn(9812), "thread_id": thread})
	followUp := legacyChatRow(t, a, member, "", "legacy-private-orphan-follow-up", map[string]any{"reply_to": hiddenReply.Id, "thread_id": thread})
	memberHidden := legacyChatRow(t, a, member, "", "legacy-quarantine-member-reply", map[string]any{"private_session": omniUUIDn(9814), "reply_to": parent.Id, "thread_id": thread})
	// A browser reply stored only reply_to; a hidden reply to it names it as
	// both parent and thread root.
	browser := legacyChatRow(t, a, member, "", "legacy-browser-reply", map[string]any{"reply_to": parent.Id})
	chained := legacyChatRow(t, a, a.user, "", "legacy-private-chained-reply", map[string]any{"private_session": omniUUIDn(9815), "reply_to": browser.Id, "thread_id": "chat:" + browser.Id})
	team := legacyChatRow(t, a, member, "mainframe", "legacy-team-parent", nil)
	teamHidden := legacyChatRow(t, a, a.user, "", "legacy-team-hidden-reply", map[string]any{"private_session": omniUUIDn(9813), "reply_to": team.Id, "thread_id": "chat:" + team.Id})
	teamBrowser := legacyChatRow(t, a, member, "", "legacy-team-browser-reply", map[string]any{"reply_to": team.Id})
	teamChained := legacyChatRow(t, a, a.user, "", "legacy-team-chained-reply", map[string]any{"private_session": omniUUIDn(9816), "reply_to": teamBrowser.Id, "thread_id": "chat:" + teamBrowser.Id})
	teamMemberHidden := legacyChatRow(t, a, member, "", "legacy-team-member-hidden-reply", map[string]any{"private_session": omniUUIDn(9817), "reply_to": teamBrowser.Id, "thread_id": "chat:" + teamBrowser.Id})
	kept := []*core.Record{
		legacyWake(t, a, hiddenReply, a.user.Id, ""),
		legacyWake(t, a, chained, a.user.Id, ""),
		legacyWake(t, a, teamHidden, member.Id, ""),
		legacyWake(t, a, teamChained, member.Id, ""),
		legacyWake(t, a, teamMemberHidden, a.user.Id, ""),
	}
	gone := []*core.Record{
		legacyWake(t, a, hiddenReply, member.Id, ""),
		legacyWake(t, a, followUp, member.Id, ""),
		legacyWake(t, a, memberHidden, a.user.Id, ""),
		legacyWake(t, a, memberHidden, member.Id, ""),
		legacyWake(t, a, chained, member.Id, ""),
	}
	// The parent expires alone, as the chat expiry deletes a text message.
	_, err := a.app.DB().NewQuery("DELETE FROM mm_chat_messages WHERE id = {:id}").Bind(dbx.Params{"id": parent.Id}).Execute()
	require.NoError(t, err)
	require.Contains(t, listedBodies(t, a, memberToken), "legacy-private-orphan-reply")

	require.NoError(t, megamind.RepairPrivateRoomChannels(a.app))
	require.NoError(t, megamind.RepairPrivateRoomChannels(a.app), "a second run changes nothing")

	channel := "private:" + a.user.Id + ":" + megamind.SmokeRoom
	for _, id := range []string{hiddenReply.Id, threadOnly.Id, followUp.Id, chained.Id} {
		r, err := a.app.FindRecordById("mm_chat_messages", id)
		require.NoError(t, err)
		require.Equal(t, channel, r.GetString("channel"), id)
		require.Equal(t, a.user.Id, r.GetString("member_a"))
		require.Equal(t, a.user.Id, r.GetString("member_b"))
	}
	r, err := a.app.FindRecordById("mm_chat_messages", memberHidden.Id)
	require.NoError(t, err)
	require.Equal(t, "quarantine:private-room", r.GetString("channel"))
	require.Empty(t, r.GetString("member_a"))
	require.Empty(t, r.GetString("member_b"))
	// A browser reply carries no sign of the room it answered.
	for _, id := range []string{browser.Id, team.Id, teamHidden.Id, teamBrowser.Id, teamChained.Id, teamMemberHidden.Id} {
		r, err := a.app.FindRecordById("mm_chat_messages", id)
		require.NoError(t, err)
		require.Equal(t, megamind.Tenant(), r.GetString("channel"), id)
	}
	for _, w := range kept {
		_, err := a.app.FindRecordById("mm_chat_wakes", w.Id)
		require.NoError(t, err, "wake %s is kept", w.Id)
	}
	for _, w := range gone {
		_, err := a.app.FindRecordById("mm_chat_wakes", w.Id)
		require.Error(t, err, "wake %s is gone", w.Id)
	}
	listed := listedBodies(t, a, memberToken)
	require.NotContains(t, listed, "legacy-private-")
	require.NotContains(t, listed, "legacy-quarantine-")
	require.Contains(t, listed, "legacy-team-hidden-reply")
	require.Contains(t, listed, "legacy-team-chained-reply")
	require.Contains(t, listed, "legacy-team-member-hidden-reply")
	owned := listedBodies(t, a, a.token)
	require.Contains(t, owned, "legacy-private-orphan-follow-up")
	require.NotContains(t, owned, "legacy-quarantine-")
}

// A message stored in one owner's private room as a reply into another
// owner's private room names two owners. Neither gets it, nor the replies
// under it: they go to the quarantine channel with no member, so only a
// superuser reads them, and lose their wakes. That holds on a hub whose
// tenant (the group channel) has a quarantine-like name.
func TestOmniPrivateRoomRepairConflictingOwners(t *testing.T) {
	for _, tenant := range []string{"omni", "private-conflict", "quarantine"} {
		t.Run(tenant, func(t *testing.T) {
			t.Setenv("MEGAMIND_TENANT", tenant)
			a := newOmniTestAPI(t)
			require.Equal(t, tenant, megamind.Tenant())
			// Users without devices: the device routes are named after the tenant.
			person := func(email string) (*core.Record, string) {
				user, err := beszelTests.CreateUserWithRole(a.app, email, "password123", "user")
				require.NoError(t, err)
				token, err := user.NewAuthToken()
				require.NoError(t, err)
				return user, token
			}
			b, bToken := person("conflict-owner@example.com")
			_, memberToken := person("conflict-mate@example.com")
			require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
			require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, "b-private", b.Email()))
			bRoot := legacyChatRow(t, a, b, "b-private", "b-private-root", nil)
			crossed := legacyChatRow(t, a, a.user, megamind.SmokeRoom, "crossed-reply", map[string]any{"reply_to": bRoot.Id, "thread_id": "chat:" + bRoot.Id})
			crossedFollowUp := legacyChatRow(t, a, b, "", "crossed-follow-up", map[string]any{"reply_to": crossed.Id, "thread_id": "chat:" + bRoot.Id})
			aRoot := legacyChatRow(t, a, a.user, megamind.SmokeRoom, "a-private-root", nil)
			wakes := []*core.Record{
				legacyWake(t, a, crossed, a.user.Id, ""),
				legacyWake(t, a, crossed, b.Id, ""),
				legacyWake(t, a, crossedFollowUp, a.user.Id, ""),
				legacyWake(t, a, crossedFollowUp, b.Id, ""),
			}
			bWake := legacyWake(t, a, bRoot, b.Id, "")

			require.NoError(t, megamind.RepairPrivateRoomChannels(a.app))
			require.NoError(t, megamind.RepairPrivateRoomChannels(a.app), "a second run changes nothing")

			for id, channel := range map[string]string{
				bRoot.Id: "private:" + b.Id + ":b-private",
				aRoot.Id: "private:" + a.user.Id + ":" + megamind.SmokeRoom,
			} {
				r, err := a.app.FindRecordById("mm_chat_messages", id)
				require.NoError(t, err)
				require.Equal(t, channel, r.GetString("channel"))
			}
			for _, id := range []string{crossed.Id, crossedFollowUp.Id} {
				r, err := a.app.FindRecordById("mm_chat_messages", id)
				require.NoError(t, err)
				require.Equal(t, "quarantine:private-room", r.GetString("channel"), id)
				require.NotEqual(t, megamind.Tenant(), r.GetString("channel"))
				require.Empty(t, r.GetString("member_a"))
				require.Empty(t, r.GetString("member_b"))
			}
			for _, w := range wakes {
				_, err := a.app.FindRecordById("mm_chat_wakes", w.Id)
				require.Error(t, err, "wake %s is gone", w.Id)
			}
			_, err := a.app.FindRecordById("mm_chat_wakes", bWake.Id)
			require.NoError(t, err)
			for _, token := range []string{a.token, bToken, memberToken} {
				require.NotContains(t, listedBodies(t, a, token), "crossed-")
			}
			require.Contains(t, listedBodies(t, a, bToken), "b-private-root")
			require.Contains(t, listedBodies(t, a, a.token), "a-private-root")
		})
	}
}

// A failed OAuth grant read while re-reading the caller is retried, not a
// denial.
func TestOmniAwaitOAuthGrantReadFailureRetries(t *testing.T) {
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	a := newOmniTestAPI(t)
	_, err := megamind.SmokeOAuthTokenForTest(a.app, a.user.Email())
	require.NoError(t, err)
	device, err := a.app.FindFirstRecordByFilter("mm_devices", "owner = {:o} && source = 'oauth'", dbx.Params{"o": a.user.Id})
	require.NoError(t, err)
	client, err := a.app.FindRecordById("mm_oauth_clients", device.GetString("oauth_client"))
	require.NoError(t, err)
	grants, err := a.app.FindCollectionByNameOrId("mm_operator_grants")
	require.NoError(t, err)
	grant := core.NewRecord(grants)
	grant.Set("actor", a.user.Id)
	grant.Set("oauth_client_id", client.GetString("client_id"))
	grant.Set("scopes", []string{"read"})
	grant.Set("expires_at", time.Now().Add(time.Hour))
	require.NoError(t, a.app.Save(grant))
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	r := core.NewRecord(col)
	r.Set("actor", a.user.Id)
	r.Set("oauth_client_id", client.GetString("client_id"))
	r.Set("kind", "transcript")
	r.Set("status", "done")
	r.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "oauth-transcript"}}})
	require.NoError(t, a.app.Save(r))
	user, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_operator_grants RENAME TO mm_operator_grants_unavailable").Execute()
	require.NoError(t, err)
	item, done := megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_operator_grants_unavailable RENAME TO mm_operator_grants").Execute()
	require.NoError(t, err)
	require.False(t, done, "%v", item)
	item, done = megamind.OmniAwaitCommandForTest(a.app, user, device, r.Id)
	require.True(t, done)
	require.NotEmpty(t, item["turns"])
}
