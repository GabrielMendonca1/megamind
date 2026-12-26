package account

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const issuer = "https://megamind.test"
const founderEmail = "founder@example.com"
const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
const challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
const loopback = "http://127.0.0.1:35123/callback"

type testMail struct {
	sync.Mutex
	byEmail map[string]string
}

func (m *testMail) Send(to, subject, body string) error {
	if subject == "Megamind login code" {
		m.Lock()
		defer m.Unlock()
		m.byEmail[to] = regexp.MustCompile(`[0-9]{6}`).FindString(body)
	}
	return nil
}
func (m *testMail) code(to string) string { m.Lock(); defer m.Unlock(); return m.byEmail[to] }

type browserTest struct {
	session, login *http.Cookie
	ip             string
}
type fixture struct {
	s       *Server
	mail    *testMail
	clock   atomic.Int64
	handler http.Handler
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{mail: &testMail{byEmail: map[string]string{}}}
	f.clock.Store(time.Now().Unix())
	f.open(t, Config{URL: issuer, Data: t.TempDir(), Mail: f.mail})
	return f
}

// open starts the server on c.Data; the clock is the test's.
func (f *fixture) open(t *testing.T, c Config) {
	t.Helper()
	c.now = func() time.Time { return time.Unix(f.clock.Load(), 0) }
	s, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	f.s, f.handler = s, s.Handler()
}

// restart stops the server and starts it on the same files.
func (f *fixture) restart(t *testing.T) {
	t.Helper()
	f.s.Close()
	f.open(t, f.s.Config)
}

// company creates a company owned by owner, with creator as a member.
func (f *fixture) company(t *testing.T, slug string, owner, creator *browserTest) {
	t.Helper()
	if err := f.s.AddCompany(slug, slug, f.accountOf(owner).Email); err != nil {
		t.Fatal(err)
	}
	if creator != nil {
		c := f.s.company(slug)
		f.s.write(func(tx *sql.Tx) {
			exec(tx, `INSERT INTO memberships(company,account,role,joined,state) VALUES(?,?,'creator',?,'active')`, slug, f.accountOf(creator).ID, f.s.unix())
			f.s.tell(tx, c, slug, f.accountOf(creator).ID)
		})
	}
}
func (f *fixture) start(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.Work(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

// do answers r.
func (f *fixture) do(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// request is one of the browser b (nil: of a program), which keeps the cookies
// it is given and never forgets one: a session the server ended is presented
// again. headers are pairs.
func (f *fixture) request(b *browserTest, method, path, token, kind, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, issuer+path, strings.NewReader(body))
	if kind != "" {
		r.Header.Set("Content-Type", kind)
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set("Origin", issuer)
	if b != nil {
		if b.login != nil {
			r.AddCookie(b.login)
		}
		if b.session != nil {
			r.AddCookie(b.session)
		}
		if b.ip != "" {
			r.RemoteAddr = b.ip + ":1234"
		}
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := f.do(r)
	for _, c := range w.Result().Cookies() {
		switch {
		case b == nil || c.MaxAge < 0:
		case c.Name == loginCookie:
			b.login = c
		case c.Name == sessionCookie:
			b.session = c
		}
	}
	return w
}
func status(t *testing.T, r *httptest.ResponseRecorder, want int) {
	t.Helper()
	if r.Code != want {
		t.Fatalf("status = %d, want %d: %s", r.Code, want, r.Body)
	}
}
func parse[T any](t *testing.T, r *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if e := json.Unmarshal(r.Body.Bytes(), &v); e != nil {
		t.Fatalf("invalid response: %v: %s", e, r.Body)
	}
	return v
}
func errorCode(t *testing.T, r *httptest.ResponseRecorder, n int, code string) {
	t.Helper()
	status(t, r, n)
	if v := parse[map[string]string](t, r)["error"]; v != code {
		t.Fatalf("error = %q, want %q", v, code)
	}
}
func (f *fixture) send(b *browserTest, email string) *httptest.ResponseRecorder {
	return f.request(b, "POST", "/login/send", "", "application/x-www-form-urlencoded", url.Values{"email": {email}}.Encode())
}
func (f *fixture) verify(b *browserTest, email, code string) *httptest.ResponseRecorder {
	return f.request(b, "POST", "/login/verify", "", "application/x-www-form-urlencoded", url.Values{"email": {email}, "code": {code}}.Encode())
}

var loginIP atomic.Int32

// signIn is from an address of its own, below the login budget of one.
func (f *fixture) signIn(t *testing.T, email string) *browserTest {
	t.Helper()
	b := &browserTest{ip: fmt.Sprintf("203.0.113.%d", loginIP.Add(1)%250+1)}
	status(t, f.send(b, email), 200)
	status(t, f.verify(b, email, f.mail.code(email)), 303)
	return b
}
func (f *fixture) api(method, path, token, body string) *httptest.ResponseRecorder {
	return f.request(nil, method, "/api"+path, token, "application/json", body)
}
func (f *fixture) token(v url.Values) *httptest.ResponseRecorder {
	return f.request(nil, "POST", "/token", "", "application/x-www-form-urlencoded", v.Encode())
}
func authQuery(client, redirect string) url.Values {
	return url.Values{"client_id": {client}, "redirect_uri": {redirect}, "scope": {"openid"}, "response_type": {"code"}, "state": {"state +/"}, "nonce": {"rp-nonce"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
}

var consentToken = regexp.MustCompile(`name="consent" value="([^"]+)"`)

func (f *fixture) authorizes(t *testing.T, b *browserTest, client, redirect string) url.Values {
	t.Helper()
	w := f.request(b, "GET", "/authorize?"+authQuery(client, redirect).Encode(), "", "", "")
	status(t, w, 200)
	consent := consentToken.FindStringSubmatch(w.Body.String())
	if consent == nil {
		t.Fatalf("missing consent input in %q", w.Body)
	}
	w = f.request(b, "POST", "/authorize", "", "application/x-www-form-urlencoded", url.Values{"consent": {consent[1]}}.Encode())
	status(t, w, 303)
	location, e := url.Parse(w.Header().Get("Location"))
	if e != nil {
		t.Fatal(e)
	}
	params := location.Query()
	location.RawQuery = ""
	if location.String() != redirect || params.Get("state") != "state +/" || params.Get("code") == "" {
		t.Fatalf("unexpected callback: %q", w.Header().Get("Location"))
	}
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {redirect}, "code_verifier": {verifier}, "code": {params.Get("code")}}
}
func (f *fixture) authenticate(t *testing.T, b *browserTest, client, redirect string) map[string]any {
	t.Helper()
	w := f.token(f.authorizes(t, b, client, redirect))
	status(t, w, 200)
	return parse[map[string]any](t, w)
}
func access(v map[string]any) string { return v["access_token"].(string) }
func (f *fixture) verifyJWT(t *testing.T, jwt string) (map[string]any, map[string]any) {
	t.Helper()
	w := f.request(nil, "GET", "/.well-known/jwks.json", "", "", "")
	status(t, w, 200)
	jwks := parse[struct{ Keys []map[string]string }](t, w)
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatal("expected signed JWT")
	}
	var h, c map[string]any
	for i, d := range []any{&h, &c} {
		b, e := raw64.DecodeString(parts[i])
		if e != nil || json.Unmarshal(b, d) != nil {
			t.Fatal("malformed JWT")
		}
	}
	sig, e := raw64.DecodeString(parts[2])
	if e != nil {
		t.Fatal(e)
	}
	for _, jwk := range jwks.Keys {
		if jwk["kid"] == h["kid"] && jwk["alg"] == "EdDSA" && h["alg"] == "EdDSA" {
			p, e := raw64.DecodeString(jwk["x"])
			if e == nil && len(p) == ed25519.PublicKeySize && ed25519.Verify(p, []byte(parts[0]+"."+parts[1]), sig) {
				return h, c
			}
		}
	}
	t.Fatal("JWT signature not verified against JWKS")
	return nil, nil
}
func eventually(t *testing.T, fn func() bool) {
	t.Helper()
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestEmailCodes(t *testing.T) {
	t.Run("resend, binding, single use and expiry", func(t *testing.T) {
		f := newFixture(t)
		b, other := &browserTest{}, &browserTest{}
		status(t, f.send(b, " Test@Example.com "), 200)
		old := f.mail.code("test@example.com")
		if len(old) != 6 {
			t.Fatal("missing code")
		}
		status(t, f.send(b, "test@example.com"), 200)
		code := f.mail.code("test@example.com")
		errorCode(t, f.verify(b, "test@example.com", old), 400, "invalid_code")
		errorCode(t, f.verify(other, "test@example.com", code), 400, "invalid_code")
		errorCode(t, f.verify(b, "other@example.com", code), 400, "invalid_code")
		status(t, f.verify(b, "TEST@example.com", code), 303)
		errorCode(t, f.verify(b, "test@example.com", code), 400, "invalid_code")
		status(t, f.send(other, "other@example.com"), 200)
		f.clock.Add(600)
		errorCode(t, f.verify(other, "other@example.com", f.mail.code("other@example.com")), 400, "invalid_code")
	})
	t.Run("send budgets per email and source", func(t *testing.T) {
		f := newFixture(t)
		b := &browserTest{ip: "192.0.2.1"}
		for range 5 {
			status(t, f.send(b, "mail@example.com"), 200)
		}
		b.ip = "192.0.2.2"
		errorCode(t, f.send(b, "MAIL@example.com"), 429, "rate_limited")
		for i := range 20 {
			status(t, f.send(b, fmt.Sprintf("test%d@example.com", i)), 200)
		}
		errorCode(t, f.send(b, "different@example.com"), 429, "rate_limited")
		f.clock.Add(3600)
		status(t, f.send(b, "mail@example.com"), 200)
	})
	t.Run("verification budget belongs to the challenge", func(t *testing.T) {
		f := newFixture(t)
		const email = "mail@example.com"
		legit := &browserTest{ip: "192.0.2.1"}
		status(t, f.send(legit, email), 200)
		code := f.mail.code(email)
		for range 4 {
			other := &browserTest{ip: legit.ip}
			status(t, f.send(other, email), 200)
			for range 10 {
				errorCode(t, f.verify(other, email, "x"), 400, "invalid_code")
			}
			errorCode(t, f.verify(other, email, f.mail.code(email)), 429, "rate_limited")
		}
		errorCode(t, f.send(legit, email), 429, "rate_limited")
		status(t, f.verify(legit, email, code), 303)
	})
	t.Run("submitted email does not spend the victim's verification budget", func(t *testing.T) {
		f := newFixture(t)
		const victim = "victim@example.com"
		attacker := &browserTest{ip: "192.0.2.9", login: &http.Cookie{Name: loginCookie, Value: secret(32)}}
		for range 60 {
			errorCode(t, f.verify(attacker, victim, "123456"), 400, "invalid_code")
		}
		own := &browserTest{ip: attacker.ip}
		status(t, f.send(own, "attacker@example.com"), 200)
		for range 10 {
			errorCode(t, f.verify(own, victim, "123456"), 400, "invalid_code")
		}
		if n := count(f.s.readDB, `SELECT count(*) FROM login_limits WHERE kind='verify' AND email=?`, victim); n != 0 {
			t.Fatalf("victim charged %d verify attempts", n)
		}
		legit := &browserTest{ip: "192.0.2.1"}
		status(t, f.send(legit, victim), 200)
		status(t, f.verify(legit, victim, f.mail.code(victim)), 303)
		// Unknown txns still spend the source IP budget.
		for range 200 - 70 {
			errorCode(t, f.verify(attacker, victim, "123456"), 400, "invalid_code")
		}
		errorCode(t, f.verify(attacker, victim, "123456"), 429, "rate_limited")
	})
	t.Run("spent email budget looks like an unknown challenge", func(t *testing.T) {
		f := newFixture(t)
		const email = "mail@example.com"
		live := &browserTest{ip: "192.0.2.1"}
		status(t, f.send(live, email), 200)
		f.s.write(func(tx *sql.Tx) {
			for range 50 {
				exec(tx, `INSERT INTO login_limits VALUES ('verify',?,'192.0.2.50',?)`, email, f.s.unix())
			}
		})
		unknown := &browserTest{ip: live.ip, login: &http.Cookie{Name: loginCookie, Value: secret(32)}}
		want := f.verify(unknown, email, "123456")
		errorCode(t, want, 400, "invalid_code")
		for _, code := range []string{"123456", f.mail.code(email)} {
			got := f.verify(live, email, code)
			if got.Code != want.Code || got.Body.String() != want.Body.String() || !reflect.DeepEqual(got.Header(), want.Header()) {
				t.Fatalf("live challenge at email limit answered %d %v %s, unknown txn %d %v %s", got.Code, got.Header(), got.Body, want.Code, want.Header(), want.Body)
			}
		}
		if n := count(f.s.readDB, `SELECT count(*) FROM login_attempts`); n != 0 {
			t.Fatalf("codes were checked past the email budget: %d attempt rows", n)
		}
	})
}

func TestAppOIDCAndRefreshFamilies(t *testing.T) {
	f := newFixture(t)
	b := f.signIn(t, "guest@example.com")
	discovery := f.request(nil, "GET", "/.well-known/openid-configuration", "", "", "")
	status(t, discovery, 200)
	if doc := parse[map[string]any](t, discovery); doc["issuer"] != issuer || doc["jwks_uri"] != issuer+"/.well-known/jwks.json" {
		t.Fatal(doc)
	}
	for _, p := range []string{"nonce", "state", "code_challenge_method"} {
		q := authQuery(appClient, loopback)
		q.Del(p)
		status(t, f.request(b, "GET", "/authorize?"+q.Encode(), "", "", ""), 400)
	}
	for _, r := range []string{"http://localhost:35123/callback", "http://127.0.0.1:35123/callback?bad=1", "megamind://elsewhere/callback"} {
		status(t, f.request(b, "GET", "/authorize?"+authQuery(appClient, r).Encode(), "", "", ""), 400)
	}
	v := f.authorizes(t, b, appClient, loopback)
	v.Set("code_verifier", strings.Repeat("X", 43))
	errorCode(t, f.token(v), 400, "invalid_grant")
	v.Set("code_verifier", verifier)
	result := f.token(v)
	status(t, result, 200)
	errorCode(t, f.token(v), 400, "invalid_grant")
	first := parse[map[string]any](t, result)
	profile := parse[account](t, f.api("GET", "/me", access(first), ""))
	_, c := f.verifyJWT(t, first["id_token"].(string))
	if c["aud"] != appClient || c["azp"] != appClient || c["iss"] != issuer || c["sub"] != profile.ID || c["nonce"] != "rp-nonce" {
		t.Fatal(c)
	}
	empty := f.api("GET", "/me/companies", access(first), "")
	status(t, empty, 200)
	if strings.TrimSpace(empty.Body.String()) != "[]" {
		t.Fatal(empty.Body)
	}
	second := f.authenticate(t, b, appClient, "megamind://auth/callback")
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {appClient}, "refresh_token": {first["refresh_token"].(string)}}
	rotated := f.token(refresh)
	status(t, rotated, 200)
	next := parse[map[string]any](t, rotated)
	if next["refresh_token"] == first["refresh_token"] {
		t.Fatal("refresh not rotated")
	}
	// A lost rotation response: replaying the old token within the grace
	// window replaces the unused successor instead of revoking the family.
	retried := f.token(refresh)
	status(t, retried, 200)
	retry := parse[map[string]any](t, retried)
	stale := url.Values{"grant_type": {"refresh_token"}, "client_id": {appClient}, "refresh_token": {next["refresh_token"].(string)}}
	status(t, f.api("GET", "/me", access(next), ""), 200)
	// The replaced successor is now spent; presenting it is theft.
	errorCode(t, f.token(stale), 400, "invalid_grant")
	status(t, f.api("GET", "/me", access(retry), ""), 401)
	// A fresh family: reuse after the grace window revokes it.
	first = f.authenticate(t, b, appClient, loopback)
	refresh.Set("refresh_token", first["refresh_token"].(string))
	next = parse[map[string]any](t, f.token(refresh))
	f.clock.Add(refreshReuseGrace + 1)
	errorCode(t, f.token(refresh), 400, "invalid_grant")
	for _, token := range []string{access(first), access(next)} {
		status(t, f.api("GET", "/me", token, ""), 401)
	}
	refresh.Set("refresh_token", next["refresh_token"].(string))
	errorCode(t, f.token(refresh), 400, "invalid_grant")
	status(t, f.api("GET", "/me", access(second), ""), 200)
	status(t, f.request(b, "POST", "/logout-all", "", "", ""), 303)
	status(t, f.api("GET", "/me", access(second), ""), 401)
}

// The address of the app is checked again at each step, whatever was stored.
func TestAppCodesGoOnlyToTheApp(t *testing.T) {
	f := newFixture(t)
	b := f.signIn(t, founderEmail)
	const evil = "https://evil.example/callback"
	w := f.request(b, "GET", "/authorize?"+authQuery(appClient, loopback).Encode(), "", "", "")
	consent := consentToken.FindStringSubmatch(w.Body.String())[1]
	exec(f.s.db, `UPDATE authorize_consents SET redirect=?`, evil)
	w = f.request(b, "POST", "/authorize", "", "application/x-www-form-urlencoded", url.Values{"consent": {consent}}.Encode())
	errorCode(t, w, 400, "invalid_request")
	v := f.authorizes(t, b, appClient, loopback)
	exec(f.s.db, `UPDATE auth_codes SET redirect=?`, evil)
	v.Set("redirect_uri", evil)
	errorCode(t, f.token(v), 400, "invalid_grant")
	exec(f.s.db, `UPDATE auth_codes SET redirect=?`, loopback)
	v.Set("redirect_uri", loopback)
	status(t, f.token(v), 200)
}

func TestReadPoolWhileWriterIsBusy(t *testing.T) {
	f := newFixture(t)
	browser := f.signIn(t, founderEmail)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	writer, err := f.s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.Exec(`DELETE FROM browser_sessions`); err != nil {
		t.Fatal(err)
	}

	// Three occupied reader connections leave room for health and for a
	// signed-in page to see the committed session, not the writer's deletion.
	for range 3 {
		conn, err := f.s.readDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	status(t, f.request(browser, "GET", "/api/health", "", "", ""), 200)
	status(t, f.request(browser, "GET", "/app", "", "", ""), 200)
	fourth, err := f.s.readDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer fourth.Close()
	blocked, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if extra, err := f.s.readDB.Conn(blocked); err != context.DeadlineExceeded {
		if extra != nil {
			extra.Close()
		}
		t.Fatalf("fifth reader: got %v, want deadline exceeded", err)
	}
	if _, err := fourth.ExecContext(ctx, `DELETE FROM browser_sessions`); err == nil {
		t.Fatal("reader allowed a write")
	} else if err, ok := err.(interface{ Code() int }); !ok || err.Code()&0xff != 8 {
		t.Fatalf("reader did not reject write as read-only: %v", err)
	}
	if got := f.s.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("got %d writer connections, want 1", got)
	}
}

func TestTokenAdmissionWithWriterBusy(t *testing.T) {
	f := newFixture(t)
	b := f.signIn(t, founderEmail)
	valid := f.authorizes(t, b, appClient, loopback)
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	bad := url.Values{"grant_type": {"authorization_code"}, "client_id": {appClient}}
	status(t, f.token(bad), 400)
	r := httptest.NewRequest("POST", issuer+"/token", strings.NewReader(valid.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var wg sync.WaitGroup
	for range cap(f.s.tokenSlots) {
		wg.Go(func() {
			req := r.Clone(ctx)
			req.Body = io.NopCloser(strings.NewReader(valid.Encode()))
			f.handler.ServeHTTP(httptest.NewRecorder(), req)
		})
	}
	deadline := time.Now().Add(time.Second)
	for len(f.s.tokenSlots) < cap(f.s.tokenSlots) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(f.s.tokenSlots) != cap(f.s.tokenSlots) {
		t.Fatal("token requests did not enter admission slots")
	}
	status(t, f.token(valid), 503)
	status(t, f.request(nil, "GET", "/api/health", "", "", ""), 200)
	cancel()
	wg.Wait()
	if len(f.s.tokenSlots) != 0 {
		t.Fatal("canceled requests retained admission slots")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	status(t, f.token(valid), 200)
}

// 120 requests a minute from one address and 600 in all; what is refused does
// not count.
func TestTokenRequestsAreBounded(t *testing.T) {
	f := newFixture(t)
	f.clock.Store(f.clock.Load() / 60 * 60)
	from := func(ip int) int {
		return f.request(&browserTest{ip: fmt.Sprintf("192.0.2.%d", ip)}, "POST", "/token", "", "application/x-www-form-urlencoded", url.Values{"client_id": {appClient}, "grant_type": {"refresh_token"}}.Encode()).Code
	}
	for range 120 {
		if code := from(1); code != 400 {
			t.Fatal(code)
		}
	}
	for range 10 {
		if code := from(1); code != 429 {
			t.Fatalf("one address went on: %d", code)
		}
	}
	for i := range 480 {
		if code := from(2 + i%5); code != 400 {
			t.Fatalf("request %d of the others: %d", i, code)
		}
	}
	if code := from(9); code != 429 {
		t.Fatalf("no limit in all: %d", code)
	}
	f.clock.Add(60)
	if code := from(1); code != 400 {
		t.Fatalf("the next minute: %d", code)
	}
}

func TestPublicServerRequiresRelay(t *testing.T) {
	t.Setenv("MAIL_TRANSPORT", "")
	t.Setenv("MEGAMIND_MAIL_CAPTURE", "")
	t.Setenv("SMTP_HOST", "mailpit")
	t.Setenv("SMTP_PORT", "587")
	t.Setenv("SMTP_FROM", "login@example.test")
	t.Setenv("SMTP_USER", "fixture-user")
	t.Setenv("SMTP_PASSWORD", "")
	path := filepath.Join(t.TempDir(), "smtp-password")
	if err := os.WriteFile(path, []byte("fixture-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMTP_PASSWORD_FILE", path)
	if _, err := LoadMailer("https://megamind.example.com"); err == nil {
		t.Fatal("accepted capture mail host")
	}
	t.Setenv("SMTP_HOST", "smtp.example.test")
	if _, err := LoadMailer("https://megamind.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMailer("https://megamind.example.com"); err == nil {
		t.Fatal("accepted world-readable password file")
	}
}
