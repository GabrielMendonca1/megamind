package account

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

// Personal events: what happened to the account's personal sessions, in
// order, for MCP Events (the broker serves io.modelcontextprotocol/events and
// reads this log with the account's broker token). Rows are derived from the
// computers' reports: a busy session that reports idle finished its turn, a
// session that appears opened, one that disappears closed, and the sessions
// of a computer that stopped reporting are lost until it reports again.
//
// The payload is minimal (ids, label, state); the conversation stays behind
// pessoal_ler. Only the account itself (mm or the broker it authorized) reads
// it, like the rest of the personal area.

const (
	personalEventRetention = 7 * 24 * time.Hour
	personalEventScan      = 500
	personalEventLimit     = 200
)

type personalEventItem struct {
	Seq  int64          `json:"seq"`
	Kind string         `json:"kind"`
	At   string         `json:"at"`
	Data map[string]any `json:"data"`
}

func eventsKey(account string) string { return "events\x00" + account }

type personalSnap struct {
	harness, label, state string
	busy                  bool
}

func personalSnapshotOf(tx *sql.Tx, account, device string) map[string]personalSnap {
	out := map[string]personalSnap{}
	rows(tx, func(rs *sql.Rows) {
		var id string
		var v personalSnap
		must(rs.Scan(&id, &v.harness, &v.label, &v.state, &v.busy))
		out[id] = v
	}, `SELECT session,harness,label,state,busy FROM personal_sessions WHERE account=? AND device=?`, account, device)
	return out
}

func (s *Server) personalEvent(tx *sql.Tx, account, kind, session, device, deviceLabel string, v personalSnap, state string) {
	data, _ := json.Marshal(map[string]any{
		"session_id": session, "label": v.label, "harness": v.harness, "device": device, "device_label": deviceLabel, "state": state,
	})
	exec(tx, `INSERT INTO personal_events(account,at,kind,session,data) VALUES(?,?,?,?,?)`, account, s.now().UnixMilli(), kind, session, string(data))
}

func lastPersonalStatus(tx *sql.Tx, account, session string) string {
	var state string
	scan(tx.QueryRow(`SELECT json_extract(data,'$.state') FROM personal_events WHERE account=? AND session=? AND kind='session.status' ORDER BY seq DESC LIMIT 1`, account, session), &state)
	return state
}

// personalReportEvents compares a computer's previous snapshot with the new
// one. Called inside the report transaction, after the new rows are stored.
func (s *Server) personalReportEvents(tx *sql.Tx, account, device, label string, before, after map[string]personalSnap, wasOnline bool) bool {
	changed := false
	for id, v := range after {
		old, existed := before[id]
		switch {
		case !existed:
			if last := lastPersonalStatus(tx, account, id); last == "lost" {
				s.personalEvent(tx, account, "session.status", id, device, label, v, "resumed")
			} else {
				s.personalEvent(tx, account, "session.status", id, device, label, v, "opened")
			}
			changed = true
		case !wasOnline && lastPersonalStatus(tx, account, id) == "lost":
			s.personalEvent(tx, account, "session.status", id, device, label, v, "resumed")
			changed = true
		}
		if existed && old.busy && !v.busy {
			s.personalEvent(tx, account, "session.turn_finished", id, device, label, v, "idle")
			changed = true
		}
	}
	for id, v := range before {
		if _, ok := after[id]; !ok {
			s.personalEvent(tx, account, "session.status", id, device, label, v, "closed")
			changed = true
		}
	}
	return changed
}

// personalMarkLost records the sessions of computers that stopped reporting.
// It runs when the account reads its events, so a quiet account costs nothing.
func (s *Server) personalMarkLost(account string) {
	now := s.unix()
	type lost struct {
		device, label, session string
		v                      personalSnap
	}
	var candidates []lost
	s.read(func(tx *sql.Tx) {
		rows(tx, func(rs *sql.Rows) {
			var c lost
			must(rs.Scan(&c.device, &c.label, &c.session, &c.v.harness, &c.v.label, &c.v.state, &c.v.busy))
			candidates = append(candidates, c)
		}, `SELECT d.device,d.label,p.session,p.harness,p.label,p.state,p.busy FROM personal_sessions p JOIN personal_devices d ON d.account=p.account AND d.device=p.device
			WHERE p.account=? AND d.seen_at<? AND d.seen_at>=?`, account, now-personalOnline, now-int64(personalEventRetention.Seconds()))
	})
	if len(candidates) == 0 {
		return
	}
	marked := false
	s.write(func(tx *sql.Tx) {
		for _, c := range candidates {
			if lastPersonalStatus(tx, account, c.session) == "lost" {
				continue
			}
			s.personalEvent(tx, account, "session.status", c.session, c.device, c.label, c.v, "lost")
			marked = true
		}
	})
	if marked {
		bus.wake(eventsKey(account))
	}
}

var personalPrunedAt time.Time

func (s *Server) personalPruneEvents(tx *sql.Tx) {
	if s.now().Sub(personalPrunedAt) < time.Minute {
		return
	}
	personalPrunedAt = s.now()
	cutoff := s.now().Add(-personalEventRetention).UnixMilli()
	var through int64
	scan(tx.QueryRow(`SELECT COALESCE(MAX(seq),0) FROM personal_events WHERE at<?`, cutoff), &through)
	if through > 0 {
		exec(tx, `DELETE FROM personal_events WHERE seq<=?`, through)
		exec(tx, `UPDATE personal_events_meta SET pruned_through=MAX(pruned_through,?) WHERE id=1`, through)
	}
}

// GET /api/me/personal/events?after=<seq>&limit=&wait=&min_at=<unix ms>
// after absent or -1: start from now (no events, the current position).
func (s *Server) personalEvents(w http.ResponseWriter, r *http.Request) {
	p := func() principal { defer admit(s.requestSlots)(); return s.personalBearer(r, true) }()
	q := r.URL.Query()
	after := int64(-1)
	if v := q.Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < -1 {
			fail(400, "invalid_request", "Invalid cursor")
		}
		after = n
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > personalEventLimit {
		limit = personalEventLimit
	}
	minAt, _ := strconv.ParseInt(q.Get("min_at"), 10, 64)
	s.personalMarkLost(p.ID)
	var head, pruned int64
	s.read(func(tx *sql.Tx) {
		scan(tx.QueryRow(`SELECT COALESCE((SELECT MAX(seq) FROM personal_events),0), COALESCE((SELECT pruned_through FROM personal_events_meta WHERE id=1),0)`), &head, &pruned)
	})
	if pruned > head {
		head = pruned
	}
	out := map[string]any{"events": []personalEventItem{}, "truncated": false, "more": false, "retention_ms": personalEventRetention.Milliseconds(), "pruned_through": pruned}
	if after < 0 {
		out["cursor"] = head
		respond(w, 200, out)
		return
	}
	truncated := false
	if after > head {
		after, truncated = head, true
	}
	if after < pruned {
		after, truncated = pruned, true
	}
	if minAt > 0 {
		var skipped int64
		s.read(func(tx *sql.Tx) {
			scan(tx.QueryRow(`SELECT COALESCE(MAX(seq),0) FROM personal_events WHERE account=? AND seq>? AND at<?`, p.ID, after, minAt), &skipped)
		})
		if skipped > after {
			after, truncated = skipped, true
		}
	}
	var events []personalEventItem
	var more bool
	var checked int64
	load := func() bool {
		events, more, checked = nil, false, after
		s.read(func(tx *sql.Tx) {
			n := 0
			rows(tx, func(rs *sql.Rows) {
				n++
				var e personalEventItem
				var at int64
				var data string
				must(rs.Scan(&e.Seq, &e.Kind, &at, &data))
				if len(events) >= limit {
					more = true
					return
				}
				checked = e.Seq
				e.At = time.UnixMilli(at).UTC().Format("2006-01-02T15:04:05.000Z")
				if json.Unmarshal([]byte(data), &e.Data) == nil {
					events = append(events, e)
				}
			}, `SELECT seq,kind,at,data FROM personal_events WHERE account=? AND seq>? ORDER BY seq LIMIT ?`, p.ID, after, limit+1)
			if len(events) == 0 {
				// Nothing for this account: the position advances to the head
				// all the same, so a quiet cursor never falls behind retention.
				scan(tx.QueryRow(`SELECT COALESCE(MAX(seq),?) FROM personal_events`, after), &checked)
			}
			_ = n
		})
		return len(events) > 0
	}
	await(r.Context(), eventsKey(p.ID), waitParam(r), load)
	if events == nil {
		load()
	}
	if events == nil {
		events = []personalEventItem{}
	}
	if checked < after {
		checked = after
	}
	out["events"], out["cursor"], out["more"], out["truncated"] = events, checked, more, truncated
	respond(w, 200, out)
}
