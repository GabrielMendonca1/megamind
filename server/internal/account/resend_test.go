package account

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const fakeKey = "re_fixture_secret_key"

type fakeResend struct {
	sync.Mutex
	calls    atomic.Int32
	statuses []int // per-call status; last one repeats
	idem     []string
	bodies   []map[string]any
	auth     []string
	delay    time.Duration
}

func (f *fakeResend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := int(f.calls.Add(1)) - 1
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.Lock()
	f.idem = append(f.idem, r.Header.Get("Idempotency-Key"))
	f.bodies = append(f.bodies, body)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.Unlock()
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
		w.WriteHeader(400)
		return
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-r.Context().Done():
			return
		}
	}
	status := 200
	if len(f.statuses) > 0 {
		status = f.statuses[min(n, len(f.statuses)-1)]
	}
	w.WriteHeader(status)
	if status == 200 {
		_, _ = w.Write([]byte(`{"id":"49a3999c-0ce1-4ea6-ab68-afcd6dc2e794"}`))
	} else {
		_, _ = w.Write([]byte(`{"name":"error","message":"echo ` + fakeKey + `"}`))
	}
}

func testResend(t *testing.T, f *fakeResend) (resendMailer, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	m := newResendMailer(srv.URL+"/emails", "login@example.test", fakeKey)
	m.backoff = time.Millisecond
	m.attemptTimeout = 200 * time.Millisecond
	m.deadline = 2 * time.Second
	var logs bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return m, &logs
}

func assertNoSecrets(t *testing.T, where string, text string) {
	t.Helper()
	for _, s := range []string{fakeKey, "123456", "user@example.test"} {
		if strings.Contains(text, s) {
			t.Fatalf("%s leaked %q: %s", where, s, text)
		}
	}
}

func TestResendSendsJSON(t *testing.T) {
	f := &fakeResend{}
	m, logs := testResend(t, f)
	if err := m.Send("user@example.test", "Megamind login code", "Your Megamind login code: 123456\r\n"); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 1 {
		t.Fatalf("calls = %d", f.calls.Load())
	}
	b := f.bodies[0]
	if f.auth[0] != "Bearer "+fakeKey || b["from"] != "login@example.test" || b["subject"] != "Megamind login code" || !strings.Contains(b["text"].(string), "123456") {
		t.Fatalf("unexpected request: %v %v", f.auth[0], b)
	}
	if to, _ := b["to"].([]any); len(to) != 1 || to[0] != "user@example.test" {
		t.Fatalf("to = %v", b["to"])
	}
	if len(f.idem[0]) != 32 {
		t.Fatalf("idempotency key = %q", f.idem[0])
	}
	if !strings.Contains(logs.String(), "id=49a3999c-0ce1-4ea6-ab68-afcd6dc2e794") {
		t.Fatalf("missing id in log: %s", logs)
	}
	assertNoSecrets(t, "log", logs.String())
}

func TestResendRetriesTransientWithSameIdempotencyKey(t *testing.T) {
	f := &fakeResend{statuses: []int{500, 429, 200}}
	m, logs := testResend(t, f)
	if err := m.Send("user@example.test", "s", "code 123456"); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 3 || f.idem[0] != f.idem[1] || f.idem[1] != f.idem[2] {
		t.Fatalf("calls=%d idem=%v", f.calls.Load(), f.idem)
	}
	// A new message gets a new idempotency key.
	if err := m.Send("user@example.test", "s", "code 123456"); err != nil {
		t.Fatal(err)
	}
	if f.idem[3] == f.idem[0] {
		t.Fatal("reused idempotency key across messages")
	}
	assertNoSecrets(t, "log", logs.String())
}

func TestResendRetryIsBounded(t *testing.T) {
	f := &fakeResend{statuses: []int{503}}
	m, logs := testResend(t, f)
	err := m.Send("user@example.test", "s", "code 123456")
	if err == nil || f.calls.Load() != 3 {
		t.Fatalf("err=%v calls=%d", err, f.calls.Load())
	}
	assertNoSecrets(t, "error", err.Error())
	assertNoSecrets(t, "log", logs.String())
}

func TestResendDoesNotRetryClientErrors(t *testing.T) {
	for _, status := range []int{400, 401, 403, 422} {
		f := &fakeResend{statuses: []int{status}}
		m, logs := testResend(t, f)
		err := m.Send("user@example.test", "s", "code 123456")
		if err == nil || f.calls.Load() != 1 {
			t.Fatalf("status %d: err=%v calls=%d", status, err, f.calls.Load())
		}
		assertNoSecrets(t, "error", err.Error())
		assertNoSecrets(t, "log", logs.String())
	}
}

func TestResendTimesOut(t *testing.T) {
	f := &fakeResend{delay: 5 * time.Second}
	m, logs := testResend(t, f)
	m.attemptTimeout = 50 * time.Millisecond
	m.deadline = 400 * time.Millisecond
	start := time.Now()
	err := m.Send("user@example.test", "s", "code 123456")
	if err == nil {
		t.Fatal("expected timeout")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("took %v", elapsed)
	}
	if f.calls.Load() != 3 {
		t.Fatalf("calls = %d", f.calls.Load())
	}
	assertNoSecrets(t, "error", err.Error())
	assertNoSecrets(t, "log", logs.String())
}

func TestResendRefusesRedirect(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer target.Close()
	redir := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	defer redir.Close()
	m := newResendMailer(redir.URL, "login@example.test", fakeKey)
	m.backoff = time.Millisecond
	if err := m.Send("user@example.test", "s", "b"); err == nil {
		t.Fatal("accepted redirect")
	}
	if leaked.Load() {
		t.Fatal("followed redirect with key")
	}
}

func TestLoadMailerTransport(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "smtp-password")
	if err := os.WriteFile(keyPath, []byte(fakeKey+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMTP_FROM", "Login@Example.test")
	t.Setenv("SMTP_HOST", "")
	t.Setenv("SMTP_PASSWORD", "")
	t.Setenv("SMTP_PASSWORD_FILE", "")
	t.Setenv("MEGAMIND_MAIL_CAPTURE", "")
	const public = "https://megamind.example.com"
	t.Setenv("MAIL_TRANSPORT", "resend_api")
	t.Setenv("RESEND_API_URL", "")
	t.Setenv("RESEND_API_KEY_FILE", keyPath)
	m, err := LoadMailer(public)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := m.(resendMailer)
	if !ok || r.key != fakeKey || r.from != "login@example.test" || r.endpoint != resendAPIURL {
		t.Fatalf("unexpected mailer %T", m)
	}
	t.Setenv("RESEND_API_URL", "http://127.0.0.1:1/emails")
	if _, err := LoadMailer(public); err == nil {
		t.Fatal("a public server accepted a non-Resend endpoint")
	}
	if _, err := LoadMailer("https://megamind.localhost"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RESEND_API_URL", "")
	t.Setenv("RESEND_API_KEY_FILE", "")
	if _, err := LoadMailer(public); err == nil {
		t.Fatal("accepted missing key file")
	}
	t.Setenv("RESEND_API_KEY_FILE", keyPath)
	if err := os.Chmod(keyPath, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMailer(public); err == nil {
		t.Fatal("accepted world-readable key file")
	} else {
		assertNoSecrets(t, "error", err.Error())
	}
	t.Setenv("MAIL_TRANSPORT", "carrier-pigeon")
	if _, err := LoadMailer(public); err == nil {
		t.Fatal("accepted unknown transport")
	}
	t.Setenv("MAIL_TRANSPORT", "")
	t.Setenv("SMTP_HOST", "mailpit")
	t.Setenv("SMTP_PORT", "1025")
	if m, err = LoadMailer("https://megamind.localhost"); err != nil {
		t.Fatal(err)
	} else if _, ok := m.(smtpMailer); !ok {
		t.Fatalf("default transport = %T", m)
	}
}

// The login flow reaches the Resend API end to end, and the code only travels in the request body.
func TestLoginCodeThroughResend(t *testing.T) {
	f := newFixture(t)
	fake := &fakeResend{}
	m, logs := testResend(t, fake)
	f.s.Mail = m
	b := &browserTest{ip: "192.0.2.10"}
	status(t, f.send(b, "user@example.test"), 200)
	if fake.calls.Load() != 1 {
		t.Fatalf("calls = %d", fake.calls.Load())
	}
	text, _ := fake.bodies[0]["text"].(string)
	if !strings.Contains(text, "Your Megamind login code: ") {
		t.Fatalf("body = %q", text)
	}
	code := strings.TrimSpace(strings.SplitN(strings.TrimPrefix(text, "Your Megamind login code: "), "\r", 2)[0])
	if len(code) != 6 || strings.Contains(logs.String(), code) {
		t.Fatalf("code %q missing or logged: %s", code, logs)
	}
	assertNoSecrets(t, "log", logs.String())
	fake.statuses = []int{401}
	errorCode(t, f.send(&browserTest{ip: "192.0.2.11"}, "other@example.test"), 503, "mail_unavailable")
}
