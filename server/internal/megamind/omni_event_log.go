package megamind

import (
	"encoding/json"
	"maps"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The feed of MCP Events (SEP-3415) on the events table. The server's connector
// serves the protocol (and the webhooks) and reads the rows a person may see
// (Company.Events). A row carries the minimum to identify and triage a change;
// access is decided when the row is read, never when it is written.
//
// Kinds:
//   session.turn_finished  a session went from working to idle
//   session.status         opened, closed, stalled, lost, resumed
//   inbox.message          a direct message, request or DM/mention to a person
//   request.updated        a request changed status (sender and recipient)
//   task.updated           a task of the board is new or changed state (who sees it)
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
	maps.Copy(data, extra)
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

// omniSessionForget: a session the sweep marked stalled or lost is back.
func omniSessionForget(app core.App, session string) string {
	s := stateOf(app)
	s.downMu.Lock()
	defer s.downMu.Unlock()
	state := s.down[session]
	delete(s.down, session)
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
		omniSessionForget(app, id)
		omniSessionEvent(app, agent, "session.status", "closed", nil)
		return
	case before.GetBool("closed") && !agent.GetBool("closed"):
		omniSessionForget(app, id)
		omniSessionEvent(app, agent, "session.status", "opened", nil)
	case agent.GetDateTime("last_seen").Time().After(before.GetDateTime("last_seen").Time()) && omniSessionForget(app, id) != "":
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
		err := app.DB().NewQuery(`SELECT json_extract(data,'$.state') FROM events WHERE session = {:s} AND kind = 'session.status' ORDER BY seq DESC LIMIT 1`).
			Bind(dbx.Params{"s": id}).Row(&last)
		logLookup(app, "last session state", err)
		s := stateOf(app)
		s.downMu.Lock()
		s.down[id] = state
		if len(s.down) > 4096 {
			s.down = map[string]string{id: state}
		}
		s.downMu.Unlock()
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
	every(app, "omni-event-log", "* * * * *", func() { omniSessionSweep(app) })
	every(app, "omni-event-log-prune", "23 * * * *", func() { eventsPrune(app) })
}

// --- reader ---

// EventQuery asks for the events after a position. Without one it answers the
// current position and no events.
type EventQuery struct {
	After *int64
	Limit int           // at most 200
	Wait  time.Duration // for the first event, at most 20 s
	MinAt int64         // skip older ones, Unix milliseconds
}

type Event struct {
	Seq  int64          `json:"seq"`
	Kind string         `json:"kind"`
	At   string         `json:"at"`
	Data map[string]any `json:"data"`
}

// EventPage is one read of an event log. Cursor is the position checked; it
// moves past events the reader may not see, so a quiet one never falls behind
// the retention. Truncated: events were lost between the two.
type EventPage struct {
	Events    []Event `json:"events"`
	Cursor    int64   `json:"cursor"`
	Truncated bool    `json:"truncated"`
	More      bool    `json:"more"`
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
		if err := v.app.DB().NewQuery(`SELECT key, private_owner FROM mm_projects WHERE private_owner != ''`).All(&rows); err != nil {
			v.private = nil // asked again for the next event
			v.app.Logger().Warn("megamind private projects not read", "error", err)
			return false
		}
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
	ok := err == nil && (m.GetString("place") == "" || m.GetString("place") == boardPlace && boardIs(m) && boardSees(v.app, m, v.user) || omniChatMessageVisible(v.app, m, v.user))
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
	case "task.updated":
		return v.post(r.Item)
	case "space.post":
		return v.space(strings.TrimPrefix(r.Place, "space:"))
	}
	return false
}

// omniEventFeed reads the rows after p.After that the caller may see, oldest
// first.
func omniEventFeed(s omniScope, p EventQuery) (EventPage, *omniFailure) {
	if p.Limit <= 0 || p.Limit > omniEventLimit {
		p.Limit = omniEventLimit
	}
	wait := min(max(p.Wait, 0), omniEventWaitMax)
	head, pruned := eventsHead(s.app)
	if p.After == nil || *p.After < 0 {
		return EventPage{Events: []Event{}, Cursor: head}, nil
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
		if err := s.app.DB().NewQuery(`SELECT COALESCE(MAX(seq),0) FROM events WHERE seq > {:after} AND at < {:min}`).Bind(dbx.Params{"after": after, "min": p.MinAt}).Row(&skipped); err != nil {
			return EventPage{}, omniFail("upstream_unavailable")
		}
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
			return EventPage{}, omniFail("upstream_unavailable")
		}
		events := []Event{}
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
			events = append(events, Event{Seq: r.Seq, Kind: r.Kind, At: time.UnixMilli(r.At).UTC().Format("2006-01-02T15:04:05.000Z"), Data: data})
			if len(events) == p.Limit {
				more = more || i < len(rows)-1
				break
			}
		}
		if len(events) > 0 || more || wait == 0 || !time.Now().Before(deadline) {
			return EventPage{events, after, truncated, more}, nil
		}
		if !eventsWait(s.app, after, deadline, s.done) {
			if time.Now().Before(deadline) { // cancelled
				return EventPage{Events: events, Cursor: after, Truncated: truncated}, nil
			}
		}
	}
}
