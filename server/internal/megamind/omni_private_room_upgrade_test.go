//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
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
	count, err := a.app.CountRecords("items", dbx.HashExp{"body": "unrouted post"})
	require.NoError(t, err)
	require.Zero(t, count)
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
	who := a.tool(t, owner, "list_sessions", map[string]any{})
	raw, err := json.Marshal(who)
	require.NoError(t, err)
	require.Contains(t, string(raw), sessionTwo)
	require.Equal(t, 100, strings.Count(string(raw), "Busy pane"))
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
		r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", id)
		require.NoError(t, err)
		require.Equal(t, "private:"+a.user.Id+":"+megamind.SmokeRoom, r.GetString("channel"), id)
	}
	r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", bTop.Id)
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
		r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", id)
		require.NoError(t, err)
		require.Equal(t, channel, r.GetString("channel"), id)
		require.Equal(t, a.user.Id, r.GetString("member_a"))
		require.Equal(t, a.user.Id, r.GetString("member_b"))
	}
	r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", memberHidden.Id)
	require.NoError(t, err)
	require.Equal(t, "quarantine:private-room", r.GetString("channel"))
	require.Empty(t, r.GetString("member_a"))
	require.Empty(t, r.GetString("member_b"))
	// A browser reply carries no sign of the room it answered.
	for _, id := range []string{browser.Id, team.Id, teamHidden.Id, teamBrowser.Id, teamChained.Id, teamMemberHidden.Id} {
		r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", id)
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
				r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", id)
				require.NoError(t, err)
				require.Equal(t, channel, r.GetString("channel"))
			}
			for _, id := range []string{crossed.Id, crossedFollowUp.Id} {
				r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", id)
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
