//go:build testing

package megamind_test

import (
	"net/http"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"github.com/stretchr/testify/require"
)

// Private room channels: the migration and the start-up repair of rows an
// older hub left on the group channel. Posting into a room was the v7
// envelope's (gone); the rows it left must stay private.

// Legacy private-room rows (parent, replies by reply_to and thread, hidden
// posts) move to the room's private channel with their files and replies;
// team rows, hidden posts from before the room and rows this hub routed
// stay; other members' wakes of the moved rows go; the members' list no
// longer shows them, and a reply to them is not found for the member; the
// migration is re-runnable and its down keeps them private.
// (TestOmniPrivateRoomLegacyRowsMigrate; its v7 replay checks went with the envelope)
func TestPortedPrivateRoomLegacyRowsMigrate(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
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
	child := legacyChatRow(t, a, a.user, "", "legacy-private-child", map[string]any{"reply_to": parent.Id})
	grandchild := legacyChatRow(t, a, member, "", "legacy-private-grandchild", map[string]any{"reply_to": child.Id, "request_id": omniUUIDn(9605)})
	threaded := legacyChatRow(t, a, a.user, "", "legacy-private-threaded", map[string]any{"thread_id": "chat:" + parent.Id})
	team := legacyChatRow(t, a, a.user, "mainframe", "legacy-team-message", nil)
	teamReply := legacyChatRow(t, a, member, "", "legacy-team-reply", map[string]any{"reply_to": team.Id})
	hiddenPost := legacyChatRow(t, a, a.user, "", "legacy-private-hidden", map[string]any{"private_session": omniUUIDn(9601)})
	hiddenReply := legacyChatRow(t, a, member, "", "legacy-private-hidden-reply", map[string]any{"reply_to": hiddenPost.Id})
	hiddenBefore := legacyChatRow(t, a, a.user, "", "legacy-team-hidden-before", map[string]any{"private_session": omniUUIDn(9602)})
	_, err = a.app.DB().NewQuery("UPDATE items SET created = '2000-01-01 00:00:00.000Z' WHERE id = {:id}").Bind(dbx.Params{"id": hiddenBefore.Id}).Execute()
	require.NoError(t, err)
	hiddenRouted := legacyChatRow(t, a, a.user, "", "legacy-team-hidden-routed", map[string]any{"private_session": omniUUIDn(9603), "room_routed": true})
	ownerWake := legacyWake(t, a, parent, a.user.Id, "")
	ownerSessionWake := legacyWake(t, a, parent, "", sessionOne)
	memberWake := legacyWake(t, a, parent, member.Id, "")
	memberSessionWake := legacyWake(t, a, child, "", sessionTwo)
	memberReplyWake := legacyWake(t, a, grandchild, member.Id, "")
	teamWake := legacyWake(t, a, team, member.Id, "")
	teamReplyWake := legacyWake(t, a, teamReply, a.user.Id, "")
	parent, err = megamind.LegacyRecordForTest(a.app, "mm_chat_messages", parent.Id)
	require.NoError(t, err)
	attachments := parent.GetStringSlice("attachments")
	require.Len(t, attachments, 1)
	require.Contains(t, listedBodies(t, a, memberToken), "legacy-private-parent", "pre-upgrade: the group rule exposes it")

	migration := privateRoomMigration(t)
	require.NoError(t, migration.Up(a.app))
	require.NoError(t, migration.Up(a.app), "a second run changes nothing")
	channel := "private:" + a.user.Id + ":" + megamind.SmokeRoom
	for _, id := range []string{parent.Id, child.Id, grandchild.Id, threaded.Id, hiddenPost.Id, hiddenReply.Id} {
		r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", id)
		require.NoError(t, err)
		require.Equal(t, channel, r.GetString("channel"))
		require.Equal(t, a.user.Id, r.GetString("member_a"))
		require.Equal(t, a.user.Id, r.GetString("member_b"))
	}
	moved, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", parent.Id)
	require.NoError(t, err)
	require.Equal(t, attachments, moved.GetStringSlice("attachments"))
	movedChild, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", child.Id)
	require.NoError(t, err)
	require.Equal(t, parent.Id, movedChild.GetString("reply_to"))
	require.Empty(t, movedChild.GetString("room_id"))
	for _, id := range []string{team.Id, teamReply.Id, hiddenBefore.Id, hiddenRouted.Id} {
		stayed, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", id)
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
	for _, body := range []string{"legacy-team-message", "legacy-team-reply", "legacy-team-hidden-before", "legacy-team-hidden-routed"} {
		require.Contains(t, listedBodies(t, a, memberToken), body)
	}
	require.Contains(t, listedBodies(t, a, a.token), "legacy-private-parent")
	require.Equal(t, "not_found", a.sendError(t, other, sessionTwo, map[string]any{"to": "@omni-user", "reply_to": child.Id, "body": "teammate reply", "request_id": omniUUIDn(9604)}))
	require.NoError(t, migration.Down(a.app))
	r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", parent.Id)
	require.NoError(t, err)
	require.Equal(t, channel, r.GetString("channel"), "down leaves the rows private")
}

// The start-up repair moves a private-room row that reappeared on the group
// channel (a rollback) to the room; a repair that fails stops the start; a
// group post of the owner stays on the group channel.
// (TestOmniPrivateRoomRepairAtStart)
func TestPortedPrivateRoomRepairAtStart(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, megamind.SmokeRoom, a.user.Email()))
	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner pane", "agent_protocol": "v7"})
	group := a.send(t, owner, sessionOne, map[string]any{"to": "#" + megamind.Tenant(), "body": "routed-group-post", "request_id": omniUUIDn(9701)})
	var applied int
	require.NoError(t, a.app.DB().NewQuery("SELECT count(*) FROM _migrations WHERE file = {:f}").Bind(dbx.Params{"f": privateRoomChannelsMigration}).Row(&applied))
	require.Equal(t, 1, applied)
	rollback := legacyChatRow(t, a, a.user, megamind.SmokeRoom, "rollback-private-post", nil)
	restart := func() error {
		router, err := apis.NewRouter(a.app)
		require.NoError(t, err)
		event := &core.ServeEvent{App: a.app, Router: router, Server: &http.Server{}}
		return a.app.OnServe().Trigger(event, func(e *core.ServeEvent) error { return nil })
	}
	_, err := a.app.DB().NewQuery("ALTER TABLE mm_chat_wakes RENAME TO mm_chat_wakes_unavailable").Execute()
	require.NoError(t, err)
	failed := restart()
	_, err = a.app.DB().NewQuery("ALTER TABLE mm_chat_wakes_unavailable RENAME TO mm_chat_wakes").Execute()
	require.NoError(t, err)
	require.ErrorContains(t, failed, "private room channel repair")
	r, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", rollback.Id)
	require.NoError(t, err)
	require.Equal(t, megamind.Tenant(), r.GetString("channel"))
	require.NoError(t, restart())
	r, err = megamind.LegacyRecordForTest(a.app, "mm_chat_messages", rollback.Id)
	require.NoError(t, err)
	require.Equal(t, "private:"+a.user.Id+":"+megamind.SmokeRoom, r.GetString("channel"))
	stayed, err := megamind.LegacyRecordForTest(a.app, "mm_chat_messages", group["id"].(string))
	require.NoError(t, err)
	require.Equal(t, megamind.Tenant(), stayed.GetString("channel"))
}
