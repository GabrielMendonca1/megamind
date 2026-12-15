package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"log"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fixture transport: every call is scripted; nothing leaves the process.
type mailFailure struct{ o sendOutcome }

func (e mailFailure) Error() string        { return "fixture: " + e.o.String() }
func (e mailFailure) outcome() sendOutcome { return e.o }
func failWith(o sendOutcome) error         { return mailFailure{o} }

type scriptMail struct {
	mu     sync.Mutex
	script []error // per call; nil accepts; the last entry repeats
	calls  int
	keys   []string
	bodies []string
	onSend func()
}

func (m *scriptMail) next(key, body string) error {
	m.mu.Lock()
	n := m.calls
	m.calls++
	m.keys = append(m.keys, key)
	m.bodies = append(m.bodies, body)
	hook := m.onSend
	m.mu.Unlock()
	if hook != nil {
		hook()
	}
	if len(m.script) == 0 {
		return nil
	}
	return m.script[min(n, len(m.script)-1)]
}
func (m *scriptMail) Send(to, subject, body string) error { return m.next("", body) }
func (m *scriptMail) count() int                          { m.mu.Lock(); defer m.mu.Unlock(); return m.calls }

// keyedMail deduplicates by key, like the Resend API.
type keyedMail struct{ *scriptMail }

func (m keyedMail) sendOnce(to, subject, body, key string) (string, error) {
	if err := m.next(key, body); err != nil {
		return "", err
	}
	return "49a3999c-0ce1-4ea6-ab68-afcd6dc2e794", nil
}

const invitee = "invitee@example.org"

func inviteFixture(t *testing.T, m mailer) (*fixture, *browserTest, newInvite) {
	t.Helper()
	f := newFixture(t, nil)
	owner := f.signIn(t, founderEmail)
	seedGitHubCompany(f, "arca", owner, nil)
	f.s.mail = m
	actor := f.s.browser(&http.Request{Header: http.Header{"Cookie": {owner.session.String()}}}).ID
	return f, owner, f.s.makeInvite("arca", actor, invitee, "creator")
}

// runMail runs the invitation jobs that are due now, as the worker would.
func runMail(f *fixture) int {
	n := 0
	for _, w := range f.s.dueWork(context.Background()) {
		if strings.HasPrefix(w.id, "invite:") {
			w.run()
			n++
		}
	}
	return n
}

func receipt(t *testing.T, f *fixture, id string) (state string, attempts int, due int64) {
	t.Helper()
	scan(f.s.readDB.QueryRow(`SELECT r.state,coalesce(o.attempts,0),coalesce(o.due,0) FROM mail_receipts r LEFT JOIN mail_outbox o ON o.ref=r.ref WHERE r.ref=?`, "invite:"+id), &state, &attempts, &due)
	return
}

func wantReceipt(t *testing.T, f *fixture, id, state string, attempts int) {
	t.Helper()
	if got, n, _ := receipt(t, f, id); got != state || n != attempts {
		t.Fatalf("receipt = %s/%d, want %s/%d", got, n, state, attempts)
	}
}

func captureLogs(t *testing.T) *bytes.Buffer {
	var logs bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return &logs
}

func TestInviteMailRetriesTransientDurablyWithOneKey(t *testing.T) {
	m := keyedMail{&scriptMail{script: []error{failWith(sendTransient), failWith(sendAmbiguous), nil}}}
	f, owner, inv := inviteFixture(t, m)
	logs := captureLogs(t)
	runMail(f)
	wantReceipt(t, f, inv.ID, "retrying", 1)
	pageContains(t, f.page(owner, "/companies/arca", nil), "Nova tentativa automática agendada")
	// Not before the scheduled time, however often the worker wakes up.
	if runMail(f) != 0 || m.count() != 1 {
		t.Fatal("retried before backoff")
	}
	_, _, due := receipt(t, f, inv.ID)
	if due-f.s.unix() != 30 {
		t.Fatalf("first backoff = %d", due-f.s.unix())
	}
	f.clock.Add(30)
	runMail(f)
	wantReceipt(t, f, inv.ID, "retrying", 2)
	f.clock.Add(60)
	runMail(f)
	wantReceipt(t, f, inv.ID, "accepted", 3)
	f.clock.Add(3600)
	runMail(f)
	if m.count() != 3 || m.keys[0] != m.keys[1] || m.keys[1] != m.keys[2] || len(m.keys[0]) != 32 {
		t.Fatalf("calls=%d keys=%v", m.count(), m.keys)
	}
	if !strings.Contains(m.bodies[2], inv.URL) {
		t.Fatal("retry lost the invitation link")
	}
	pageContains(t, f.page(owner, "/companies/arca", nil), "Entrega não confirmada")
	assertNoSecrets(t, "log", logs.String())
	if strings.Contains(logs.String(), invitee) || strings.Contains(logs.String(), inv.Code) {
		t.Fatalf("log leaked invitation data: %s", logs)
	}
}

func TestInviteMailRetryIsBounded(t *testing.T) {
	m := keyedMail{&scriptMail{script: []error{failWith(sendTransient)}}}
	f, owner, inv := inviteFixture(t, m)
	for i := 0; i < 20; i++ {
		runMail(f)
		f.clock.Add(inviteRetryCap)
	}
	if m.count() != inviteMailAttempts {
		t.Fatalf("calls = %d", m.count())
	}
	wantReceipt(t, f, inv.ID, "gave_up", inviteMailAttempts)
	pageContains(t, f.page(owner, "/companies/arca", nil), "após várias tentativas")
	var total int64
	for a := 1; a < inviteMailAttempts; a++ {
		total += inviteRetryDelay(a)
	}
	if total >= idempotencyWindow {
		t.Fatalf("retry schedule %ds exceeds the idempotency window", total)
	}
}

func TestInviteMailPermanentErrorIsNotRetried(t *testing.T) {
	for _, keyed := range []bool{true, false} {
		base := &scriptMail{script: []error{failWith(sendPermanent)}}
		var m mailer = base
		if keyed {
			m = keyedMail{base}
		}
		f, owner, inv := inviteFixture(t, m)
		runMail(f)
		f.clock.Add(86400)
		runMail(f)
		if base.count() != 1 {
			t.Fatalf("keyed=%v calls=%d", keyed, base.count())
		}
		wantReceipt(t, f, inv.ID, "rejected", 1)
		pageContains(t, f.page(owner, "/companies/arca", nil), "recusou o envio")
	}
}

// SMTP cannot deduplicate: a lost final reply leaves the outcome unknowable,
// so the invitation is never sent again automatically.
func TestInviteMailAmbiguousWithoutIdempotencyIsNotRetried(t *testing.T) {
	m := &scriptMail{script: []error{failWith(sendTransient), failWith(sendAmbiguous), nil}}
	f, owner, inv := inviteFixture(t, m)
	runMail(f)
	wantReceipt(t, f, inv.ID, "retrying", 1) // certainly not handed over: safe to retry
	f.clock.Add(30)
	runMail(f)
	wantReceipt(t, f, inv.ID, "uncertain", 2)
	f.clock.Add(86400)
	runMail(f)
	if m.count() != 2 {
		t.Fatalf("calls = %d", m.count())
	}
	pageContains(t, f.page(owner, "/companies/arca", nil), "Confira com o destinatário antes de reenviar")
}

func TestInviteMailProviderKeyConflictStops(t *testing.T) {
	m := keyedMail{&scriptMail{script: []error{failWith(sendUncertain)}}}
	f, _, inv := inviteFixture(t, m)
	runMail(f)
	f.clock.Add(86400)
	runMail(f)
	if m.count() != 1 {
		t.Fatalf("calls = %d", m.count())
	}
	wantReceipt(t, f, inv.ID, "uncertain", 1)
}

func TestInviteMailStopsWhenInvitationIsInvalidated(t *testing.T) {
	for _, tc := range []struct {
		name, sql, state string
		first            sendOutcome
	}{
		{"revoked", `UPDATE invites SET revoked=1`, "cancelled", sendTransient},
		{"used", `UPDATE invites SET used_at=1`, "cancelled", sendTransient},
		{"owner removed", `UPDATE memberships SET role='creator'`, "cancelled", sendTransient},
		{"company inactive", `UPDATE companies SET state='deleting'`, "cancelled", sendTransient},
		// An earlier attempt may have left: "cancelled" would be untrue.
		{"revoked after ambiguous", `UPDATE invites SET revoked=1`, "uncertain", sendAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := keyedMail{&scriptMail{script: []error{failWith(tc.first), nil}}}
			f, _, inv := inviteFixture(t, m)
			runMail(f)
			f.s.write(func(tx *sql.Tx) { exec(tx, tc.sql) })
			f.clock.Add(3600)
			runMail(f)
			if m.count() != 1 {
				t.Fatalf("calls = %d", m.count())
			}
			wantReceipt(t, f, inv.ID, tc.state, 1)
		})
	}
	// Expired receipts leave the queue (and are later removed) without a send.
	m := keyedMail{&scriptMail{script: []error{failWith(sendTransient)}}}
	f, _, _ := inviteFixture(t, m)
	runMail(f)
	f.clock.Add(8 * 86400)
	if runMail(f) != 0 || m.count() != 1 {
		t.Fatal("expired invitation still queued")
	}
	f.s.periodic(context.Background())
	if count(f.s.readDB, `SELECT count(*) FROM mail_outbox`)+count(f.s.readDB, `SELECT count(*) FROM mail_receipts`) != 0 {
		t.Fatal("expired delivery metadata retained")
	}
}

func TestInviteMailIdempotencyWindow(t *testing.T) {
	m := keyedMail{&scriptMail{script: []error{failWith(sendAmbiguous), nil}}}
	f, _, inv := inviteFixture(t, m)
	runMail(f)
	wantReceipt(t, f, inv.ID, "retrying", 1)
	// The provider forgets keys after 24 hours (e.g. a long outage).
	f.clock.Add(idempotencyWindow)
	runMail(f)
	if m.count() != 1 {
		t.Fatal("resent outside the idempotency window")
	}
	wantReceipt(t, f, inv.ID, "uncertain", 1)
}

func TestInviteMailConcurrentRunsSendOnce(t *testing.T) {
	block := make(chan struct{})
	m := keyedMail{&scriptMail{}}
	f, _, inv := inviteFixture(t, m)
	started := make(chan struct{}, 4)
	m.onSend = func() { started <- struct{}{}; <-block }
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); f.s.deliverInvite(inv.ID) }()
	}
	<-started
	time.Sleep(50 * time.Millisecond)
	close(block)
	wg.Wait()
	f.s.deliverInvite(inv.ID)
	if m.count() != 1 {
		t.Fatalf("calls = %d", m.count())
	}
	wantReceipt(t, f, inv.ID, "accepted", 1)
}

// reopen simulates a restart on the same database.
func reopen(t *testing.T, f *fixture, m mailer) *site {
	t.Helper()
	var seq int
	var name, path string
	scan(f.s.db.QueryRow(`PRAGMA database_list`), &seq, &name, &path)
	old := f.s
	old.close()
	s, err := openSite(path, site{issuer: old.issuer, key: old.key, syncKey: old.syncKey, mail: m, founders: old.founders, now: old.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s
}

func waitState(t *testing.T, s *site, id, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var state string
		scan(s.readDB.QueryRow(`SELECT state FROM mail_receipts WHERE ref=?`, "invite:"+id), &state)
		if state == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %q, want %q", state, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestInviteMailRecoversAfterRestart(t *testing.T) {
	for _, keyed := range []bool{true, false} {
		crash := &scriptMail{}
		f, _, inv := inviteFixture(t, keyedMail{crash})
		// The process dies while the provider call is in flight.
		crash.onSend = func() { panic("simulated crash") }
		workerSafe(func() { f.s.deliverInvite(inv.ID) })
		wantReceipt(t, f, inv.ID, "sending", 1)

		next := &scriptMail{}
		var m mailer = next
		if keyed {
			m = keyedMail{next}
		}
		s := reopen(t, f, m)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); s.worker(ctx) }()
		if keyed {
			// Same key as the interrupted attempt: the provider deduplicates.
			waitState(t, s, inv.ID, "accepted")
			if next.count() != 1 || next.keys[0] != crash.keys[0] {
				t.Fatalf("keys %v vs %v", next.keys, crash.keys)
			}
		} else {
			// Plain SMTP: the earlier attempt may have left; never send twice.
			waitState(t, s, inv.ID, "uncertain")
			if next.count() != 0 {
				t.Fatal("resent through a transport without idempotency")
			}
		}
		cancel()
		<-done
	}
}

func TestQueuedInviteSurvivesRestart(t *testing.T) {
	m := keyedMail{&scriptMail{script: []error{failWith(sendTransient)}}}
	f, _, inv := inviteFixture(t, m)
	runMail(f)
	next := keyedMail{&scriptMail{}}
	s := reopen(t, f, next)
	f.clock.Add(30)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.worker(ctx) }()
	waitState(t, s, inv.ID, "accepted")
	cancel()
	<-done
	if next.count() != 1 || next.keys[0] != m.keys[0] {
		t.Fatal("retry after restart changed the key or duplicated the send")
	}
}

// Login codes are sent while the person waits. A failure is reported in the
// request; nothing re-sends a code behind the user's back.
func TestLoginCodeIsNeverSentInBackground(t *testing.T) {
	f := newFixture(t, nil)
	m := &scriptMail{script: []error{failWith(sendTransient)}}
	f.s.mail = m
	errorCode(t, f.send(&browserTest{ip: "192.0.2.20"}, "user@example.test"), 503, "mail_unavailable")
	if m.count() != 1 {
		t.Fatalf("calls = %d", m.count())
	}
	if count(f.s.readDB, `SELECT count(*) FROM mail_receipts WHERE ref LIKE 'otp:%' AND state='failed'`) != 1 || count(f.s.readDB, `SELECT count(*) FROM mail_outbox`) != 0 {
		t.Fatal("login code receipt is not a final failure")
	}
	// Even a corrupted state cannot pull a login code into the retry queue.
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE mail_receipts SET state='retrying'`) })
	if len(f.s.dueWork(context.Background())) != 0 || f.s.nextWakeDelay() < 50*time.Second {
		t.Fatal("login code scheduled for background delivery")
	}
	for i := 0; i < 3; i++ {
		runMail(f)
		f.clock.Add(3600)
	}
	if m.count() != 1 {
		t.Fatal("login code re-sent in background")
	}
}

func TestSandboxReceiptsForCaptureServices(t *testing.T) {
	f := newFixture(t, nil)
	owner := f.signIn(t, founderEmail)
	seedGitHubCompany(f, "arca", owner, nil)
	f.s.mail = smtpMailer{host: "127.0.0.1", port: "1"} // unreachable loopback: classified, not sent
	actor := f.s.browser(&http.Request{Header: http.Header{"Cookie": {owner.session.String()}}}).ID
	inv := f.s.makeInvite("arca", actor, invitee, "creator")
	runMail(f)
	wantReceipt(t, f, inv.ID, "retrying", 1)
	if !sandboxMailer(smtpMailer{host: "mailpit", port: "1025"}) || sandboxMailer(smtpMailer{host: "smtp.example.com", port: "587"}) {
		t.Fatal("sandbox detection")
	}
	if mailLabel("sandbox", 0) == mailLabel("accepted", 0) {
		t.Fatal("capture indistinguishable from real acceptance")
	}
}

func TestSMTPErrorClassification(t *testing.T) {
	reply := func(code int) error { return &textproto.Error{Code: code, Msg: "<user@example.test> fixture"} }
	for _, tc := range []struct {
		stage string
		err   error
		final bool
		want  sendOutcome
	}{
		{"connect", errors.New("dial"), false, sendTransient},
		{"auth", reply(535), false, sendTransient},
		{"sender", reply(451), false, sendTransient},
		{"recipient", reply(450), false, sendTransient},
		{"recipient", reply(550), false, sendPermanent},
		{"data", reply(554), false, sendPermanent},
		{"data", errors.New("broken pipe"), false, sendTransient}, // interrupted DATA is discarded
		{"data", reply(451), true, sendTransient},                 // relay refused the message
		{"data", reply(552), true, sendPermanent},
		{"data", errors.New("i/o timeout"), true, sendAmbiguous}, // final reply lost
	} {
		err := smtpFail(tc.stage, tc.err, tc.final)
		if got := mailOutcome(err); got != tc.want {
			t.Errorf("%s %v final=%v: %v, want %v", tc.stage, tc.err, tc.final, got, tc.want)
		}
		if strings.Contains(err.Error(), "@") {
			t.Errorf("error leaks server text: %v", err)
		}
	}
	if mailOutcome(errors.New("unknown")) != sendAmbiguous {
		t.Error("unknown errors must not be assumed unsent")
	}
}

func TestResendErrorClassification(t *testing.T) {
	for status, want := range map[int]sendOutcome{0: sendAmbiguous, 500: sendAmbiguous, 503: sendAmbiguous, 429: sendTransient, 401: sendTransient, 403: sendTransient, 400: sendPermanent, 422: sendPermanent, 409: sendUncertain} {
		if got := (resendError{status: status}).outcome(); got != want {
			t.Errorf("%d: %v, want %v", status, got, want)
		}
	}
	if (resendError{status: 409, name: "concurrent_idempotent_requests"}).outcome() != sendTransient {
		t.Error("concurrent idempotent request")
	}
}

// End to end against the local Resend-compatible fake: one HTTP call per
// durable attempt, the same Idempotency-Key, and no in-request retry storm.
func TestInviteMailThroughResendFake(t *testing.T) {
	fake := &fakeResend{statuses: []int{503, 401, 200}}
	m, logs := testResend(t, fake)
	f, owner, inv := inviteFixture(t, m)
	runMail(f)
	wantReceipt(t, f, inv.ID, "retrying", 1)
	if fake.calls.Load() != 1 {
		t.Fatalf("calls = %d", fake.calls.Load())
	}
	f.clock.Add(30)
	runMail(f)
	f.clock.Add(60)
	runMail(f)
	wantReceipt(t, f, inv.ID, "accepted", 3)
	if fake.calls.Load() != 3 || fake.idem[0] != fake.idem[1] || fake.idem[1] != fake.idem[2] {
		t.Fatalf("calls=%d idem=%v", fake.calls.Load(), fake.idem)
	}
	if count(f.s.readDB, `SELECT count(*) FROM mail_receipts WHERE message_hash=?`, hash("49a3999c-0ce1-4ea6-ab68-afcd6dc2e794")) != 1 {
		t.Fatal("message not correlated for signed webhooks")
	}
	// Acceptance is not delivery: only a verified webhook can say "Entregue".
	w := f.page(owner, "/companies/arca", nil)
	pageContains(t, w, "Entrega não confirmada")
	if strings.Contains(w.Body.String(), "Entregue ao servidor") {
		t.Fatal("claimed delivery without a webhook")
	}
	assertNoSecrets(t, "log", logs.String())
}

func writeKey(t *testing.T, path string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
}

// Boot policy: a public site never starts with a capture mail service by
// accident; tests, local self-host and declared development still boot.
func TestBootRefusesCaptureMailOnPublicSites(t *testing.T) {
	dir := t.TempDir()
	writeKey(t, filepath.Join(dir, "oidc.pem"))
	writeKey(t, filepath.Join(dir, "sync.pem"))
	secretFile := filepath.Join(dir, "secret")
	if err := os.WriteFile(secretFile, []byte("fixture-only-value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{
		"CONTROL_OIDC_KEY": filepath.Join(dir, "oidc.pem"), "CONTROL_SYNC_KEY": filepath.Join(dir, "sync.pem"),
		"CONTROL_DB": filepath.Join(dir, "control.db"), "CONTROL_FOUNDERS": "", "CONTROL_OIDC_RETIRED_DIR": "",
		"SMTP_FROM": "login@example.test", "SMTP_USER": "", "SMTP_PASSWORD": "", "SMTP_PASSWORD_FILE": "",
		"RESEND_API_URL": "", "RESEND_API_KEY_FILE": "", "RESEND_WEBHOOK_SECRET_FILE": "",
		"ONBOARDING_HOOK_COMPANY": "", "ONBOARDING_HOOK_URL": "", "ONBOARDING_HOOK_SECRET_FILE": "",
		"GITHUB_APP_ID": "", "GITHUB_APP_SLUG": "", "GITHUB_APP_PRIVATE_KEY_FILE": "", "GITHUB_APP_CLIENT_ID": "",
		"GITHUB_APP_CLIENT_SECRET_FILE": "", "GITHUB_WEBHOOK_SECRET_FILE": "",
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		ok   bool
	}{
		{"selfhost --dev", map[string]string{"CONTROL_ISSUER": "https://megamind.localhost", "SMTP_HOST": "mailpit", "SMTP_PORT": "1025"}, true},
		{"e2e loopback relay", map[string]string{"CONTROL_ISSUER": "https://127.0.0.1:8443", "SMTP_HOST": "127.0.0.1", "SMTP_PORT": "2525"}, true},
		{"onboarding stage fixture", map[string]string{"CONTROL_ISSUER": "https://localhost:18443", "MAIL_TRANSPORT": "resend_api", "RESEND_API_URL": "http://mail:8090/emails", "RESEND_API_KEY_FILE": secretFile}, true},
		{"public site with mailpit", map[string]string{"CONTROL_ISSUER": "https://megamind.example.com", "SMTP_HOST": "mailpit", "SMTP_PORT": "1025"}, false},
		{"public site with mailpit on 587", map[string]string{"CONTROL_ISSUER": "https://megamind.example.com", "SMTP_HOST": "mailpit.internal", "SMTP_PORT": "587"}, false},
		{"public site with fixture API", map[string]string{"CONTROL_ISSUER": "https://megamind.example.com", "MAIL_TRANSPORT": "resend_api", "RESEND_API_URL": "http://mail:8090/emails", "RESEND_API_KEY_FILE": secretFile}, false},
		{"declared development", map[string]string{"CONTROL_ISSUER": "https://dev.example.com", "SMTP_HOST": "mailpit", "SMTP_PORT": "1025", "CONTROL_MAIL_CAPTURE": "1"}, true},
		{"ambiguous declaration", map[string]string{"CONTROL_ISSUER": "https://megamind.localhost", "SMTP_HOST": "mailpit", "SMTP_PORT": "1025", "CONTROL_MAIL_CAPTURE": "yes"}, false},
		{"production with declaration", map[string]string{"CONTROL_ISSUER": "https://megamind.example.com", "MAIL_TRANSPORT": "resend_api", "RESEND_API_KEY_FILE": secretFile, "CONTROL_REQUIRE_PRODUCTION_SMTP": "1", "CONTROL_MAIL_CAPTURE": "1"}, false},
		{"production local capture", map[string]string{"CONTROL_ISSUER": "https://megamind.localhost", "SMTP_HOST": "mailpit", "SMTP_PORT": "1025", "CONTROL_REQUIRE_PRODUCTION_SMTP": "1"}, false},
		{"production Resend", map[string]string{"CONTROL_ISSUER": "https://megamind.example.com", "MAIL_TRANSPORT": "resend_api", "RESEND_API_KEY_FILE": secretFile, "CONTROL_REQUIRE_PRODUCTION_SMTP": "1"}, true},
		{"production relay", map[string]string{"CONTROL_ISSUER": "https://megamind.example.com", "SMTP_HOST": "smtp.example.com", "SMTP_PORT": "587", "SMTP_USER": "fixture", "SMTP_PASSWORD_FILE": secretFile, "CONTROL_REQUIRE_PRODUCTION_SMTP": "1"}, true},
		{"self-host relay", map[string]string{"CONTROL_ISSUER": "https://megamind.example.com", "SMTP_HOST": "smtp.example.com", "SMTP_PORT": "587"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range base {
				t.Setenv(k, v)
			}
			for _, k := range []string{"MAIL_TRANSPORT", "SMTP_HOST", "SMTP_PORT", "CONTROL_MAIL_CAPTURE", "CONTROL_REQUIRE_PRODUCTION_SMTP"} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			s, err := configure()
			if s != nil {
				s.close()
			}
			if (err == nil) != tc.ok {
				t.Fatalf("configure() err = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && strings.Contains(err.Error(), "fixture-only-value") {
				t.Fatal("error leaked a secret")
			}
		})
	}
}

// A database written by 61d7b56 (no mail_outbox) keeps its queued invitation
// and delivers it after the upgrade.
func TestMailOutboxMigrationFromPreviousSchema(t *testing.T) {
	old, err := os.ReadFile("testdata/schema-61d7b56.sql")
	if err != nil {
		t.Fatal(err)
	}
	f, _, inv := inviteFixture(t, keyedMail{&scriptMail{}})
	var seq int
	var name, path string
	scan(f.s.db.QueryRow(`PRAGMA database_list`), &seq, &name, &path)
	f.s.close()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP TABLE mail_outbox`, string(old)} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	m := keyedMail{&scriptMail{}}
	s, err := openSite(path, site{issuer: f.s.issuer, key: f.s.key, syncKey: f.s.syncKey, mail: m, founders: f.s.founders, now: f.s.now})
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	f.s = s
	wantReceipt(t, f, inv.ID, "queued", 0)
	runMail(f)
	wantReceipt(t, f, inv.ID, "accepted", 1)
}
