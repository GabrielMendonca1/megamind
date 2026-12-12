package megamind

import (
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// omniPrivateRoomQuarantineChannel holds the group-channel messages the
// repair cannot give to exactly one private room owner. It contains a colon,
// so it is never a tenant (the group channel, tenantSlug in config.go), and it
// is not a private room channel; the rows carry no member (empty member_a and
// member_b), so no member reads them, only a superuser.
const omniPrivateRoomQuarantineChannel = "quarantine:private-room"

// omniPrivateRoomMoves selects (id, owner, room) of the group-channel
// messages that belong to a private room, as hubs without private room
// channels stored them. An empty owner and room mean quarantine.
//
// A legacy hidden message is a group-channel message of a hidden session
// with no room and no room_routed stamp: such a hub cleared the room of
// hidden sessions, so a post to a private room cannot be told from a group
// post. A hidden reply is unresolved when, following reply_to and thread_id
// up through the surviving group-channel messages, some reference names a
// message that is not on the group channel (it expired): its thread may have
// been private.
//
// Selected, by rank:
//
//  0. a message with a private room's key in room_id (this hub never writes
//     one to the group channel);
//  1. a legacy hidden message of a private room's owner, created after the
//     room, that is top-level or unresolved: it is kept to the owner's room
//     (a hidden reply whose ancestors all survive belongs to their thread);
//  2. any other unresolved legacy hidden reply on a hub that had a private
//     room before it was written: its owner cannot be guessed, so it is
//     quarantined;
//
// and replies on the group channel to any of these, through reply_to or
// thread_id at any depth, with the rank of what they reply to.
//
// A message takes the rooms of its best rank: known thread ownership is
// never replaced by a guess. When that rank names two different owners (a
// message in one owner's room replying into another's, and its replies), it
// is quarantined instead of going to either owner. Two rooms of the same
// owner resolve to the first key; the owner reads both. A non-hidden reply
// whose private parent expired carries no sign of the room and stays.
const omniPrivateRoomMoves = `WITH RECURSIVE hidden(id, author, created, top) AS (
  SELECT m.id, m.author, m.created, m.reply_to = '' AND m.thread_id = '' FROM mm_chat_messages m
  WHERE m.channel = {:group} AND m.room_routed = FALSE AND m.private_session != '' AND m.room_id = ''
), up(start, id) AS (
  SELECT id, id FROM hidden WHERE NOT top
  UNION
  SELECT up.start, r.id FROM up JOIN mm_chat_messages a ON a.id = up.id JOIN mm_chat_messages r
    ON r.id = a.reply_to OR (substr(a.thread_id, 1, 5) = 'chat:' AND r.id = substr(a.thread_id, 6))
  WHERE r.channel = {:group}
), unresolved(id) AS (
  SELECT DISTINCT up.start FROM up JOIN mm_chat_messages a ON a.id = up.id
  WHERE (a.reply_to != '' AND NOT EXISTS (SELECT 1 FROM mm_chat_messages r WHERE r.id = a.reply_to AND r.channel = {:group}))
    OR (a.thread_id != '' AND NOT EXISTS (SELECT 1 FROM mm_chat_messages r
      WHERE substr(a.thread_id, 1, 5) = 'chat:' AND r.id = substr(a.thread_id, 6) AND r.channel = {:group}))
), moved(id, owner, room, rank) AS (
  SELECT m.id, p.private_owner, p.key, 0 FROM mm_chat_messages m JOIN mm_projects p ON p.key = m.room_id
  WHERE m.channel = {:group} AND m.room_id != '' AND p.private_owner != ''
  UNION
  SELECT h.id, p.private_owner, p.key, 1 FROM hidden h JOIN mm_projects p ON p.private_owner = h.author
  WHERE p.private_owner != '' AND h.created >= p.created AND (h.top OR h.id IN (SELECT id FROM unresolved))
  UNION
  SELECT h.id, '', '', 2 FROM hidden h WHERE h.id IN (SELECT id FROM unresolved)
    AND EXISTS (SELECT 1 FROM mm_projects p WHERE p.private_owner != '' AND p.created <= h.created)
  UNION
  SELECT c.id, moved.owner, moved.room, moved.rank FROM moved JOIN mm_chat_messages c
    ON c.reply_to = moved.id OR c.thread_id = 'chat:' || moved.id
  WHERE c.channel = {:group}
), best(id, rank) AS (
  SELECT id, min(rank) FROM moved GROUP BY id
), target(id, owner, room) AS MATERIALIZED (
  SELECT m.id, CASE WHEN count(DISTINCT m.owner) = 1 THEN min(m.owner) ELSE '' END,
    CASE WHEN count(DISTINCT m.owner) = 1 THEN min(m.room) ELSE '' END
  FROM moved m JOIN best b ON b.id = m.id AND b.rank = m.rank GROUP BY m.id
) `

// RepairPrivateRoomChannels moves the group-channel messages of private
// rooms (omniPrivateRoomMoves) to the room's channel private:<owner>:<room>,
// readable by the owner alone (member_a = member_b = owner), and deletes
// their wake-ups for anyone but the owner. A message with no single owner
// goes to omniPrivateRoomQuarantineChannel with no member, and loses every
// wake-up. Ids, attachments and thread references stay as they are. It runs
// in the upgrade migration and at every start, so rows an older hub wrote
// after the upgrade (a rollback) move too; moved rows are off the group
// channel, so a later run leaves them alone.
func RepairPrivateRoomChannels(app core.App) error {
	return app.RunInTransaction(func(tx core.App) error {
		params := dbx.Params{"group": omniChatChannel(), "quarantine": omniPrivateRoomQuarantineChannel}
		// A wake belongs to its recipient person, or (without one) to the
		// owner of the session it wakes.
		if _, err := tx.DB().NewQuery(omniPrivateRoomMoves + `DELETE FROM mm_chat_wakes AS w WHERE EXISTS (
  SELECT 1 FROM target t WHERE t.id = w.message
    AND NOT (t.owner != '' AND (w.recipient = t.owner OR (w.recipient = '' AND w.session != '' AND EXISTS (
      SELECT 1 FROM mm_agents a WHERE a.session_id = w.session AND a.owner = t.owner)))))`).
			Bind(params).Execute(); err != nil {
			return err
		}
		_, err := tx.DB().NewQuery(omniPrivateRoomMoves + `UPDATE mm_chat_messages
  SET channel = CASE WHEN t.owner = '' THEN {:quarantine} ELSE 'private:' || t.owner || ':' || t.room END,
    member_a = t.owner, member_b = t.owner
  FROM target t WHERE t.id = mm_chat_messages.id`).Bind(params).Execute()
		return err
	})
}
