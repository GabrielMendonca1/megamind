package megamind

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The feed of megamind/events (MCP Events, SEP-3415) on the events table. The
// broker serves the protocol (and the webhooks); the hub answers with the
// rows the caller may see. A row carries the minimum to identify and triage
// a change; access is decided when the row is read, never when it is written.
//
// Kinds:
//   session.turn_finished  a session went from working to idle
//   session.status         opened, closed, stalled, lost, resumed
//   inbox.message          a direct message, request or DM/mention to a person
//   request.updated        a request changed status (sender and recipient)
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
	omniEventsFeature     = "events_feed_v1"
	omniEventsMethod      = "megamind/events"
)

// omniSessionEvents remembers the sessions the sweep marked stalled or lost;
// their next heartbeat resumes them.
var omniSessionEvents = struct {
	sync.Mutex
	down map[string]string
}{down: map[string]string{}}

func omniEventSessionVisible(agent *core.Record) bool {
	return agent.GetString("harness") != "mcp" && !omniChatIsDesktop(agent)
}

// omniSessionEvent writes a session's state change to the feed. A personal
// (hidden) session is seen only by its owner; a session of a project by those
// who may see the project.
func omniSessionEvent(app core.App, agent *core.Record, kind, state string, extra map[string]any) {
	data := map[string]any{
		"session_id": agent.GetString("session_id"), "label": omniTruncateRunes(agent.GetString("label"), omniEventTitle),
		"harness": agent.GetString("harness"), "owner_id": agent.GetString("owner"), "owner_name": agent.GetString("owner_name"),
		"room": agent.GetString("project"), "state": state,
	}
	for k, v := range extra {
		data[k] = v
	}
	audience := []string{}
	if agent.GetBool("hidden") {
		audience = append(audience, "p:"+agent.GetString("owner"))
	}
	place := ""
	if project := agent.GetString("project"); project != "" {
		place = "project:" + project
	}
	eventAppend(app, itemEvent{Kind: kind, Session: agent.GetString("session_id"), Place: place, Audience: audience, Data: data})
}

func omniSessionForget(session string) string {
	omniSessionEvents.Lock()
	defer omniSessionEvents.Unlock()
	state := omniSessionEvents.down[session]
	delete(omniSessionEvents.down, session)
	return state
}

// omniSessionChanged writes the feed rows of a session save (hello, bye).
func omniSessionChanged(app core.App, agent *core.Record) {
	if !omniEventSessionVisible(agent) {
		return
	}
	before := agent.Original()
	id := agent.GetString("session_id")
	if before == nil || agent.IsNew() || before.GetString("session_id") == "" {
		omniSessionEvent(app, agent, "session.status", "opened", nil)
		return
	}
	switch {
	case !before.GetBool("closed") && agent.GetBool("closed"):
		omniSessionForget(id)
		omniSessionEvent(app, agent, "session.status", "closed", nil)
		return
	case before.GetBool("closed") && !agent.GetBool("closed"):
		omniSessionForget(id)
		omniSessionEvent(app, agent, "session.status", "opened", nil)
	case agent.GetDateTime("last_seen").Time().After(before.GetDateTime("last_seen").Time()) && omniSessionForget(id) != "":
		omniSessionEvent(app, agent, "session.status", "resumed", nil)
	}
	if !agent.GetBool("closed") && !before.GetBool("idle") && agent.GetBool("idle") {
		omniSessionEvent(app, agent, "session.turn_finished", "idle", map[string]any{"turn_ended_at": omniStamp(time.Now())})
	}
}

// omniSessionSweep marks sessions whose heartbeats stopped. It runs every
// minute; the feed itself remembers the last state, so a restart does not
// repeat it.
func omniSessionSweep(app core.App) {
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
		_ = app.DB().NewQuery(`SELECT json_extract(data,'$.state') FROM events WHERE session = {:s} AND kind = 'session.status' ORDER BY seq DESC LIMIT 1`).
			Bind(dbx.Params{"s": id}).Row(&last)
		omniSessionEvents.Lock()
		omniSessionEvents.down[id] = state
		if len(omniSessionEvents.down) > 4096 {
			omniSessionEvents.down = map[string]string{id: state}
		}
		omniSessionEvents.Unlock()
		if last == state || (last == "lost" && state == "stalled") {
			continue
		}
		omniSessionEvent(app, agent, "session.status", state, nil)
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

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// omniEventsBind writes the session rows and runs the sweeps.
func omniEventsBind(app core.App) {
	app.OnRecordAfterCreateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
		omniSessionChanged(e.App, e.Record)
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
		omniSessionChanged(e.App, e.Record)
		return e.Next()
	})
	app.Cron().MustAdd("omni-event-log", "* * * * *", func() { omniSessionSweep(app) })
	app.Cron().MustAdd("omni-event-log-prune", "23 * * * *", func() { eventsPrune(app) })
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
	Item     string `db:"item"`
	Session  string `db:"session"`
	Place    string `db:"place"`
	Audience string `db:"audience"`
	Data     string `db:"data"`
}

// omniEventViewer decides, at read time, whether user may see a row.
type omniEventViewer struct {
	app     core.App
	user    string
	private map[string]string // room key -> private owner
	spaces  map[string]bool
	items   map[string]bool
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

// post: a post the user may see (a DM, a mention in a room they may see).
func (v *omniEventViewer) post(id string) bool {
	if ok, seen := v.items[id]; seen {
		return ok
	}
	m, err := itemFind(v.app, id)
	ok := err == nil && (m.GetString("place") == "" || omniChatMessageVisible(v.app, m, v.user))
	v.items[id] = ok
	return ok
}

func (v *omniEventViewer) visible(r omniEventRecord) bool {
	audience := strings.TrimSpace(r.Audience)
	mine := strings.Contains(r.Audience, " p:"+v.user+" ")
	switch r.Kind {
	case "session.turn_finished", "session.status":
		if strings.Contains(audience, "p:") && !mine {
			return false // a personal session: its owner only
		}
		return v.room(strings.TrimPrefix(r.Place, "project:"))
	case "inbox.message", "request.updated":
		if !mine {
			return false
		}
		if space, ok := strings.CutPrefix(r.Place, "space:"); ok && !v.space(space) {
			return false
		}
		return r.Item == "" || v.post(r.Item)
	case "space.post":
		return v.space(strings.TrimPrefix(r.Place, "space:"))
	}
	return false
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
	wait := min(max(time.Duration(p.Wait)*time.Second, 0), omniEventWaitMax)
	head, pruned := eventsHead(s.app)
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
		_ = s.app.DB().NewQuery(`SELECT COALESCE(MAX(seq),0) FROM events WHERE seq > {:after} AND at < {:min}`).Bind(dbx.Params{"after": after, "min": p.MinAt}).Row(&skipped)
		if skipped > after {
			after, truncated = skipped, true
		}
	}
	viewer := &omniEventViewer{app: s.app, user: s.user.Id, spaces: map[string]bool{}, items: map[string]bool{}}
	deadline := time.Now().Add(wait)
	for {
		var rows []omniEventRecord
		if err := s.app.DB().NewQuery(`SELECT seq,at,kind,item,session,place,audience,data FROM events WHERE seq > {:after} ORDER BY seq LIMIT {:scan}`).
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
			delete(data, "hint")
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
		if !eventsWait(s.app, after, deadline, s.done) {
			if time.Now().Before(deadline) { // cancelled
				result["cursor"], result["truncated"] = after, truncated
				return result, nil
			}
		}
	}
}
