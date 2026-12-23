package account

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"
)

// The background work of the accounts: invitation e-mail, the onboarding
// webhook and cleanup.

type work struct {
	id  string
	run func()
}

func (s *Server) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

const (
	mailAtOnce     = 2
	workAtOnce     = 4
	cleanupEvery   = 10 * time.Minute
	wakeRetryDelay = 5 * time.Second
	wakeIdleDelay  = time.Minute
	invitesDue     = ` FROM mail_receipts r LEFT JOIN mail_outbox o ON o.ref=r.ref
 WHERE r.ref LIKE 'invite:%' AND r.state IN ('queued','retrying','sending') AND r.expires_at>?`
)

// dueInvites are the invitations whose e-mail should be tried now. Login codes
// are never sent in the background.
func (s *Server) dueInvites() (ids []string) {
	rows(s.readDB, func(r *sql.Rows) {
		var ref string
		scan(r, &ref)
		ids = append(ids, strings.TrimPrefix(ref, "invite:"))
	}, `SELECT r.ref`+invitesDue+` AND coalesce(o.due,0)<=? ORDER BY coalesce(o.due,0),r.expires_at LIMIT ?`, s.unix(), s.unix(), mailAtOnce)
	return
}

func (s *Server) cleanup() {
	now := s.unix()
	s.write(func(tx *sql.Tx) {
		exec(tx, `DELETE FROM login_limits WHERE at<=?`, now-3600)
		for _, table := range []string{"onboarding_events", "mail_receipts", "mail_outbox", "mail_events", "login_codes", "login_links", "browser_sessions", "auth_codes", "authorize_consents", "access_tokens", "old_mm_assertions", "github_states", "github_webhook_deliveries"} {
			exec(tx, `DELETE FROM `+table+` WHERE expires_at<=?`, now)
		}
		// Spent refresh tokens remain recognizable for the lifetime of the family.
		exec(tx, `DELETE FROM refresh_tokens WHERE family IN (SELECT id FROM families WHERE revoked=1) OR family IN (SELECT family FROM refresh_tokens WHERE spent=0 AND expires_at<=?)`, now)
		exec(tx, `DELETE FROM families WHERE NOT EXISTS (SELECT 1 FROM refresh_tokens WHERE family=families.id) AND NOT EXISTS (SELECT 1 FROM access_tokens WHERE family=families.id) AND id NOT IN (SELECT family FROM agent_connections)`)
		for _, table := range []string{"webhook_subs", "webhook_verified"} {
			exec(tx, `DELETE FROM `+table+` WHERE expires_at<=?`, now)
		}
	})
	s.forgetAgents()
	if err := s.Machines.Expire(s.now()); err != nil {
		s.auditPurgeErrors.Add(1)
		log.Printf("the audit of the machines was not cleaned: %v", err)
	}
}

func workerSafe(fn func()) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("background work failed: %v", p)
		}
	}()
	fn()
}

// nextWakeDelay returns how long the worker sleeps before its next pass. A
// failed query is logged and yields wakeRetryDelay; it never panics.
func (s *Server) nextWakeDelay() time.Duration {
	now, destination := s.unix(), ""
	if s.Events != nil {
		destination = s.Events.destination
	}
	var earliest sql.NullInt64
	err := s.readDB.QueryRow(`SELECT min(t) FROM (SELECT min(coalesce(o.due,0)) AS t`+invitesDue+`
 UNION ALL SELECT min(due) FROM onboarding_events WHERE destination=? AND expires_at>?)`, now, destination, now).Scan(&earliest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("background work: next wake query failed, retrying in %s: %v", wakeRetryDelay, err)
		return wakeRetryDelay
	}
	if !earliest.Valid {
		return wakeIdleDelay
	}
	return min(max(time.Duration(earliest.Int64-now)*time.Second, 250*time.Millisecond), wakeIdleDelay)
}

// recoverMail: one worker per database, so an e-mail still marked 'sending' at
// the start belongs to a process that stopped mid-send. Resolve it now instead
// of after its lease.
func (s *Server) recoverMail() {
	s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE mail_outbox SET due=? WHERE ref IN (SELECT ref FROM mail_receipts WHERE state='sending')`, s.unix())
	})
}

// dueWork is what should start now. Work with the same id never overlaps.
func (s *Server) dueWork(ctx context.Context) (out []work) {
	for _, id := range s.dueInvites() {
		out = append(out, work{"invite:" + id, func() { s.deliverInvite(id) }})
	}
	out = append(out, s.dueOwnersSync(ctx)...)
	return append(out, s.dueEvents(ctx)...)
}

// Work runs until ctx ends, and returns after the work in progress.
func (s *Server) Work(ctx context.Context) {
	workerSafe(s.recoverMail)
	hooks := make(chan struct{})
	go func() { defer close(hooks); s.runWebhooks(ctx) }()
	defer func() { <-hooks }()
	timer := time.NewTimer(s.nextWakeDelay())
	defer timer.Stop()
	clean := time.NewTicker(cleanupEvery)
	defer clean.Stop()
	busy := map[string]bool{}
	done := make(chan string)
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
		case <-clean.C:
			workerSafe(s.cleanup)
		}
		workerSafe(func() {
			for _, w := range s.dueWork(ctx) {
				if busy[w.id] || len(busy) >= workAtOnce {
					continue
				}
				busy[w.id] = true
				go func() { defer func() { done <- w.id }(); workerSafe(w.run) }()
			}
		})
		timer.Reset(s.nextWakeDelay())
	}
}
