package main

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type memberBody struct {
	Rev   int64  `json:"rev"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
	State string `json:"state"`
}

func readMember(q queryer, slug, id string) (b memberBody) {
	scan(q.QueryRow(`SELECT m.rev,a.email,a.name,m.role,m.state FROM memberships m JOIN accounts a ON a.id=m.account WHERE m.company=? AND m.account=?`, slug, id), &b.Rev, &b.Email, &b.Name, &b.Role, &b.State)
	return
}
func (s *site) queueMember(tx *sql.Tx, slug, id string) {
	b := readMember(tx, slug, id)
	var link bool
	var due any = s.unix()
	if b.State == "active" {
		link = count(tx, `SELECT count(*) FROM deliveries WHERE company=? AND account=? AND kind='member' AND removal=0 AND link_required=1`, slug, id) > 0
		if link {
			due = nil
		}
	}
	// Coalesce ordinary updates, but never drop an unacknowledged removal:
	// the hub must revoke the old credentials before applying a rejoin.
	exec(tx, `DELETE FROM deliveries WHERE company=? AND account=? AND kind='member' AND removal=0`, slug, id)
	exec(tx, `INSERT INTO deliveries(id,company,account,kind,rev,body,due,link_required,removal) VALUES(?,?,?,'member',?,?,?,?,?)
	           ON CONFLICT(company,account,rev) WHERE kind='member' DO NOTHING`, secret(16), slug, id, b.Rev, jsonText(b), due, link, b.State == "removed")
}
func (s *site) logoutAll(a account) {
	s.write(func(tx *sql.Tx) {
		var generation int64
		must(tx.QueryRow(`INSERT INTO account_sessions VALUES (?,1) ON CONFLICT(account) DO UPDATE SET generation=generation+1 RETURNING generation`, a.ID).Scan(&generation))
		body := jsonText(map[string]int64{"generation": generation})
		exec(tx, `UPDATE families SET revoked=1 WHERE account=?`, a.ID)
		exec(tx, `DELETE FROM browser_sessions WHERE account=?`, a.ID)
		exec(tx, `DELETE FROM auth_codes WHERE account=?`, a.ID)
		var slugs []string
		rows(tx, func(r *sql.Rows) { var slug string; scan(r, &slug); slugs = append(slugs, slug) }, `SELECT c.slug FROM companies c JOIN memberships m ON c.slug=m.company WHERE m.account=? AND m.state='active' AND c.state IN ('active','pending')`, a.ID)
		for _, slug := range slugs {
			exec(tx, `INSERT INTO deliveries(id,company,account,kind,body,due) VALUES(?,?,?,'logout',?,?)`, secret(16), slug, a.ID, body, s.unix())
		}
	})
	s.kick()
}
func (s *site) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

type hubResult struct {
	status int
	body   []byte
	date   time.Time
}

func (r hubResult) decode(v any) error { return json.Unmarshal(r.body, v) }
func (r hubResult) isError(status int, code string) bool {
	var body struct{ Error json.RawMessage }
	if r.status != status || r.decode(&body) != nil {
		return false
	}
	var flat string
	if json.Unmarshal(body.Error, &flat) == nil {
		return flat == code
	}
	var nested struct{ Code string }
	return json.Unmarshal(body.Error, &nested) == nil && nested.Code == code
}
func (s *site) callHub(ctx context.Context, d destination, method, path, body string, ts int64, signed bool) (hubResult, error) {
	path = d.prefix + path
	req, err := http.NewRequestWithContext(ctx, method, d.origin+path, strings.NewReader(body))
	if err != nil {
		return hubResult{}, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if signed {
		t := strconv.FormatInt(ts, 10)
		msg := strings.Join([]string{"megamind-directory-v1", d.slug, method, path, t, hash(body)}, "\n")
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(s.syncKey, []byte(msg)))
		req.Header.Set("Authorization", "MegamindDirectory ts="+t+",sig="+sig)
	}
	resp, err := s.hub.Do(req)
	if err != nil {
		return hubResult{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
	if err != nil {
		return hubResult{}, err
	}
	if len(data) > 4<<20 {
		return hubResult{}, fmt.Errorf("hub response too large")
	}
	date, _ := http.ParseTime(resp.Header.Get("Date"))
	return hubResult{resp.StatusCode, data, date}, nil
}

type delivery struct {
	destination
	id, account, kind, body string
	attempts                int
	removal                 bool
	lastTS, offset, rev     int64
}

func (s *site) sendDelivery(ctx context.Context, d delivery) {
	method, path := http.MethodPut, "/directory/members/"+d.account
	github := strings.HasPrefix(d.kind, "github-")
	if github {
		method, path = githubDeliveryRoute(d.kind)
	}
	switch d.kind {
	case "logout":
		method, path = http.MethodPost, path+"/sessions/revoke"
	case "delete", "replace":
		method, path = http.MethodPost, "/directory/deregister"
	}
	now := s.unix()
	ts := now + d.offset
	// Avoid a cached replay result across attempts, including after a manual wake.
	// A fresh signature is required after stale_signature, even if the retry is immediate.
	if ts == d.lastTS {
		ts++
	}
	if d.kind == "logout" || github {
		// Reserve a timestamp for each path so same-second deliveries cannot share
		// a replay key, including after a process restart.
		clockKey := d.account
		if github {
			clockKey = d.prefix + path
		}
		s.write(func(tx *sql.Tx) {
			var prev int64
			scan(tx.QueryRow(`SELECT ts FROM logout_clock WHERE company=? AND account=?`, d.slug, clockKey), &prev)
			if ts <= prev && d.offset == 0 {
				ts = prev + 1
			}
			exec(tx, `INSERT INTO logout_clock VALUES(?,?,?) ON CONFLICT(company,account) DO UPDATE SET ts=excluded.ts`, d.slug, clockKey, ts)
		})
	}
	var res hubResult
	var err error
	if github {
		res, err = s.sendGitHubDelivery(ctx, d, method, path, ts)
	} else {
		res, err = s.callHub(ctx, d.destination, method, path, d.body, ts, true)
	}
	if ctx.Err() != nil {
		return
	}
	s.write(func(tx *sql.Tx) {
		if count(tx, `SELECT count(*) FROM companies WHERE slug=? AND generation=?`, d.slug, d.generation) == 0 {
			return
		}
		deregister := d.kind == "delete" || d.kind == "replace"
		if err == nil && (res.status == 200 || (github && res.status >= 200 && res.status < 300)) {
			if deregister {
				var ack struct {
					Deregistered bool `json:"deregistered"`
				}
				if res.decode(&ack) == nil && ack.Deregistered {
					if d.kind == "delete" {
						finishDelete(tx, d.slug)
					} else {
						s.finishReplacement(tx, d.slug)
					}
					return
				}
			} else {
				exec(tx, `DELETE FROM deliveries WHERE id=?`, d.id)
				return
			}
		}
		if err == nil && res.isError(401, "stale_signature") {
			offset := d.offset
			if !res.date.IsZero() {
				offset = res.date.Unix() - s.unix()
			}
			delay := int64(1)
			if offset == d.offset && d.attempts > 0 {
				delay = retryDelay(d)
			}
			exec(tx, `UPDATE deliveries SET due=?,attempts=attempts+1,last_ts=?,clock_offset=? WHERE id=?`, s.unix()+delay, ts, offset, d.id)
			return
		}
		if deregister {
			exec(tx, `UPDATE jobs SET state='deregister_unconfirmed',step='deregister',error='Hub did not confirm deregistration' WHERE id=?`, d.id)
		}
		if d.kind == "member" && err == nil && res.isError(409, "link_required") {
			exec(tx, `UPDATE deliveries SET link_required=1,due=NULL,last_ts=? WHERE id=?`, ts, d.id)
			return
		}
		exec(tx, `UPDATE deliveries SET due=?,attempts=attempts+1,last_ts=? WHERE id=?`, s.unix()+retryDelay(d), ts, d.id)
	})
}
func retryDelay(d delivery) int64 {
	if d.removal {
		if d.attempts >= 5 {
			return 30
		}
		return 1 << d.attempts
	}
	if d.attempts >= 9 {
		return 300
	}
	return 1 << d.attempts
}

// A positive observation is about some device in this company, not this
// browser or current presence. Do not store hardware identifiers or history.
type registrationSnapshot struct {
	generation, at int64
	revisions      map[string]int64
}

func (s *site) reconcile(ctx context.Context, d destination) {
	type entry struct {
		Account    string
		Rev        int64
		State      string
		Registered bool `json:"has_exchange_device"`
	}
	res, err := s.callHub(ctx, d, http.MethodGet, "/directory/members", "", s.unix(), true)
	var remote []entry
	healthy := err == nil && res.status == 200 && res.decode(&remote) == nil && remote != nil
	if err == nil && res.isError(401, "stale_signature") {
		ts := s.unix() + 1
		if !res.date.IsZero() && res.date.Unix() != ts-1 {
			ts = res.date.Unix()
		}
		res, err = s.callHub(ctx, d, http.MethodGet, "/directory/members", "", ts, true)
		healthy = err == nil && res.status == 200 && res.decode(&remote) == nil && remote != nil
	}
	byAccount := map[string]int64{}
	seen := registrationSnapshot{d.generation, s.unix(), map[string]int64{}}
	for _, r := range remote {
		byAccount[r.Account] = r.Rev
		if r.Registered && r.State == "active" && r.Rev > 0 {
			seen.revisions[r.Account] = r.Rev
		}
	}
	s.write(func(tx *sql.Tx) {
		if count(tx, `SELECT count(*) FROM companies WHERE slug=? AND generation=? AND state='active'`, d.slug, d.generation) == 0 {
			return
		}
		exec(tx, `UPDATE deliveries SET due=?,attempts=0 WHERE company=? AND link_required=1 AND due IS NULL`, s.unix(), d.slug)
		if !healthy {
			return
		}
		exec(tx, `UPDATE companies SET last_health=? WHERE slug=?`, s.unix(), d.slug)
		var missing []string
		rows(tx, func(r *sql.Rows) {
			var id string
			var rev int64
			scan(r, &id, &rev)
			if byAccount[id] < rev {
				missing = append(missing, id)
			}
		}, `SELECT account,rev FROM memberships WHERE company=?`, d.slug)
		for _, id := range missing {
			if count(tx, `SELECT count(*) FROM deliveries WHERE company=? AND account=? AND kind='member'`, d.slug, id) == 0 {
				s.queueMember(tx, d.slug, id)
			}
		}
	})
	if healthy && len(seen.revisions) > 0 {
		s.registrations.Store(d.slug, seen)
	} else {
		s.registrations.Delete(d.slug)
	}
	s.kick()
}

type work struct {
	id  string
	run func()
}

func (s *site) dueWork(ctx context.Context) []work {
	if s.github != nil {
		s.scheduleGitHub()
	}
	var out []work
	rows(s.readDB, func(r *sql.Rows) {
		var d delivery
		scan(r, &d.slug, &d.origin, &d.prefix, &d.generation, &d.id, &d.account, &d.kind, &d.body, &d.attempts, &d.lastTS, &d.offset, &d.removal, &d.rev)
		key := d.kind + ":" + d.slug + ":" + d.account
		if strings.HasPrefix(d.kind, "github-") {
			key = "github:" + d.slug
		}
		out = append(out, work{key, func() { s.sendDelivery(ctx, d) }})
	}, `SELECT c.slug,c.origin,c.api_prefix,c.generation,d.id,d.account,d.kind,d.body,d.attempts,d.last_ts,d.clock_offset,d.removal,d.rev
 FROM deliveries d JOIN companies c ON d.company=c.slug
 WHERE d.due<=? AND (c.state='active' OR (c.state='deleting' AND d.kind='delete') OR (c.state='pending' AND d.kind='replace'))
 AND (d.kind!='member' OR NOT EXISTS (SELECT 1 FROM deliveries earlier
   WHERE earlier.company=d.company AND earlier.account=d.account AND earlier.kind='member' AND earlier.rev<d.rev))
 AND (? OR d.kind NOT LIKE 'github-%')
 AND (d.kind NOT LIKE 'github-%' OR NOT EXISTS (SELECT 1 FROM deliveries earlier
   WHERE earlier.company=d.company AND earlier.kind LIKE 'github-%' AND (
     earlier.rev<d.rev OR (earlier.rev=d.rev AND (
       (earlier.kind='github-config' AND d.kind IN ('github-token','github-sync')) OR
       (earlier.kind='github-token' AND d.kind='github-sync'))))))
 ORDER BY d.removal DESC,d.due`, s.unix(), s.github != nil)
	rows(s.readDB, func(r *sql.Rows) {
		var d destination
		var secret string
		scan(r, &d.slug, &d.origin, &d.prefix, &d.generation, &secret)
		out = append(out, work{"verify:" + d.slug, func() { s.verifyHub(ctx, d, secret) }})
	}, `SELECT slug,origin,api_prefix,generation,registration_secret FROM companies WHERE state='pending' AND verify_at<=? AND slug NOT IN (SELECT company FROM hub_replacements)`, s.unix())
	// Cap concurrent email work so it cannot starve directory changes.
	// Invitations only: login codes are never sent in the background.
	rows(s.readDB, func(r *sql.Rows) {
		var ref string
		scan(r, &ref)
		out = append(out, work{ref, func() { s.deliverInvite(strings.TrimPrefix(ref, "invite:")) }})
	}, `SELECT r.ref FROM mail_receipts r LEFT JOIN mail_outbox o ON o.ref=r.ref
 WHERE r.ref LIKE 'invite:%' AND r.state IN ('queued','retrying','sending') AND r.expires_at>? AND coalesce(o.due,0)<=?
 ORDER BY coalesce(o.due,0),r.expires_at LIMIT 2`, s.unix(), s.unix())
	out = append(out, s.eventWork(ctx)...)
	return out
}
func (s *site) periodic(ctx context.Context) []work {
	now := s.unix()
	s.write(func(tx *sql.Tx) {
		exec(tx, `DELETE FROM login_limits WHERE at<=?`, now-3600)
		for _, table := range []string{"onboarding_events", "mail_receipts", "mail_outbox", "mail_events", "login_codes", "browser_sessions", "auth_codes", "authorize_consents", "access_tokens", "github_states", "github_webhook_deliveries"} {
			exec(tx, `DELETE FROM `+table+` WHERE expires_at<=?`, now)
		}
		// Spent refresh tokens remain recognizable for the lifetime of the family.
		exec(tx, `DELETE FROM refresh_tokens WHERE family IN (SELECT id FROM families WHERE revoked=1) OR family IN (SELECT family FROM refresh_tokens WHERE spent=0 AND expires_at<=?)`, now)
		exec(tx, `DELETE FROM families WHERE NOT EXISTS (SELECT 1 FROM refresh_tokens WHERE family=families.id) AND NOT EXISTS (SELECT 1 FROM access_tokens WHERE family=families.id)`)
	})
	var out []work
	rows(s.readDB, func(r *sql.Rows) {
		var d destination
		scan(r, &d.slug, &d.origin, &d.prefix, &d.generation)
		out = append(out, work{"reconcile:" + d.slug, func() { s.reconcile(ctx, d) }})
	}, `SELECT slug,origin,api_prefix,generation FROM companies WHERE state='active'`)
	return out
}
func workerSafe(fn func()) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("directory worker failed: %v", p)
		}
	}()
	fn()
}

// wakeRetryDelay is the delay before the worker retries after the wake-time
// query fails.
const wakeRetryDelay = 5 * time.Second

// nextWakeDelay returns how long the worker sleeps before its next pass. A
// failed query is logged and yields wakeRetryDelay; it never panics.
func (s *site) nextWakeDelay() time.Duration {
	const idleDelay = 60 * time.Second
	now := s.unix()
	var earliest sql.NullInt64
	destination := ""
	if s.events != nil {
		destination = s.events.destination
	}
	err := s.readDB.QueryRow(`SELECT min(t) FROM (
		SELECT min(due) AS t FROM deliveries WHERE due IS NOT NULL
		UNION ALL SELECT min(due) AS t FROM github_refresh
 UNION ALL SELECT min(coalesce(o.due,0)) AS t FROM mail_receipts r LEFT JOIN mail_outbox o ON o.ref=r.ref
   WHERE r.ref LIKE 'invite:%' AND r.state IN ('queued','retrying','sending') AND r.expires_at>?
		UNION ALL SELECT min(due) AS t FROM onboarding_events WHERE destination=? AND expires_at>?
 UNION ALL SELECT min(verify_at) AS t FROM companies WHERE state='pending'
	)`, now, destination, now).Scan(&earliest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("directory worker: next wake query failed, retrying in %s: %v", wakeRetryDelay, err)
		return wakeRetryDelay
	}
	if !earliest.Valid {
		return idleDelay
	}
	delta := time.Duration(earliest.Int64-now) * time.Second
	if delta <= 0 {
		return 250 * time.Millisecond
	}
	if delta > idleDelay {
		return idleDelay
	}
	return delta
}

// One worker per database: a claim still marked 'sending' at start belongs to
// a process that stopped mid-send. Resolve it now instead of after the lease.
func (s *site) recoverMail() {
	s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE mail_outbox SET due=? WHERE ref IN (SELECT ref FROM mail_receipts WHERE state='sending')`, s.unix())
	})
}

func (s *site) worker(ctx context.Context) {
	workerSafe(s.recoverMail)
	timer := time.NewTimer(s.nextWakeDelay())
	defer timer.Stop()
	reconcile := time.NewTicker(10 * time.Minute)
	defer reconcile.Stop()
	busy := map[string]bool{}
	done := make(chan string, 16)
	var periodic []work
	for {
		select {
		case <-ctx.Done():
			for len(busy) > 0 {
				delete(busy, <-done)
			}
			return
		case id := <-done:
			delete(busy, id)
		case <-s.wake:
		case <-timer.C:
		case <-reconcile.C:
			workerSafe(func() { periodic = s.periodic(ctx) })
		}
		workerSafe(func() {
			launch := func(w work) bool {
				if busy[w.id] {
					return true
				}
				if len(busy) >= cap(done) {
					return false
				}
				busy[w.id] = true
				go func() { defer func() { done <- w.id }(); workerSafe(w.run) }()
				return true
			}
			for _, w := range s.dueWork(ctx) {
				if !launch(w) {
					break
				}
			}
			for len(periodic) > 0 && launch(periodic[0]) {
				periodic = periodic[1:]
			}
		})
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(s.nextWakeDelay())
	}
}
