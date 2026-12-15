package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Opt-in, managed by the site operator. Never take an endpoint from a user's
// request. No account, email, device, code, link or provider payload is exported.
type eventSink struct {
	company, endpoint, destination string
	key                            []byte
	client                         *http.Client
}

func loadEventSink() (*eventSink, error) {
	slug, endpoint, path := os.Getenv("ONBOARDING_HOOK_COMPANY"), os.Getenv("ONBOARDING_HOOK_URL"), os.Getenv("ONBOARDING_HOOK_SECRET_FILE")
	if slug == "" && endpoint == "" && path == "" {
		return nil, nil
	}
	u, err := url.Parse(endpoint)
	if !slugOK(slug) || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Port() != "" && u.Port() != "443") {
		return nil, errors.New("invalid ONBOARDING_HOOK_COMPANY or ONBOARDING_HOOK_URL")
	}
	secret, err := readSecretFile("ONBOARDING_HOOK_SECRET_FILE", path)
	if err != nil {
		return nil, err
	}
	if len(secret) < 32 {
		return nil, errors.New("onboarding hook secret must have at least 32 bytes")
	}
	return &eventSink{slug, endpoint, hash(slug + "\n" + endpoint), []byte(secret), externalClient(nil, nil)}, nil
}
func (s *site) queueEvent(tx *sql.Tx, slug, invitation, kind string) {
	if s.events == nil || slug != s.events.company {
		return
	}
	now := s.unix()
	exec(tx, `INSERT INTO onboarding_events(id,destination,company,invitation,kind,created,due,expires_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(destination,invitation,kind) DO NOTHING`, secret(16), s.events.destination, slug, invitation, kind, now, now, now+7*86400)
}

// Called on both sides of the send/webhook race. Never forward OTP events.
func (s *site) queueMailEvent(tx *sql.Tx, messageHash string) {
	if s.events == nil || messageHash == "" {
		return
	}
	var slug, id string
	var phase int
	if scan(tx.QueryRow(`SELECT i.company,i.id,e.phase FROM mail_events e JOIN mail_receipts r ON r.message_hash=e.message_hash JOIN invites i ON r.ref='invite:'||i.id WHERE e.message_hash=? AND r.message_hash<>''`, messageHash), &slug, &id, &phase) {
		switch phase {
		case 2:
			s.queueEvent(tx, slug, id, "email.delivered")
		case 3:
			s.queueEvent(tx, slug, id, "email.failed")
		}
	}
}

type onboardingEvent struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Company    string `json:"company"`
	Invitation string `json:"invite_id"`
	Created    int64  `json:"created_at"`
}

func (s *site) eventWork(ctx context.Context) []work {
	if s.events == nil {
		return nil
	}
	var out []work
	rows(s.readDB, func(r *sql.Rows) {
		var e onboardingEvent
		var attempts int
		scan(r, &e.ID, &e.Type, &e.Company, &e.Invitation, &e.Created, &attempts)
		out = append(out, work{"event:" + e.ID, func() { s.sendEvent(ctx, e, attempts) }})
	}, `SELECT id,kind,company,invitation,created,attempts FROM onboarding_events WHERE destination=? AND company=? AND due<=? AND expires_at>? ORDER BY due,rowid LIMIT 2`, s.events.destination, s.events.company, s.unix(), s.unix())
	return out
}
func (s *site) sendEvent(ctx context.Context, e onboardingEvent, attempts int) {
	body, err := json.Marshal(e)
	must(err)
	ts := strconv.FormatInt(s.unix(), 10)
	mac := hmac.New(sha256.New, s.events.key)
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	req, err := http.NewRequestWithContext(ctx, "POST", s.events.endpoint, strings.NewReader(string(body)))
	must(err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Megamind-Timestamp", ts)
	req.Header.Set("Megamind-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("Idempotency-Key", e.ID)
	res, err := s.events.client.Do(req)
	status := 0
	if err == nil {
		status = res.StatusCode
		res.Body.Close()
	}
	if ctx.Err() != nil {
		return
	}
	state := "failed"
	var due any
	if status >= 200 && status < 300 {
		state = "sent"
	} else if attempts < 6 && (status == 0 || status == 408 || status == 429 || status >= 500) {
		state = "pending"
		due = s.unix() + int64(5<<attempts)
	}
	s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE onboarding_events SET attempts=attempts+1,status=?,due=? WHERE id=? AND attempts=?`, state, due, e.ID, attempts)
	})
}

type hookProgress struct {
	Kind, State, Date string
	Attempts          int
}

func (s *site) recentHooks(slug, actor string) (out []hookProgress) {
	if s.events == nil || slug != s.events.company {
		return
	}
	s.read(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		rows(tx, func(r *sql.Rows) {
			var item hookProgress
			var created int64
			scan(r, &item.Kind, &item.State, &item.Attempts, &created)
			item.Date = date(created)
			switch item.State {
			case "pending":
				item.State = "Pendente"
			case "sent":
				item.State = "Entregue"
			case "failed":
				item.State = "Falhou"
			}
			out = append(out, item)
		}, `SELECT kind,status,attempts,created FROM onboarding_events WHERE company=? AND destination=? ORDER BY created DESC,rowid DESC LIMIT 20`, slug, s.events.destination)
	})
	return
}
