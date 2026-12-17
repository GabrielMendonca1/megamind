package megamind

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Event log for MCP Events (io.modelcontextprotocol/events, SEP-3415). The
// broker serves the protocol; the hub only records what happened, in commit
// order, and answers megamind/events with the rows the caller may see.
//
// Each row carries the minimum to identify and triage a change (ids, who, a
// short title, a state). The content stays behind the usual tools. Access is
// decided when the row is read, never when it is written: a caller who lost a
// room, a Space or a session stops receiving its events at the next read.
//
// Kinds:
//   session.turn_finished  a session went from working to idle
//   session.status         opened, closed, stalled (working, no heartbeat),
//                          lost (no heartbeat at all), resumed
//   inbox.message          a direct message, request or chat mention/DM to a person
//   request.updated        a request changed status (sender and recipient)
//   task.updated           a board Task changed state (room)
//   space.post             a post in a Space (members)

const (
	omniEventRetention = 7 * 24 * time.Hour
	omniEventScan      = 500
	omniEventLimit     = 200
	omniEventWaitMax   = 20 * time.Second
	omniEventTitle     = 120
	// A working session whose heartbeats stopped this long ago is stalled; an
	// idle one past the idle window is lost.
	omniEventStalledAfter = omniActiveWindow
	omniEventLostAfter    = omniIdleWindow
)

const (
	omniEventsFeature = "events_feed_v1"
	omniEventsMethod  = "megamind/events"
)

type omniEventLog struct {
	mu      sync.Mutex
	changed chan struct{}
	// Sessions the sweep marked stalled or lost; the next heartbeat resumes them.
	down map[string]string
}

var eventLog = &omniEventLog{changed: make(chan struct{}), down: map[string]string{}}

type omniEventRow struct {
	kind, session, owner, room, space, ref, dedupe string
	audience                                       []string
	private                                        bool
	data                                           map[string]any
}

func (l *omniEventLog) wake() {
	l.mu.Lock()
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
}

func (l *omniEventLog) waiter() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed
}

func (l *omniEventLog) add(app core.App, row omniEventRow) {
	data, err := json.Marshal(row.data)
	if err != nil {
		return
	}
	var dedupe any
	if row.dedupe != "" {
		dedupe = row.dedupe
	}
	private := 0
	if row.private {
		private = 1
	}
	_, err = app.DB().NewQuery(`INSERT OR IGNORE INTO mm_event_log(at,kind,session,owner,room,space,audience,private,ref,dedupe,data)
   VALUES({:at},{:kind},{:session},{:owner},{:room},{:space},{:audience},{:private},{:ref},{:dedupe},{:data})`).Bind(dbx.Params{
		"at": time.Now().UnixMilli(), "kind": row.kind, "session": row.session, "owner": row.owner, "room": row.room, "space": row.space,
		"audience": strings.Join(row.audience, ","), "private": private, "ref": row.ref, "dedupe": dedupe, "data": string(data),
	}).Execute()
	if err != nil {
		app.Logger().Warn("event log write failed", "kind", row.kind, "error", err)
		return
	}
	l.wake()
}

// --- writers ---

func omniEventSessionVisible(agent *core.Record) bool {
	return agent.GetString("harness") != "mcp" && !omniChatIsDesktop(agent)
}

func omniEventSession(agent *core.Record, kind, state string) omniEventRow {
	return omniEventRow{kind: kind, session: agent.GetString("session_id"), owner: agent.GetString("owner"), room: agent.GetString("project"),
		private: agent.GetBool("hidden"), ref: agent.GetString("session_id"),
		data: map[string]any{
			"session_id": agent.GetString("session_id"), "label": omniTruncateRunes(agent.GetString("label"), omniEventTitle),
			"harness": agent.GetString("harness"), "owner_id": agent.GetString("owner"), "owner_name": agent.GetString("owner_name"),
			"room": agent.GetString("project"), "state": state,
		}}
}

func (l *omniEventLog) sessionCreated(app core.App, agent *core.Record) {
	if !omniEventSessionVisible(agent) {
		return
	}
	l.add(app, omniEventSession(agent, "session.status", "opened"))
}

func (l *omniEventLog) sessionUpdated(app core.App, agent *core.Record) {
	if !omniEventSessionVisible(agent) {
		return
	}
	before := agent.Original()
	id := agent.GetString("session_id")
	switch {
	case !before.GetBool("closed") && agent.GetBool("closed"):
		l.forget(id)
		l.add(app, omniEventSession(agent, "session.status", "closed"))
		return
	case before.GetBool("closed") && !agent.GetBool("closed"):
		l.forget(id)
		l.add(app, omniEventSession(agent, "session.status", "opened"))
	case agent.GetDateTime("last_seen").Time().After(before.GetDateTime("last_seen").Time()) && l.forget(id) != "":
		l.add(app, omniEventSession(agent, "session.status", "resumed"))
	}
	if !agent.GetBool("closed") && !before.GetBool("idle") && agent.GetBool("idle") {
		row := omniEventSession(agent, "session.turn_finished", "idle")
		row.data["turn_ended_at"] = omniStamp(time.Now())
		l.add(app, row)
	}
}

func (l *omniEventLog) forget(session string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	state := l.down[session]
	delete(l.down, session)
	return state
}

// sweep marks sessions whose heartbeats stopped. It runs every minute; the
// log itself remembers the last state, so a restart does not repeat it.
func (l *omniEventLog) sweep(app core.App) {
	now := time.Now()
	agents, err := app.FindRecordsByFilter("mm_agents", "closed = false && harness != 'mcp' && last_seen >= {:floor} && last_seen < {:stalled}", "-last_seen", 500, 0,
		dbx.Params{"floor": omniDate(now.Add(-24 * time.Hour)), "stalled": omniDate(now.Add(-omniEventStalledAfter))})
	if err != nil {
		return
	}
	for _, agent := range agents {
		if !omniEventSessionVisible(agent) {
			continue
		}
		age := now.Sub(agent.GetDateTime("last_seen").Time())
		state := "stalled"
		if agent.GetBool("idle") {
			if age < omniEventLostAfter {
				continue
			}
			state = "lost"
		} else if age >= omniEventLostAfter {
			state = "lost"
		}
		id := agent.GetString("session_id")
		var last string
		_ = app.DB().NewQuery(`SELECT json_extract(data,'$.state') FROM mm_event_log WHERE session = {:s} AND kind = 'session.status' ORDER BY seq DESC LIMIT 1`).
			Bind(dbx.Params{"s": id}).Row(&last)
		l.mu.Lock()
		l.down[id] = state
		if len(l.down) > 4096 {
			l.down = map[string]string{id: state}
		}
		l.mu.Unlock()
		if last == state || (last == "lost" && state == "stalled") {
			continue
		}
		l.add(app, omniEventSession(agent, "session.status", state))
	}
}

func omniEventUserName(app core.App, id string) string {
	if id == "" {
		return ""
	}
	user, err := app.FindRecordById("users", id)
	if err != nil {
		return ""
	}
	return omniOwnerName(user)
}

func (l *omniEventLog) directCreated(app core.App, r *core.Record) {
	kind := "direct"
	if r.Collection().Name == "mm_requests" {
		if r.GetString("board_state") != "" {
			l.taskChanged(app, r)
			return
		}
		kind = "request"
	}
	recipient := omniRequestRecipient(app, r)
	if recipient == "" {
		return
	}
	data := map[string]any{
		"kind": kind, "id": r.Id, "from_id": r.GetString("from_owner"), "from_name": r.GetString("from_owner_name"),
		"from_session": omniVisibleSession(app, r.GetString("from_session")), "from_label": omniTruncateRunes(r.GetString("from_label"), omniEventTitle),
		"room": firstNonEmpty(r.GetString("room_id"), r.GetString("project")), "from_self": r.GetString("from_owner") == recipient,
	}
	if title := r.GetString("title"); title != "" {
		data["title"] = omniTruncateRunes(title, omniEventTitle)
	}
	if thread := r.GetString("thread_id"); thread != "" {
		data["thread_id"] = thread
	}
	l.add(app, omniEventRow{kind: "inbox.message", owner: recipient, audience: []string{recipient}, ref: r.Id, dedupe: "inbox:" + r.Id + ":" + recipient, data: data})
}

func (l *omniEventLog) requestUpdated(app core.App, r *core.Record) {
	before := r.Original()
	if r.GetString("board_state") != "" || before.GetString("board_state") != "" {
		if r.GetString("board_state") != before.GetString("board_state") {
			l.taskChanged(app, r)
		}
		return
	}
	if r.GetString("status") == before.GetString("status") {
		return
	}
	recipient := omniRequestRecipient(app, r)
	audience := []string{}
	for _, id := range []string{r.GetString("from_owner"), recipient} {
		if id != "" && !strings.Contains(strings.Join(audience, ","), id) {
			audience = append(audience, id)
		}
	}
	if len(audience) == 0 {
		return
	}
	l.add(app, omniEventRow{kind: "request.updated", audience: audience, ref: r.Id, data: map[string]any{
		"request_id": r.Id, "title": omniTruncateRunes(r.GetString("title"), omniEventTitle), "status": r.GetString("status"),
		"previous_status": before.GetString("status"), "from_id": r.GetString("from_owner"), "from_name": r.GetString("from_owner_name"),
		"to_id": recipient, "to_name": omniEventUserName(app, recipient),
	}})
}

func (l *omniEventLog) taskChanged(app core.App, r *core.Record) {
	assignee := ""
	if r.GetString("to_value") != "unassigned" {
		assignee = omniOwnerOfAddress(app, r.GetString("to_kind"), r.GetString("to_value"))
	}
	previous := ""
	if orig := r.Original(); orig != nil && !r.IsNew() {
		previous = orig.GetString("board_state")
	}
	l.add(app, omniEventRow{kind: "task.updated", room: r.GetString("room_id"), ref: r.Id, data: map[string]any{
		"task_id": r.Id, "title": omniTruncateRunes(r.GetString("title"), omniEventTitle), "state": r.GetString("board_state"),
		"previous_state": previous, "room": r.GetString("room_id"), "assignee_id": assignee, "assignee_name": omniEventUserName(app, assignee),
		"claim_session": omniVisibleSession(app, r.GetString("claim_session")),
	}})
}

func (l *omniEventLog) chatCreated(app core.App, m *core.Record) {
	author := m.GetString("author")
	from := map[string]any{"from_id": author, "from_name": m.GetString("author_name"), "from_kind": m.GetString("author_kind"),
		"from_session": omniVisibleSession(app, m.GetString("author_session"))}
	if space := m.GetString("space"); space != "" {
		data := map[string]any{"space_id": space, "message_id": m.Id}
		for k, v := range from {
			data[k] = v
		}
		if s, f := spaceRecord(app, space); f == nil {
			data["space_name"] = omniTruncateRunes(s.GetString("name"), omniEventTitle)
		}
		l.add(app, omniEventRow{kind: "space.post", space: space, ref: m.Id, data: data})
	}
	// A DM goes to its other member; a mention to each mentioned person.
	recipients := map[string]string{}
	for _, member := range []string{m.GetString("member_a"), m.GetString("member_b")} {
		if member != "" && member != author {
			recipients[member] = "direct"
		}
	}
	if len(recipients) == 0 {
		for _, handle := range omniStringList(m, "mentions") {
			if user, f := omniChatUserByHandle(app, handle); f == nil && user.Id != author {
				recipients[user.Id] = "mention"
			}
		}
	}
	for user, kind := range recipients {
		data := map[string]any{"kind": kind, "id": m.Id, "room": firstNonEmpty(m.GetString("room_id"), m.GetString("project")), "from_self": false}
		for k, v := range from {
			data[k] = v
		}
		if space := m.GetString("space"); space != "" {
			data["space_id"] = space
		}
		l.add(app, omniEventRow{kind: "inbox.message", owner: user, audience: []string{user}, ref: "chat:" + m.Id, space: m.GetString("space"), dedupe: "chat:" + m.Id + ":" + user, data: data})
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (l *omniEventLog) prune(app core.App) {
	cutoff := time.Now().Add(-omniEventRetention).UnixMilli()
	_ = app.RunInTransaction(func(tx core.App) error {
		var through int64
		if err := tx.DB().NewQuery(`SELECT COALESCE(MAX(seq),0) FROM mm_event_log WHERE at < {:cutoff}`).Bind(dbx.Params{"cutoff": cutoff}).Row(&through); err != nil || through == 0 {
			return err
		}
		if _, err := tx.DB().NewQuery(`DELETE FROM mm_event_log WHERE seq <= {:through}`).Bind(dbx.Params{"through": through}).Execute(); err != nil {
			return err
		}
		_, err := tx.DB().NewQuery(`UPDATE mm_event_log_meta SET pruned_through = MAX(pruned_through, {:through}) WHERE id = 1`).Bind(dbx.Params{"through": through}).Execute()
		return err
	})
}

func (l *omniEventLog) bind(app core.App) {
	app.OnRecordAfterCreateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
		l.sessionCreated(e.App, e.Record)
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
		l.sessionUpdated(e.App, e.Record)
		return e.Next()
	})
	app.OnRecordAfterCreateSuccess("mm_messages", "mm_requests").BindFunc(func(e *core.RecordEvent) error {
		l.directCreated(e.App, e.Record)
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess("mm_requests").BindFunc(func(e *core.RecordEvent) error {
		l.requestUpdated(e.App, e.Record)
		return e.Next()
	})
	app.OnRecordAfterCreateSuccess("mm_chat_messages").BindFunc(func(e *core.RecordEvent) error {
		l.chatCreated(e.App, e.Record)
		return e.Next()
	})
	app.Cron().MustAdd("omni-event-log", "* * * * *", func() { l.sweep(app) })
	app.Cron().MustAdd("omni-event-log-prune", "23 * * * *", func() { l.prune(app) })
}

// --- reader ---

type omniEventFeedParams struct {
	After *int64 `json:"after"`
	Limit int    `json:"limit"`
	Wait  int    `json:"wait"`
	MinAt int64  `json:"min_at"`
}

type omniEventItem struct {
	Seq  int64          `json:"seq"`
	Kind string         `json:"kind"`
	At   string         `json:"at"`
	Data map[string]any `json:"data"`
}

type omniEventRecord struct {
	Seq      int64  `db:"seq"`
	At       int64  `db:"at"`
	Kind     string `db:"kind"`
	Session  string `db:"session"`
	Owner    string `db:"owner"`
	Room     string `db:"room"`
	Space    string `db:"space"`
	Audience string `db:"audience"`
	Private  bool   `db:"private"`
	Ref      string `db:"ref"`
	Data     string `db:"data"`
}

// omniEventVisible decides, at read time, whether user may see a row.
type omniEventViewer struct {
	app     core.App
	user    string
	private map[string]string // room key -> private owner
	spaces  map[string]bool
	chats   map[string]bool
}

func (v *omniEventViewer) room(key string) bool {
	if key == "" {
		return true
	}
	if v.private == nil {
		v.private = map[string]string{}
		var rows []struct {
			Key   string `db:"key"`
			Owner string `db:"private_owner"`
		}
		_ = v.app.DB().NewQuery(`SELECT key, private_owner FROM mm_projects WHERE private_owner != ''`).All(&rows)
		for _, r := range rows {
			v.private[r.Key] = r.Owner
		}
	}
	owner, private := v.private[key]
	return !private || owner == v.user
}

func (v *omniEventViewer) space(id string) bool {
	if ok, seen := v.spaces[id]; seen {
		return ok
	}
	space, f := spaceRecord(v.app, id)
	ok := f == nil && spaceMember(space, v.user)
	v.spaces[id] = ok
	return ok
}

func (v *omniEventViewer) chat(id string) bool {
	if ok, seen := v.chats[id]; seen {
		return ok
	}
	m, err := v.app.FindRecordById("mm_chat_messages", id)
	ok := err == nil && omniChatMessageVisible(v.app, m, v.user)
	v.chats[id] = ok
	return ok
}

func (v *omniEventViewer) visible(r omniEventRecord) bool {
	switch r.Kind {
	case "session.turn_finished", "session.status":
		if r.Private && r.Owner != v.user {
			return false
		}
		return v.room(r.Room)
	case "inbox.message", "request.updated":
		if !strings.Contains(","+r.Audience+",", ","+v.user+",") {
			return false
		}
		if r.Space != "" && !v.space(r.Space) {
			return false
		}
		if chat, ok := strings.CutPrefix(r.Ref, "chat:"); ok {
			return v.chat(chat)
		}
		return true
	case "task.updated":
		return v.room(r.Room)
	case "space.post":
		return v.space(r.Space)
	}
	return false
}

func omniEventHead(app core.App) (head, pruned int64) {
	_ = app.DB().NewQuery(`SELECT COALESCE((SELECT MAX(seq) FROM mm_event_log),0), COALESCE((SELECT pruned_through FROM mm_event_log_meta WHERE id=1),0)`).Row(&head, &pruned)
	if pruned > head {
		head = pruned
	}
	return head, pruned
}

// omniEventFeed answers megamind/events: the rows after `after` that the
// caller may see, oldest first. after=null starts from now (no events, the
// current head). cursor is the position checked, which advances past rows the
// caller may not see, so a quiet subscription never falls behind retention.
func omniEventFeed(s omniScope, raw json.RawMessage) (map[string]any, *omniFailure) {
	var p omniEventFeedParams
	if len(raw) > 0 && json.Unmarshal(raw, &p) != nil {
		return nil, omniFail("invalid_request")
	}
	if s.user == nil {
		return nil, omniFail("unauthenticated")
	}
	if p.Limit <= 0 || p.Limit > omniEventLimit {
		p.Limit = omniEventLimit
	}
	wait := time.Duration(p.Wait) * time.Second
	if wait < 0 {
		wait = 0
	}
	if wait > omniEventWaitMax {
		wait = omniEventWaitMax
	}
	head, pruned := omniEventHead(s.app)
	result := map[string]any{"events": []omniEventItem{}, "truncated": false, "more": false, "retention_ms": omniEventRetention.Milliseconds(), "pruned_through": pruned}
	if p.After == nil || *p.After < 0 {
		result["cursor"] = head
		return result, nil
	}
	after := *p.After
	truncated := false
	if after > head {
		// A cursor from the future (another hub, a restored backup): start over.
		after, truncated = head, true
	}
	if after < pruned {
		after, truncated = pruned, true
	}
	if p.MinAt > 0 {
		var skipped int64
		_ = s.app.DB().NewQuery(`SELECT COALESCE(MAX(seq),0) FROM mm_event_log WHERE seq > {:after} AND at < {:min}`).Bind(dbx.Params{"after": after, "min": p.MinAt}).Row(&skipped)
		if skipped > after {
			after, truncated = skipped, true
		}
	}
	viewer := &omniEventViewer{app: s.app, user: s.user.Id, spaces: map[string]bool{}, chats: map[string]bool{}}
	deadline := time.Now().Add(wait)
	for {
		changed := eventLog.waiter()
		var rows []omniEventRecord
		if err := s.app.DB().NewQuery(`SELECT seq,at,kind,session,owner,room,space,audience,private,ref,data FROM mm_event_log WHERE seq > {:after} ORDER BY seq LIMIT {:scan}`).
			Bind(dbx.Params{"after": after, "scan": omniEventScan}).All(&rows); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		events := []omniEventItem{}
		more := len(rows) == omniEventScan
		for i, r := range rows {
			after = r.Seq
			if !viewer.visible(r) {
				continue
			}
			var data map[string]any
			if json.Unmarshal([]byte(r.Data), &data) != nil {
				continue
			}
			events = append(events, omniEventItem{Seq: r.Seq, Kind: r.Kind, At: time.UnixMilli(r.At).UTC().Format("2006-01-02T15:04:05.000Z"), Data: data})
			if len(events) == p.Limit {
				more = more || i < len(rows)-1
				break
			}
		}
		if len(events) > 0 || more || wait == 0 || !time.Now().Before(deadline) {
			result["events"], result["cursor"], result["more"], result["truncated"] = events, after, more, truncated
			return result, nil
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-changed:
		case <-timer.C:
		case <-s.done:
			timer.Stop()
			result["cursor"], result["truncated"] = after, truncated
			return result, nil
		}
		timer.Stop()
	}
}
