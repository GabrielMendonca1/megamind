package megamind

import (
	"crypto/hmac"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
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

func omniRoomProjection(r *core.Record) map[string]any {
	id := r.GetString("key")
	repos := omniStringList(r, "repos")
	if repos == nil {
		repos = []string{}
	}
	return map[string]any{"id": id, "repos": repos, "channel": "#" + id}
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

func omniV7Task(s omniScope, agent *core.Record, a map[string]any) (any, *omniFailure) {
	op := omniArgString(a, "op")
	oauth := s.device.GetString("source") == "oauth"
	if agent.GetBool("hidden") {
		return nil, omniFail("forbidden")
	}
	if f := omniV7Scan(a, nil); f != nil {
		return nil, f
	}
	var task *core.Record
	now := time.Now()
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		if oauth && !omniOwnerOAuthSession(s, agent) {
			return omniFail("forbidden")
		}
		if op == "open" {
			var f *omniFailure
			task, f = omniV7TaskOpen(s, agent, a, now)
			if f != nil {
				return f
			}
			return omniTaskBoardDigest(s, task)
		}
		keys := []string{"session_id", "op", "id", "revision"}
		switch op {
		case "claim":
			keys = append(keys, "bound_repo")
		case "handoff":
			keys = append(keys, "to")
		case "done":
			keys = append(keys, "result", "refs")
		case "drop":
		default:
			return omniFail("invalid_request")
		}
		if !omniV7KnownKeys(a, keys...) || !omniArgRecordID(a["id"]) || !omniInt(1, 2147483647)(a["revision"]) {
			return omniFail("invalid_request")
		}
		r, err := tx.FindRecordById("mm_requests", omniArgString(a, "id"))
		if errors.Is(err, sql.ErrNoRows) {
			return omniFail("not_found")
		}
		if err != nil {
			return err
		}
		state := r.GetString("board_state")
		if state == "" {
			return omniFail("not_found")
		}
		var roomRec *core.Record
		if taskRoom := r.GetString("room_id"); taskRoom != "" {
			var f *omniFailure
			if roomRec, f = omniV7RoomFor(s, taskRoom); f != nil {
				return omniFail("not_found")
			}
		}
		rev := r.GetInt("revision")
		if rev != omniArgInt(a, "revision", 0) || state == "done" || state == "dropped" || state == "expired" {
			return omniFail("conflict")
		}
		session := agent.GetString("session_id")
		claimant := r.GetString("claim_session") == session
		switch op {
		case "claim":
			if state != "open" {
				return omniFail("conflict")
			}
			if (!oauth && !omniEligibleInboxSession(agent, now)) || a["bound_repo"] != r.GetString("repo_key") || r.GetString("to_value") != "unassigned" && !omniAddressed(r.GetString("to_kind"), r.GetString("to_value"), session, s.device.Id, s.user.Id) {
				return omniFail("forbidden")
			}
			r.Set("board_state", "claimed")
			r.Set("claim_session", session)
		case "drop":
			if !claimant && r.GetString("from_owner") != s.user.Id {
				return omniFail("forbidden")
			}
			r.Set("board_state", "dropped")
		case "done":
			if !claimant {
				return omniFail("forbidden")
			}
			if !omniArgResult(a["result"]) {
				return omniFail("invalid_request")
			}
			refs, f := omniV7Refs(s, a["refs"])
			if f != nil {
				return f
			}
			r.Set("result", a["result"])
			r.Set("result_owner_id", s.user.Id)
			r.Set("result_via", omniSenderVia(s.device))
			r.Set("refs", refs)
			r.Set("board_state", "done")
		case "handoff":
			if !claimant {
				return omniFail("forbidden")
			}
			to, f := omniV7Assignee(s, a["to"], r.GetString("room_id"), now)
			if f != nil {
				return f
			}
			if f := omniRoomAssignee(roomRec, to.owner); f != nil {
				return f
			}
			if to.kind == "actor" && to.value != r.GetString("to_value") {
				if f := omniAdmitPersonItem(tx, to.owner, r); f != nil {
					return f
				}
			}
			r.Set("to_kind", to.kind)
			r.Set("to_value", to.value)
			r.Set("acked_at", "")
			r.Set("handled_at", "")
			r.Set("inbox_handled_by_session", "")
			r.Set("claim_session", "")
			r.Set("board_state", "open")
		}
		r.Set("revision", rev+1)
		r.Set("updated_at", now)
		if err := tx.Save(r); err != nil {
			return err
		}
		if op == "handoff" {
			if f := omniCheckSelfDestination(tx, r, now); f != nil {
				return f
			}
		}
		task = r
		return omniTaskBoardDigest(s, r)
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return map[string]any{"task": omniTaskProjection(task)}, nil
}

// A directed task stays addressed to the chosen session, not the winner
// of the owner's person inbox. Room access is always checked by owner.
type taskAssignee struct{ kind, value, owner string }

func omniV7Assignee(s omniScope, v any, room string, now time.Time) (taskAssignee, *omniFailure) {
	address, _ := v.(string)
	target, f := omniResolve(s, strings.TrimPrefix(address, "session:"))
	if f != nil {
		return taskAssignee{}, f
	}
	if strings.HasPrefix(address, "session:") && target.kind != "session" {
		return taskAssignee{}, omniFail("invalid_request")
	}
	switch target.kind {
	case "person":
		return taskAssignee{"actor", target.user.Id, target.user.Id}, nil
	case "device":
		agent, err := omniFindDeviceSession(s.app, target.deviceID, room, now, true, true)
		if err != nil {
			return taskAssignee{}, omniFail("upstream_unavailable")
		}
		target.agent = agent
	case "session":
	default:
		return taskAssignee{}, omniFail("invalid_request")
	}
	if target.agent == nil || !omniEligibleInboxSession(target.agent, now) || omniChatIsDesktop(target.agent) {
		return taskAssignee{}, omniFail("no_active_session")
	}
	return taskAssignee{"session", target.agent.GetString("session_id"), target.agent.GetString("owner")}, nil
}

func omniV7TaskOpen(s omniScope, agent *core.Record, a map[string]any, now time.Time) (*core.Record, *omniFailure) {
	if !omniV7KnownKeys(a, "op", "session_id", "room", "title", "body", "repo", "to", "thread", "turn_origin", "prompt_parts", "include_user_request") || !omniArgTitle(a["title"]) || !omniArgBody(a["body"]) {
		return nil, omniFail("invalid_request")
	}
	room := omniArgString(a, "room")
	if !omniArgID(room) {
		return nil, omniFail("invalid_request")
	}
	roomRec, f := omniV7RoomFor(s, room)
	if f != nil {
		return nil, f
	}
	repo, f := omniProjectRepo(s.app, room, omniArgString(a, "repo"), agent.GetString("repo_key"))
	if f != nil {
		return nil, f
	}
	if repo == "" {
		return nil, omniFail("invalid_request")
	}
	parts, body, f := omniV7SendParts(s, agent, a)
	if f != nil {
		return nil, f
	}
	if agent.GetString("agent_protocol") != "v7" && a["turn_origin"] != nil {
		return nil, omniFail("forbidden")
	}
	to := taskAssignee{kind: "actor", value: "unassigned"}
	if a["to"] != nil {
		to, f = omniV7Assignee(s, a["to"], room, now)
		if f != nil {
			return nil, f
		}
		if f := omniRoomAssignee(roomRec, to.owner); f != nil {
			return nil, f
		}
	}
	thread := omniArgString(a, "thread")
	if thread != "" {
		root, f := omniV7RefRecord(s.app, thread)
		if f != nil {
			return nil, f
		}
		if root.Collection().Name != "mm_chat_messages" || !omniChatMessageVisible(s.app, root, s.user.Id) || root.GetString("room_id") != room || root.GetString("thread_id") != "" {
			return nil, omniFail("not_found")
		}
	} else {
		author := omniChatAuthor{user: s.user, device: s.device, kind: "agent", session: agent.GetString("session_id"), label: agent.GetString("label"), project: room,
			v7: &omniV7Metadata{parts: parts, room: room, repo: repo, operator: s.device.GetString("source") == "oauth", excludeMentions: true, suppressWake: true}}
		posted, f := omniChatPostTx(s.app, author, omniChatChannel(), omniChatChannel(), body, "", "", "", nil)
		if f != nil {
			return nil, f
		}
		thread = "chat:" + omniArgString(posted, "message_id")
	}
	c, err := s.app.FindCollectionByNameOrId("mm_requests")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	r := core.NewRecord(c)
	fields := map[string]any{"from_session": agent.GetString("session_id"), "from_device": s.device.Id, "from_owner": s.user.Id, "from_owner_name": omniOwnerName(s.user), "from_via": omniSenderVia(s.device),
		"to_kind": to.kind, "to_value": to.value, "project": room, "room_id": room, "repo_key": repo, "thread_id": thread, "title": a["title"], "body": body, "parts": parts,
		"board_state": "open", "revision": 1, "status": "sent", "request_id": uuid.NewString(), "expires_at": now.Add(400 * 24 * time.Hour), "updated_at": now}
	for field, value := range fields {
		r.Set(field, value)
	}
	provenance := "data"
	if len(parts) > 0 {
		provenance = omniArgString(parts[0], "provenance")
	}
	r.Set("body_provenance", provenance)
	if to.kind == "actor" && to.owner != "" {
		if f := omniAdmitPersonItem(s.app, to.owner, r); f != nil {
			return nil, f
		}
	}
	if err := s.app.Save(r); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if f := omniCheckSelfDestination(s.app, r, now); f != nil {
		return nil, f
	}
	return r, nil
}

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

func omniV7OpaquePage(s omniScope, session, selector string, offset int) string {
	p := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%d", offset))
	return p + "." + base64.RawURLEncoding.EncodeToString(omniReceiptMAC(s, session, "v7page\x00"+selector+"\x00"+p))
}

func omniV7PageOffset(s omniScope, session, selector, token string) (int, bool) {
	if token == "" {
		return 0, true
	}
	p, _, ok := strings.Cut(token, ".")
	if !ok {
		return 0, false
	}
	b, e := base64.RawURLEncoding.DecodeString(p)
	if e != nil {
		return 0, false
	}
	var n int
	if _, e := fmt.Sscanf(string(b), "%d", &n); e != nil || n < 0 {
		return 0, false
	}
	return n, hmac.Equal([]byte(token), []byte(omniV7OpaquePage(s, session, selector, n)))
}

func omniV7InboxToken(s omniScope, session string, k omniInboxKey) string {
	raw, _ := json.Marshal(k)
	p := base64.RawURLEncoding.EncodeToString(raw)
	return p + "." + base64.RawURLEncoding.EncodeToString(omniReceiptMAC(s, session, "v7inbox\x00"+p))
}

func omniV7InboxCursor(s omniScope, session, token string) (omniInboxKey, bool) {
	var k omniInboxKey
	if token == "" {
		return k, true
	}
	p, sig, ok := strings.Cut(token, ".")
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if !ok || err != nil || !hmac.Equal(got, omniReceiptMAC(s, session, "v7inbox\x00"+p)) {
		return k, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil || json.Unmarshal(raw, &k) != nil {
		return k, false
	}
	return k, true
}

// omniV7Sessionless reports a v7 call that reads only what the account sees:
// who and the room, thread and board views. Like legacy who, it needs no
// presence, so a client calling before its hello, a personal pane or an OAuth
// connector is not refused for lacking a session.
func omniV7Sessionless(name string, a map[string]any) bool {
	if _, present := a["session_id"]; present {
		return false
	}
	if name == "who" {
		return true
	}
	view := omniArgString(a, "view")
	return name == "read" && view != "" && view != "inbox"
}

func omniV7CollabTool(s omniScope, name string, raw any) (any, *omniFailure) {
	a, ok := raw.(map[string]any)
	if !ok || !omniCollab(s.app) {
		return nil, omniFail("invalid_request")
	}
	var agent *core.Record
	if !omniV7Sessionless(name, a) {
		if !omniArgUUID(a["session_id"]) {
			return nil, omniFailReason("session_required")
		}
		var f *omniFailure
		if agent, f = omniSession(s, omniArgString(a, "session_id")); f != nil {
			return nil, f
		}
	}
	if name == "reply" {
		return omniV7Task(s, agent, a)
	}
	if !omniV7KnownKeys(a, "session_id", "view", "id", "room", "limit", "next") || a["limit"] != nil && !omniInt(1, 50)(a["limit"]) {
		return nil, omniFail("invalid_request")
	}
	view, id := omniArgString(a, "view"), omniArgString(a, "id")
	limit := omniArgInt(a, "limit", 25)
	if name == "who" {
		view, id = "who", omniArgString(a, "room")
	}
	if view == "thread" {
		id = omniV7TypedRef(s.app, id)
	}
	selector := view + ":" + id
	session := ""
	if agent != nil {
		session = agent.GetString("session_id")
	}
	if view == "inbox" {
		if id != "" {
			return nil, omniFail("invalid_request")
		}
		page, ok := omniV7InboxCursor(s, session, omniArgString(a, "next"))
		if !ok {
			return nil, omniFail("invalid_request")
		}
		items, next, f := omniInboxPage(s, agent, limit+1, false, true, &page)
		if f != nil {
			return nil, f
		}
		out := map[string]any{"items": items}
		if next.At != "" {
			out["next"] = omniV7InboxToken(s, session, next)
		}
		return out, nil
	}
	offset, ok := omniV7PageOffset(s, session, selector, omniArgString(a, "next"))
	if !ok {
		return nil, omniFail("invalid_request")
	}
	var items []map[string]any
	var rows []*core.Record
	var err error
	p := dbx.Params{"id": id, "owner": s.user.Id, "channel": omniChatChannel(), "now": omniDate(time.Now())}
	audience := `(channel = {:channel} || member_a = {:owner} || member_b = {:owner})`
	switch view {
	case "rooms":
		if id != "" {
			return nil, omniFail("invalid_request")
		}
		rows, err = s.app.FindRecordsByFilter("mm_projects", omniRoomListFilter(s.user.Id, p), "key", limit+1, offset, p)
		for _, r := range rows {
			items = append(items, omniRoomProjection(r))
		}
	case "room", "thread":
		table := "mm_chat_messages"
		filter := audience + " && expires_at > {:now} && "
		if view == "room" {
			if _, f := omniV7RoomFor(s, id); f != nil {
				return nil, f
			}
			filter += "room_id != '' && room_id = {:id} && thread_id = ''"
		} else {
			root, f := omniV7RefRecord(s.app, id)
			if f != nil {
				return nil, f
			}
			switch root.Collection().Name {
			case "mm_chat_messages":
				if !omniChatMessageVisible(s.app, root, s.user.Id) {
					return nil, omniFail("not_found")
				}
			case "mm_messages", "mm_requests":
				// A request thread holds the direct replies to it.
				if !omniReplyParticipant(s, root) {
					return nil, omniFail("not_found")
				}
				table = "mm_messages"
				filter = omniV7DirectAudience + " AND expires_at > {:now} AND "
			default:
				return nil, omniFail("not_found")
			}
			filter += "(id = {:raw} OR (thread_id != '' AND thread_id = {:id}))"
			p["raw"] = root.Id
		}
		// A room reads from the newest message back; a thread in order.
		order := []string{"created", "id"}
		if view == "room" {
			order = []string{"created DESC", "id DESC"}
		}
		err = s.app.RecordQuery(table).Where(dbx.NewExp(omniInboxSQL(filter), p)).OrderBy(order...).Limit(int64(limit + 1)).Offset(int64(offset)).All(&rows)
		for _, r := range rows {
			items = append(items, omniV7Message(r))
		}
	case "board":
		// Without a room the board lists the Tasks of every room the caller may see.
		filter := "board_state != ''" + omniHiddenRoomsFilter(s.app, s.user.Id, p)
		if id != "" {
			if _, f := omniV7RoomFor(s, id); f != nil {
				return nil, f
			}
			filter = "room_id = {:id} && " + filter
		}
		rows, err = s.app.FindRecordsByFilter("mm_requests", filter, "room_id,board_state,id", limit+1, offset, p)
		for _, r := range rows {
			items = append(items, omniTaskProjection(r))
		}
	case "who":
		result, f := omniToolWho(s, map[string]any{"project_id": id})
		if f != nil {
			return nil, f
		}
		for _, person := range result.(map[string]any)["people"].([]map[string]any) {
			handle := person["handle"]
			sessions := person["sessions"].([]map[string]any)
			if len(sessions) == 0 {
				items = append(items, map[string]any{"company": Tenant(), "actor": handle})
			}
			for _, a := range sessions {
				items = append(items, map[string]any{"company": Tenant(), "actor": handle, "activity": map[string]any{"session": a["session_id"], "actor": handle, "label": a["label"], "room": a["project_id"], "status": a["status"], "status_since": a["status_since"], "last_seen": a["last_seen"]}})
			}
		}
		// A total order (actor, then session): pages never repeat or skip a
		// session whose presence changed between two calls.
		key := func(item map[string]any) string {
			session := ""
			if activity, ok := item["activity"].(map[string]any); ok {
				session = fmt.Sprint(activity["session"])
			}
			return fmt.Sprint(item["actor"]) + "\x00" + session
		}
		sort.SliceStable(items, func(i, j int) bool { return key(items[i]) < key(items[j]) })
		items = items[min(offset, len(items)):]
	default:
		return nil, omniFail("invalid_request")
	}
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if items == nil {
		items = []map[string]any{}
	}
	response := map[string]any{"items": items[:min(limit, len(items))]}
	if len(items) > limit {
		response["next"] = omniV7OpaquePage(s, session, selector, offset+limit)
	}
	return response, nil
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

func omniTaskBoardDigest(s omniScope, task *core.Record) error {
	if task.GetString("to_value") != "unassigned" {
		return nil
	}
	_, id, _ := strings.Cut(task.GetString("thread_id"), ":")
	root, err := s.app.FindRecordById("mm_chat_messages", id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if root.GetString("channel") != omniChatChannel() {
		return nil
	}
	_, err = omniChatWake(s.app, root, omniChatAuthor{user: s.user, device: s.device, project: root.GetString("project"), v7: &omniV7Metadata{digestTask: task}}, nil, nil, nil)
	return err
}

// Keep await and intake in agreement on which session should act.
func omniPendingTaskSQL() string {
	return "board_state = 'open' AND acked_at = '' AND " + omniVisibleTaskRoomSQL("owner") + " AND " + omniIntakeMemberFilter("from_owner") +
		" AND ((to_kind = 'session' AND to_value = {:session}) OR (to_kind = 'actor' AND to_value = {:owner} AND " + omniPersonWinnerSQL("mm_requests", "mm_requests", "task", "mm_requests.id", "{:owner}") + " = {:session}))"
}
