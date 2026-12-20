package megamind

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

func omniCollab(app core.App) bool {
	if !omniV7Env("collab_v7") {
		return false
	}
	mode, err := omniRouting(app)
	return err == nil && mode == omniRoutingV7
}

func omniV7Room(app core.App, id string) (*core.Record, *omniFailure) {
	r, err := app.FindFirstRecordByFilter("mm_projects", "key = {:key}", dbx.Params{"key": id})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, omniFail("not_found")
	}
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return r, nil
}

func omniTaskProjection(r *core.Record) map[string]any {
	item := map[string]any{"id": r.Id, "room": r.GetString("room_id"), "repo": r.GetString("repo_key"), "thread": r.GetString("thread_id"),
		"title": r.GetString("title"), "body": r.GetString("body"), "body_provenance": r.GetString("body_provenance"), "state": r.GetString("board_state"), "revision": r.GetInt("revision")}
	if to := r.GetString("to_value"); to != "" && to != "unassigned" {
		if r.GetString("to_kind") == "session" {
			item["to"] = "session:" + to
		} else {
			item["to"] = "actor:pb:" + to
		}
	}
	for _, field := range []string{"claim_session", "result"} {
		if v := r.GetString(field); v != "" {
			item[field] = v
		}
	}
	if r.GetString("result") != "" && r.GetString("result_via") == "oauth" {
		item["result_provenance"] = omniOwnerOAuthProvenance
		item["result_owner_id"] = r.GetString("result_owner_id")
	}
	var refs []map[string]any
	if r.UnmarshalJSONField("refs", &refs) == nil && len(refs) > 0 {
		item["refs"] = refs
	}
	return item
}

// A directed task stays addressed to the chosen session, not the winner
// of the owner's person inbox. Room access is always checked by owner.
type taskAssignee struct{ kind, value, owner string }

func omniV7Follow(s omniScope, v any) (any, *omniFailure) {
	a, ok := v.(map[string]any)
	if !ok || !omniV7KnownKeys(a, "kind", "id", "on") || !omniBool(a["on"]) {
		return nil, omniFail("invalid_request")
	}
	kind, id := omniArgString(a, "kind"), omniArgString(a, "id")
	switch kind {
	case "room":
		if _, f := omniV7RoomFor(s, id); f != nil {
			return nil, f
		}
	case "thread":
		r, f := omniV7RefRecord(s.app, id)
		if f != nil {
			return nil, f
		}
		if r.Collection().Name != "mm_chat_messages" || !omniChatMessageVisible(s.app, r, s.user.Id) {
			return nil, omniFail("not_found")
		}
	case "task":
		r, err := s.app.FindRecordById("mm_requests", id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && r.GetString("board_state") == "" {
			return nil, omniFail("not_found")
		}
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if taskRoom := r.GetString("room_id"); taskRoom != "" {
			if _, f := omniV7RoomFor(s, taskRoom); f != nil {
				return nil, omniFail("not_found")
			}
		}
	default:
		return nil, omniFail("invalid_request")
	}
	_, err := s.app.DB().NewQuery(`INSERT INTO mm_follows(owner,kind,target,on_value) VALUES ({:owner},{:kind},{:target},{:on})
 ON CONFLICT(owner,kind,target) DO UPDATE SET on_value=excluded.on_value`).Bind(dbx.Params{"owner": s.user.Id, "kind": kind, "target": id, "on": a["on"]}).Execute()
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return map[string]any{"follow": a}, nil
}

// Match the sender or the owner of the stored destination before LIMIT/OFFSET.
const omniV7DirectAudience = `(from_owner = {:owner} OR
 (to_kind = 'actor' AND to_value = {:owner}) OR
 (to_kind = 'session' AND to_value IN (SELECT session_id FROM mm_agents WHERE owner = {:owner})) OR
 (to_kind = 'device' AND to_value IN (SELECT id FROM mm_devices WHERE owner = {:owner})))`

func omniReleaseTaskClaims(app core.App, session string, now time.Time) error {
	if !omniCollab(app) {
		return nil
	}
	rows, err := app.FindRecordsByFilter("mm_requests", "board_state = 'claimed' && claim_session = {:session}", "id", 0, 0, dbx.Params{"session": session})
	if err != nil {
		return err
	}
	for _, r := range rows {
		r.Set("board_state", "open")
		r.Set("claim_session", "")
		r.Set("revision", r.GetInt("revision")+1)
		r.Set("acked_at", "")
		r.Set("handled_at", "")
		r.Set("inbox_handled_by_session", "")
		r.Set("updated_at", now)
		if err := app.Save(r); err != nil {
			return err
		}
	}
	return nil
}

func omniV7FollowsEvent(app core.App, agent, message, task *core.Record) (bool, error) {
	actor := agent.GetString("owner")
	room := message.GetString("room_id")
	if room == "" {
		return false, nil
	}
	thread := message.GetString("thread_id")
	if thread == "" {
		thread = "chat:" + message.Id
	}
	p := dbx.Params{"owner": actor, "room": room, "thread": thread, "task": ""}
	if task != nil {
		p["task"] = task.Id
	}
	var on bool
	err := app.DB().NewQuery(`SELECT on_value FROM mm_follows WHERE owner = {:owner}
 AND ((kind = 'task' AND target = {:task}) OR (kind = 'thread' AND target = {:thread}) OR (kind = 'room' AND target = {:room}))
 ORDER BY CASE kind WHEN 'task' THEN 0 WHEN 'thread' THEN 1 ELSE 2 END LIMIT 1`).Bind(p).Row(&on)
	if err == nil {
		if on {
			return omniRoomFollowable(app, room, actor)
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if agent.GetString("project") == room {
		return omniRoomFollowable(app, room, actor)
	}
	if task != nil && (task.GetString("from_owner") == actor || omniAddressed(task.GetString("to_kind"), task.GetString("to_value"), agent.GetString("session_id"), agent.GetString("device"), actor) || task.GetString("claim_session") == agent.GetString("session_id")) {
		return true, nil
	}
	if message.GetString("thread_id") == "" {
		return false, nil
	}
	_, root, _ := strings.Cut(thread, ":")
	p["root"] = root
	var participant bool
	err = app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM mm_chat_messages WHERE author = {:owner} AND (id = {:root} OR thread_id = {:thread}))`).Bind(p).Row(&participant)
	return participant, err
}

// Keep await and intake in agreement on which session should act.
func omniPendingTaskSQL() string {
	return "board_state = 'open' AND acked_at = '' AND " + omniVisibleTaskRoomSQL("owner") + " AND " + omniIntakeMemberFilter("from_owner") +
		" AND ((to_kind = 'session' AND to_value = {:session}) OR (to_kind = 'actor' AND to_value = {:owner} AND " + omniPersonWinnerSQL("mm_requests", "mm_requests", "task", "mm_requests.id", "{:owner}") + " = {:session}))"
}
