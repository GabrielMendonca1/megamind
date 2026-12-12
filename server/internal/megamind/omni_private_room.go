package megamind

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// SmokeRoom is the production smoke room key. The prod matrix opens Tasks and
// posts only there, never in a team room (alignment §7).
const SmokeRoom = "megamind-smoke"

// SmokeRepo is the synthetic repository key mapped to the smoke room. Nothing
// is ever fetched from or pushed to it.
const SmokeRepo = "github.com/megamind-smoke/smoke"

var privateRoomKey = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)

// omniRoomVisible reports whether user may see or act in the room: every
// catalog room, and a private room only for its owner.
func omniRoomVisible(r *core.Record, user string) bool {
	owner := r.GetString("private_owner")
	return owner == "" || owner == user
}

// omniPrivateRoomChannel returns the dedicated chat channel for a private room,
// keeping its messages out of the company-wide group channel.
func omniPrivateRoomChannel(owner, room string) string {
	return "private:" + owner + ":" + room
}

// omniPrivateRoomOwner extracts the owner id from a private-room channel name.
func omniPrivateRoomOwner(channel string) (string, bool) {
	owner, _, ok := omniPrivateRoomChannelParts(channel)
	return owner, ok
}

func omniPrivateRoomChannelParts(channel string) (owner, room string, ok bool) {
	rest, ok := strings.CutPrefix(channel, "private:")
	if !ok {
		return "", "", false
	}
	owner, room, ok = strings.Cut(rest, ":")
	if !ok || owner == "" || room == "" {
		return "", "", false
	}
	return owner, room, true
}

// omniPrivateRoomOfChannel returns the private room whose channel holds a
// chat message (false for any other record or channel).
func omniPrivateRoomOfChannel(r *core.Record) (string, bool) {
	if r.Collection().Name != "mm_chat_messages" {
		return "", false
	}
	_, room, ok := omniPrivateRoomChannelParts(r.GetString("channel"))
	return room, ok
}

// omniChatMessageVisible enforces both channel membership and private-room
// ownership (including legacy private-room rows stored on the group channel).
func omniChatMessageVisible(app core.App, message *core.Record, userID string) bool {
	if message == nil || !omniChatChannelMember(message, userID) {
		return false
	}
	if room := message.GetString("room_id"); room != "" {
		ok, err := omniRoomFollowable(app, room, userID)
		if err != nil || !ok {
			return false
		}
	}
	return true
}

// omniHiddenPrivateRoomsSQL returns a SQL subquery matching keys of private
// rooms not owned by the caller bound at userParam.
func omniHiddenPrivateRoomsSQL(userParam string) string {
	return "SELECT key FROM mm_projects WHERE private_owner != '' AND private_owner != {:" + userParam + "}"
}

// omniRoomAssignee refuses a Task assignee who may not see the room: a
// private room's Tasks go to its owner only.
func omniRoomAssignee(room *core.Record, assignee string) *omniFailure {
	if room != nil && !omniRoomVisible(room, assignee) {
		return omniFailHint("forbidden", "This room is private to its owner; only the owner can be assigned its Tasks.")
	}
	return nil
}

// omniVisibleTaskRoomSQL matches tasks whose room the user bound at userParam
// may see (no room, a catalog room or the user's own private room).
func omniVisibleTaskRoomSQL(userParam string) string {
	return "(room_id = '' OR room_id NOT IN (" + omniHiddenPrivateRoomsSQL(userParam) + "))"
}

// omniTaskRoomHidden reports whether item is a Task in a private room that
// user does not own; such a Task never opens a session for that user.
func omniTaskRoomHidden(app core.App, item, user string) (bool, error) {
	var hidden bool
	err := app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM mm_requests r JOIN mm_projects p ON p.key = r.room_id
  WHERE r.id = {:item} AND r.board_state != '' AND r.room_id != '' AND p.private_owner != '' AND p.private_owner != {:user})`).
		Bind(dbx.Params{"item": item, "user": user}).Row(&hidden)
	return hidden, err
}

// omniV7RoomFor is omniV7Room for a caller: another user's private room does
// not exist for them.
func omniV7RoomFor(s omniScope, id string) (*core.Record, *omniFailure) {
	r, f := omniV7Room(s.app, id)
	if f != nil {
		return nil, f
	}
	if s.user == nil || !omniRoomVisible(r, s.user.Id) {
		return nil, omniFail("not_found")
	}
	return r, nil
}

// omniRoomListFilter hides other users' private rooms from room listings.
func omniRoomListFilter(user string, params dbx.Params) string {
	params["roomViewer"] = user
	return "(private_owner = '' || private_owner = {:roomViewer})"
}

// omniEnsurePrivateRoom creates or repairs a private room owned by the user
// with this email. It refuses to take over a catalog room or another user's.
func omniEnsurePrivateRoom(tx core.App, key, email string) error {
	if !privateRoomKey.MatchString(key) {
		return errors.New("invalid room key")
	}
	user, err := tx.FindAuthRecordByEmail("users", strings.TrimSpace(email))
	if err != nil {
		return errors.New("no user with that email")
	}
	col, err := tx.FindCollectionByNameOrId("mm_projects")
	if err != nil {
		return err
	}
	r, err := tx.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": key})
	if err == nil {
		if r.GetString("private_owner") != user.Id {
			return errors.New("room exists and is not this user's private room")
		}
	} else {
		r = core.NewRecord(col)
		r.Set("key", key)
	}
	r.Set("title", "Megamind smoke (private)")
	r.Set("status", "active")
	r.Set("hidden", true)
	r.Set("private_owner", user.Id)
	r.Set("repos", []string{SmokeRepo})
	r.Set("synced_at", time.Now())
	if err := tx.Save(r); err != nil {
		return err
	}
	p := dbx.Params{"k": key, "url": "https://" + SmokeRepo}
	if _, err := tx.DB().NewQuery(`DELETE FROM mm_project_repos WHERE project = {:k}`).Bind(p).Execute(); err != nil {
		return err
	}
	_, err = tx.DB().NewQuery(`INSERT INTO mm_project_repos(project,repo_url) VALUES ({:k}, {:url})`).Bind(p).Execute()
	return err
}

// omniRoomFollowable: a private room is followed only by its owner, whatever
// project a session declares or which follow override it set.
func omniRoomFollowable(app core.App, room, actor string) (bool, error) {
	r, err := app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": room})
	if err != nil {
		return true, nil // not a catalog room: legacy behaviour
	}
	return omniRoomVisible(r, actor), nil
}

// omniHiddenRoomsFilter excludes other users' private rooms from a
// PocketBase filter on room_id (empty when there are none).
func omniHiddenRoomsFilter(app core.App, user string, params dbx.Params) string {
	rows, err := app.FindRecordsByFilter("mm_projects", "private_owner != '' && private_owner != {:u}", "key", 0, 0, dbx.Params{"u": user})
	if err != nil {
		return " && id = ''"
	}
	out := ""
	for i, r := range rows {
		name := "hiddenRoom" + strconv.Itoa(i)
		params[name] = r.GetString("key")
		out += " && room_id != {:" + name + "}"
	}
	return out
}
