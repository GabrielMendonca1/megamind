package account

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
)

// Personal events: what happened to the account's personal sessions, in
// order, for MCP Events (agents_events.go). Rows are derived from the
// computers' reports: a busy session that reports idle finished its turn, a
// session that appears opened, one that disappears closed, and the sessions
// of a computer that stopped reporting are lost until it reports again.
//
// The payload is minimal (ids, label, state); the conversation stays behind
// pessoal_ler. Only the agents the account gave its personal sessions read it.

const (
	personalEventRetention = 7 * 24 * time.Hour
	personalEventLimit     = 200
)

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

// personalFeed reads the account's log like Company.Events reads a company's.
func (s *Server) personalFeed(ctx context.Context, account string, q megamind.EventQuery) megamind.EventPage {
	if q.Limit <= 0 || q.Limit > personalEventLimit {
		q.Limit = personalEventLimit
	}
	s.personalMarkLost(account)
	var head, pruned int64
	scan(s.readDB.QueryRow(`SELECT COALESCE((SELECT MAX(seq) FROM personal_events),0), COALESCE((SELECT pruned_through FROM personal_events_meta WHERE id=1),0)`), &head, &pruned)
	head = max(head, pruned)
	page := megamind.EventPage{Events: []megamind.Event{}, Cursor: head}
	if q.After == nil || *q.After < 0 {
		return page
	}
	after := *q.After
	if after > head {
		after, page.Truncated = head, true
	}
	if after < pruned {
		after, page.Truncated = pruned, true
	}
	if q.MinAt > 0 {
		var skipped int64
		scan(s.readDB.QueryRow(`SELECT COALESCE(MAX(seq),0) FROM personal_events WHERE account=? AND seq>? AND at<?`, account, after, q.MinAt), &skipped)
		if skipped > after {
			after, page.Truncated = skipped, true
		}
	}
	load := func() bool {
		page.Events, page.More, page.Cursor = []megamind.Event{}, false, after
		s.read(func(tx *sql.Tx) {
			rows(tx, func(rs *sql.Rows) {
				var e megamind.Event
				var at int64
				var data string
				must(rs.Scan(&e.Seq, &e.Kind, &at, &data))
				if len(page.Events) >= q.Limit {
					page.More = true
					return
				}
				page.Cursor = e.Seq
				e.At = time.UnixMilli(at).UTC().Format(timestamp)
				if json.Unmarshal([]byte(data), &e.Data) == nil {
					page.Events = append(page.Events, e)
				}
			}, `SELECT seq,kind,at,data FROM personal_events WHERE account=? AND seq>? ORDER BY seq LIMIT ?`, account, after, q.Limit+1)
			if len(page.Events) == 0 {
				// Nothing for this account: the position advances to the head
				// all the same, so a quiet cursor never falls behind retention.
				scan(tx.QueryRow(`SELECT MAX(COALESCE(MAX(seq),0),?) FROM personal_events`, after), &page.Cursor)
			}
		})
		return len(page.Events) > 0
	}
	if !load() {
		await(ctx, eventsKey(account), min(q.Wait, personalWaitMax), load)
	}
	return page
}
