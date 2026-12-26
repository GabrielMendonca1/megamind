package account

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEventRetryScopeAndSignature(t *testing.T) {
	f := newFixture(t)
	key := randBytes(32)
	var id string
	calls := 0
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, key)
		io.WriteString(mac, r.Header.Get("Megamind-Timestamp")+".")
		mac.Write(body)
		if r.Header.Get("Megamind-Signature") != "v1="+hex.EncodeToString(mac.Sum(nil)) {
			t.Error("wrong signature")
		}
		var e onboardingEvent
		err := json.Unmarshal(body, &e)
		if err != nil || e.Company != "arca" || e.Type != "invite.accepted" || e.ID != r.Header.Get("Idempotency-Key") {
			t.Error("wrong payload")
		}
		calls++
		if calls == 1 {
			id = e.ID
			w.WriteHeader(503)
			return
		}
		if id != e.ID {
			t.Error("retry ID changed")
		}
		w.WriteHeader(204)
	}))
	defer receiver.Close()
	f.s.Events = &eventHook{"arca", receiver.URL, "sink", key, receiver.Client()}
	f.s.write(func(tx *sql.Tx) {
		for _, org := range []string{"arca", "arca", "other"} {
			f.s.queueEvent(tx, org, "abc", "invite.accepted")
		}
	})
	run := func(n int) {
		t.Helper()
		jobs := f.s.dueEvents(context.Background())
		if len(jobs) != n {
			t.Fatalf("got %d events, expected %d", len(jobs), n)
		}
		for _, job := range jobs {
			job.run()
		}
	}
	run(1)
	run(0)
	if d := f.s.nextWakeDelay(); d > wakeIdleDelay/6 {
		t.Fatalf("the worker sleeps %s past the retry", d)
	}
	f.clock.Add(6)
	run(1)
	run(0)
	if count(f.s.readDB, "SELECT count(*) FROM onboarding_events WHERE status='sent' AND attempts=2") != 1 {
		t.Fatal("missing retry")
	}
}

// An invitation from creation to acceptance, through the running worker.
func TestOnboardingWebhookFollowsAnInvitation(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "arca", owner, nil)
	got := make(chan onboardingEvent, 8)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "friend@example.com") {
			t.Error("the event carries an e-mail address")
		}
		var e onboardingEvent
		_ = json.Unmarshal(raw, &e)
		got <- e
	}))
	defer receiver.Close()
	f.s.Events = &eventHook{"arca", receiver.URL, "sink", randBytes(32), receiver.Client()}
	f.start(t)
	inv := f.s.makeInvite("arca", f.accountOf(owner).ID, "friend@example.com", "creator")
	if e := <-got; e.Type != "invite.created" || e.Invitation != inv.ID {
		t.Fatalf("%+v", e)
	}
	friend := f.signIn(t, "friend@example.com")
	status(t, f.page(friend, "/invites/"+inv.Code, url.Values{}), 303)
	if e := <-got; e.Type != "invite.accepted" || e.Invitation != inv.ID {
		t.Fatalf("%+v", e)
	}
	eventually(t, func() bool {
		return count(f.s.readDB, `SELECT count(*) FROM onboarding_events WHERE status='sent'`) == 2
	})
	pageContains(t, f.page(owner, "/companies/arca", nil), "Entregas do webhook", "invite.accepted", "Entregue")
	notContains(t, f.page(friend, "/companies/arca", nil), "Entregas do webhook")
}

func TestLoadEventHook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(strings.Repeat("s", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	if hook, err := LoadEventHook(); hook != nil || err != nil {
		t.Fatal("on by default")
	}
	t.Setenv("ONBOARDING_HOOK_COMPANY", "arca")
	t.Setenv("ONBOARDING_HOOK_SECRET_FILE", path)
	for target, ok := range map[string]bool{"https://hooks.example.org/x": true, "http://hooks.example.org/x": false, "https://hooks.example.org/x?a=1": false, "https://u:p@hooks.example.org/": false, "https://hooks.example.org:8443/": false, "": false} {
		t.Setenv("ONBOARDING_HOOK_URL", target)
		if hook, err := LoadEventHook(); (err == nil) != ok || (hook != nil) != ok {
			t.Errorf("%q: %v", target, err)
		}
	}
}

func TestWebhookRefusesPrivateAddresses(t *testing.T) {
	for _, address := range []string{"10.2.3.4", "127.0.0.1", "169.254.169.254", "::1", "::ffff:192.168.1.1", "fe80::1", "fc00::20"} {
		lookup := func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr(address)}, nil
		}
		dial := func(context.Context, string, string) (net.Conn, error) {
			t.Errorf("Dial called with unsafe DNS result %s", address)
			return nil, fmt.Errorf("unexpected dial")
		}
		res, e := publicClient(lookup, dial).Get("https://example.com")
		if res != nil {
			res.Body.Close()
		}
		if e == nil || !strings.Contains(e.Error(), "non-public address") {
			t.Fatalf("unexpected result for %s: %v", address, e)
		}
	}
}

// A redirect would take a key, a token or a signed body to another address.
func TestOutgoingRequestsFollowNoRedirect(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, text := range map[string]string{"key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), "secret": "fixture"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, v := range map[string]string{"GITHUB_APP_ID": "1", "GITHUB_APP_SLUG": "app", "GITHUB_APP_CLIENT_ID": "id", "GITHUB_APP_PRIVATE_KEY_FILE": filepath.Join(dir, "key"),
		"GITHUB_APP_CLIENT_SECRET_FILE": filepath.Join(dir, "secret"), "GITHUB_WEBHOOK_SECRET_FILE": filepath.Join(dir, "secret")} {
		t.Setenv(name, v)
	}
	app, err := LoadGitHub()
	if err != nil {
		t.Fatal(err)
	}
	var elsewhere atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer target.Close()
	first := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	defer first.Close()
	public := publicClient(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	},
		func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, first.Listener.Addr().String())
		})
	for name, c := range map[string]*http.Client{"webhooks": public, "GitHub": app.http, "Resend": newResendMailer("", "", "").client} {
		at := first.URL
		if c == public {
			at = "http://example.com"
		}
		res, err := c.Post(at, "text/plain", strings.NewReader("secret"))
		if err != nil {
			t.Fatal(name, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusTemporaryRedirect || elsewhere.Load() != 0 {
			t.Errorf("%s followed a redirect", name)
		}
	}
}
