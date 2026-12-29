package megamind

import (
	"encoding/json"
	"maps"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// events is the only feed of the hub. The store writes one row per change in
// the same transaction as the change; nothing else writes it and there are no
// record hooks. Readers:
//   - GET /events: the push hints of a device stream ({kind,id}, data.hint),
//   - wait_for and read_inbox wait_s: any new row wakes them,
//   - Company.Events: MCP Events of the connector (and its webhooks).
//
// audience holds space-separated tokens, each surrounded by spaces:
// "d:<device>" a device stream hint, "c:<person>" a person (App) stream hint,
// "p:<person>" a person of the feed, "*" every stream of the company.
// place is "project:<key>" or "space:<id>": who may see a feed row of a
// project or a Space is decided when it is read.
type itemEvent struct {
	Kind     string // feed kind, or "hint" (push and wake only)
	Item     string
	Session  string
	Place    string
	Audience []string
	Hint     string // the push kind (message, request, request_update, chat, control, command, person_chat, priority, board)
	Data     map[string]any
}

// companyState.wake is closed and replaced on every append. A waiter that missed
// a wake (the row was not committed yet) re-checks on its own short tick.
func eventsWake(app core.App) {
	s := stateOf(app)
	s.wakeMu.Lock()
	close(s.wake)
	s.wake = make(chan struct{})
	s.wakeMu.Unlock()
}

func eventsChanged(app core.App) <-chan struct{} {
	s := stateOf(app)
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.wake
}

// eventAudience joins tokens in the stored form (" a b ").
func eventAudience(tokens []string) string {
	seen := map[string]bool{}
	out := []string{}
	for _, t := range tokens {
		if t == "" || strings.HasSuffix(t, ":") || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	if len(out) == 0 {
		return ""
	}
	return " " + strings.Join(out, " ") + " "
}

// eventAppend writes one row. Callers pass the transaction of the change.
func eventAppend(app core.App, ev itemEvent) {
	data := map[string]any{}
	maps.Copy(data, ev.Data)
	if ev.Hint != "" {
		data["hint"] = ev.Hint
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	kind := ev.Kind
	if kind == "" {
		kind = "hint"
	}
	_, err = app.DB().NewQuery(`INSERT INTO events(at,kind,item,session,place,audience,data) VALUES({:at},{:kind},{:item},{:session},{:place},{:audience},{:data})`).
		Bind(dbx.Params{"at": time.Now().UnixMilli(), "kind": kind, "item": ev.Item, "session": ev.Session, "place": ev.Place,
			"audience": eventAudience(ev.Audience), "data": string(raw)}).Execute()
	if err != nil {
		app.Logger().Warn("event write failed", "kind", kind, "error", err)
		return
	}
	eventsWake(app)
}

// eventsHead is the last written seq, and the last pruned one.
func eventsHead(app core.App) (head, pruned int64) {
	err := app.DB().NewQuery(`SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'events'),0), COALESCE((SELECT MIN(seq) FROM events),0)`).Row(&head, &pruned)
	logLookup(app, "event head", err)
	if pruned == 0 {
		pruned = head // empty: everything up to head was pruned (or never existed)
	} else {
		pruned--
	}
	return head, pruned
}

// eventsPrune drops rows past the retention.
func eventsPrune(app core.App) {
	cutoff := time.Now().Add(-omniEventRetention).UnixMilli()
	if _, err := app.DB().NewQuery(`DELETE FROM events WHERE at < {:cutoff}`).Bind(dbx.Params{"cutoff": cutoff}).Execute(); err != nil {
		app.Logger().Warn("event prune failed", "error", err)
	}
}

// eventsWait blocks until a row after seq exists, the deadline passes or done
// closes. It reports whether a row arrived.
func eventsWait(app core.App, seq int64, deadline time.Time, done <-chan struct{}) bool {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		changed := eventsChanged(app)
		if head, _ := eventsHead(app); head > seq {
			return true
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return false
		}
		timer := time.NewTimer(wait)
		select {
		case <-changed:
		case <-tick.C:
		case <-timer.C:
		case <-done:
			timer.Stop()
			return false
		}
		timer.Stop()
	}
}

type eventHint struct {
	Seq  int64  `db:"seq"`
	Item string `db:"item"`
	Hint string `db:"hint"`
	// Project of a board hint.
	Project string `db:"project"`
}

// eventHints lists the push hints after seq for a device stream (and the
// person's App stream when person is set).
func eventHints(app core.App, after int64, device, person string, limit int) ([]eventHint, error) {
	var rows []eventHint
	filter := `instr(audience, {:d}) > 0 OR instr(audience, ' * ') > 0`
	if person != "" {
		filter += ` OR instr(audience, {:c}) > 0 OR instr(audience, ' c:* ') > 0`
	}
	err := app.DB().NewQuery(`SELECT seq, item, COALESCE(json_extract(data,'$.hint'),'') AS hint, COALESCE(json_extract(data,'$.project'),'') AS project FROM events
 WHERE seq > {:after} AND (` + filter + `) ORDER BY seq LIMIT {:limit}`).
		Bind(dbx.Params{"after": after, "d": " d:" + device + " ", "c": " c:" + person + " ", "limit": limit}).All(&rows)
	return rows, err
}
