package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const userCredential = "test-user-credential"
const installationCredential = "test-installation-credential"
const githubForm = "application/x-www-form-urlencoded"

// Fake GitHub switches: NewOrg gets the App installed; the App lacks Members: read.
var newInstalled, membersForbidden *atomic.Bool

func githubFixture(t *testing.T, hub *http.Client) (*fixture, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	f := newFixture(t, hub)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mints := new(atomic.Int32)
	installationStatus := new(atomic.Int32)
	newInstalled, membersForbidden = new(atomic.Bool), new(atomic.Bool)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(r.URL.Path, "/app/") {
			parts := strings.Split(strings.TrimPrefix(auth, "Bearer "), ".")
			if len(parts) != 3 {
				t.Error("missing App JWT")
				w.WriteHeader(401)
				return
			}
			sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
			claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
			digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			if rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig) != nil || !strings.Contains(string(claims), `"iss":"123"`) {
				t.Error("invalid App JWT")
				w.WriteHeader(401)
				return
			}
		} else if strings.HasPrefix(r.URL.Path, "/user/") && auth != "Bearer "+userCredential {
			t.Error("missing GitHub user authorization")
			w.WriteHeader(401)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /login/oauth/access_token":
			if r.ParseForm() != nil || r.PostForm.Get("code") != "fake-code" || r.PostForm.Get("redirect_uri") != issuer+"/github/oauth/callback" {
				t.Error("invalid OAuth exchange")
			}
			fmt.Fprintf(w, `{"access_token":%q}`, userCredential)
		case "GET /user/memberships/orgs":
			// A GitHub App user token sees no organization before the App is
			// installed there: the list is empty even for an org owner.
			fmt.Fprint(w, `[]`)
		case "GET /user/installations":
			extra := ""
			if newInstalled.Load() {
				extra = `,{"id":82,"account":{"login":"NewOrg","id":44,"type":"Organization"}}`
			}
			fmt.Fprint(w, `{"installations":[{"id":81,"account":{"login":"octoorg","id":42,"type":"Organization"}},{"id":83,"account":{"login":"MemberOrg","id":43,"type":"Organization"}},{"id":85,"account":{"login":"someone","id":45,"type":"User"}}`+extra+`]}`)
		case "GET /user/memberships/orgs/octoorg", "GET /user/memberships/orgs/OctoOrg":
			if membersForbidden.Load() {
				w.WriteHeader(403)
				return
			}
			fmt.Fprint(w, `{"state":"active","role":"admin","organization":{"login":"OctoOrg","id":42}}`)
		case "GET /user/memberships/orgs/NewOrg":
			if !newInstalled.Load() {
				w.WriteHeader(404)
				return
			}
			fmt.Fprint(w, `{"state":"active","role":"admin","organization":{"login":"NewOrg","id":44}}`)
		case "GET /user/memberships/orgs/MemberOrg":
			fmt.Fprint(w, `{"state":"active","role":"member","organization":{"login":"MemberOrg","id":43}}`)
		case "GET /user/memberships/orgs/ThirdOrg":
			w.WriteHeader(404)
		case "GET /app/installations/81":
			if code := installationStatus.Load(); code != 0 {
				w.WriteHeader(int(code))
				return
			}
			fmt.Fprint(w, `{"id":81,"account":{"login":"OctoOrg","id":42,"type":"Organization"}}`)
		case "GET /app/installations/82":
			fmt.Fprint(w, `{"id":82,"account":{"login":"NewOrg","id":44,"type":"Organization"}}`)
		case "GET /app/installations/83":
			fmt.Fprint(w, `{"id":83,"account":{"login":"MemberOrg","id":43,"type":"Organization"}}`)
		case "GET /app/installations/84":
			fmt.Fprint(w, `{"id":84,"account":{"login":"ThirdOrg","id":46,"type":"Organization"}}`)
		case "GET /app/installations/85":
			fmt.Fprint(w, `{"id":85,"account":{"login":"someone","id":45,"type":"User"}}`)
		case "POST /app/installations/81/access_tokens":
			body, _ := io.ReadAll(r.Body)
			if string(body) != `{"permissions":{"metadata":"read"}}` {
				t.Error("installation token not downscoped to metadata:read")
			}
			mints.Add(1)
			fmt.Fprintf(w, `{"token":%q,"expires_at":%q}`, installationCredential, f.s.now().Add(time.Hour).UTC().Format(time.RFC3339))
		default:
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(api.Close)
	f.s.github = &githubApp{id: "123", slug: "megamind", clientID: "app-client", clientSecret: "fake-client-secret", webhookSecret: "fake-webhook-secret", apiBase: api.URL, webBase: api.URL, http: api.Client(), key: key}
	f.handler = f.s.handler()
	return f, mints, installationStatus
}

func seedGitHubCompany(f *fixture, slug string, owner, creator *browserTest) {
	actor := func(b *browserTest) string {
		return f.s.browser(&http.Request{Header: http.Header{"Cookie": {b.session.String()}}}).ID
	}
	o := actor(owner)
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT INTO companies(slug,name,state,origin,api_prefix,registration_secret,verify_at) VALUES(?,?,'active',?,?,'',?)`, slug, slug, hubOrigin, hubPrefix+"/"+slug, f.s.unix()+100000)
		exec(tx, `INSERT INTO memberships VALUES(?,?,'owner',?,1,'active')`, slug, o, f.s.unix())
		if creator != nil {
			exec(tx, `INSERT INTO memberships VALUES(?,?,'creator',?,1,'active')`, slug, actor(creator), f.s.unix())
		}
	})
}

func startGitHub(t *testing.T, f *fixture, b *browserTest, slug string) string {
	t.Helper()
	w := f.request(b, "POST", "/companies/"+slug+"/github/connect", "", githubForm, "")
	status(t, w, 303)
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || u.Path != "/login/oauth/authorize" || u.Query().Get("client_id") != "app-client" || u.Query().Get("state") == "" {
		t.Fatal("missing GitHub OAuth redirect")
	}
	return "/github/oauth/callback?" + url.Values{"code": {"fake-code"}, "state": {u.Query().Get("state")}}.Encode()
}

func pickGitHub(t *testing.T, f *fixture, b *browserTest, callback string) string {
	t.Helper()
	w := f.request(b, "GET", callback, "", "", "")
	status(t, w, 200)
	body := w.Body.String()
	if !strings.Contains(body, "OctoOrg") || !strings.Contains(body, "Instalar em nova organização") || strings.Contains(body, "MemberOrg") || strings.Contains(body, "someone") || strings.Contains(body, userCredential) {
		t.Fatalf("incorrect organization picker: %s", body)
	}
	m := regexp.MustCompile(`name="state" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if len(m) != 2 {
		t.Fatal("missing selection state")
	}
	return m[1]
}

func selectGitHub(f *fixture, b *browserTest, slug, state, id string) *httptest.ResponseRecorder {
	return f.request(b, "POST", "/companies/"+slug+"/github/select", "", githubForm, url.Values{"state": {state}, "org_id": {id}}.Encode())
}

func githubError(t *testing.T, w *httptest.ResponseRecorder, n int, code string) {
	t.Helper()
	status(t, w, n)
	type response struct {
		Error struct{ Code, Message string }
	}
	if e := parse[response](t, w).Error; e.Code != code || e.Message == "" {
		t.Fatalf("want error %s", code)
	}
}

func TestGitHubOwnerAuthorization(t *testing.T) {
	f, _, _ := githubFixture(t, nil)
	owner := f.signIn(t, founderEmail)
	other := f.signIn(t, "creator@example.com")
	sameOwner := f.signIn(t, founderEmail)
	seedGitHubCompany(f, "alpha", owner, other)
	seedGitHubCompany(f, "beta", owner, nil)
	page := "/companies/alpha"
	for _, action := range []string{"connect", "disconnect"} {
		githubError(t, f.request(other, "POST", page+"/github/"+action, "", githubForm, ""), 403, "forbidden")
	}
	if strings.Contains(f.request(other, "GET", page, "", "", "").Body.String(), "Conectar GitHub") {
		t.Fatal("creator was shown connect button")
	}
	if !strings.Contains(f.request(owner, "GET", page, "", "", "").Body.String(), "Conectar GitHub") {
		t.Fatal("owner was not shown connect button")
	}
	callback := startGitHub(t, f, owner, "alpha")
	githubError(t, f.request(sameOwner, "GET", callback, "", "", ""), 400, "github_invalid_state")
	state := pickGitHub(t, f, owner, callback)
	githubError(t, f.request(owner, "GET", callback, "", "", ""), 400, "github_invalid_state")
	githubError(t, selectGitHub(f, owner, "beta", state, "42"), 400, "github_invalid_state")
	githubError(t, selectGitHub(f, owner, "alpha", state, "43"), 403, "github_not_admin")
	githubError(t, selectGitHub(f, owner, "alpha", state, "42"), 400, "github_invalid_state")
	callback = startGitHub(t, f, owner, "alpha")
	f.clock.Add(600)
	githubError(t, f.request(owner, "GET", callback, "", "", ""), 400, "github_invalid_state")
	// First install on an org the App is not on yet: GitHub's own install
	// page, then a fresh user authorization proves the user administers it.
	install := func() string {
		t.Helper()
		state := pickGitHub(t, f, owner, startGitHub(t, f, owner, "alpha"))
		w := selectGitHub(f, owner, "alpha", state, "new")
		status(t, w, 200)
		m := regexp.MustCompile(`/apps/megamind/installations/new\?state=([a-zA-Z0-9_-]+)`).FindStringSubmatch(w.Body.String())
		if len(m) != 2 {
			t.Fatal("missing installation link")
		}
		return "/github/setup?setup_action=install&state=" + m[1] + "&installation_id="
	}
	verify := func(setup string) string {
		t.Helper()
		w := f.request(owner, "GET", setup, "", "", "")
		status(t, w, 303)
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil || u.Path != "/login/oauth/authorize" || u.Query().Get("state") == "" {
			t.Fatal("setup did not re-authorize the user")
		}
		return "/github/oauth/callback?" + url.Values{"code": {"fake-code"}, "state": {u.Query().Get("state")}}.Encode()
	}
	// A stale callback (older attempt) must not replace a newer Connect.
	older := startGitHub(t, f, owner, "alpha")
	newer := startGitHub(t, f, owner, "alpha")
	githubError(t, f.request(owner, "GET", older, "", "", ""), 400, "github_invalid_state")
	pickGitHub(t, f, owner, newer)
	// A personal account is refused outright.
	githubError(t, f.request(owner, "GET", install()+"85", "", "", ""), 403, "github_personal_account")
	// A third party's installation id: the user cannot prove admin there.
	githubError(t, f.request(owner, "GET", verify(install()+"84"), "", "", ""), 403, "github_not_admin")
	// An org where the user is only a member.
	githubError(t, f.request(owner, "GET", verify(install()+"83"), "", "", ""), 403, "github_not_admin")
	// The App lacks Members: read: say so instead of a generic failure.
	forbidden := verify(install() + "81")
	membersForbidden.Store(true)
	githubError(t, f.request(owner, "GET", forbidden, "", "", ""), 403, "github_members_permission")
	// One unverifiable installation must not block installing elsewhere: it
	// is left out with a warning, and "new organization" stays available.
	w := f.request(owner, "GET", startGitHub(t, f, owner, "alpha"), "", "", "")
	status(t, w, 200)
	if body := w.Body.String(); strings.Contains(body, "OctoOrg") || !strings.Contains(body, "Members: Read-only") || !strings.Contains(body, "Instalar em nova organização") {
		t.Fatalf("picker with a 403 membership: %s", body)
	}
	membersForbidden.Store(false)
	// The real first install: NewOrg gets the App, then the admin proof passes.
	setup := install() + "82"
	newInstalled.Store(true)
	callback = verify(setup)
	githubError(t, f.request(owner, "GET", setup, "", "", ""), 400, "github_invalid_state")
	status(t, f.request(owner, "GET", callback, "", "", ""), 303)
	githubError(t, f.request(owner, "GET", callback, "", "", ""), 400, "github_invalid_state")
	if !strings.Contains(f.request(owner, "GET", page, "", "", "").Body.String(), "Organização conectada: NewOrg") {
		t.Fatal("company page did not show connected organization")
	}
}

func TestGitHubSignedPushes(t *testing.T) {
	var pub ed25519.PublicKey
	type push struct {
		slug, method, path, ts, body string
		accepted                     bool
	}
	pushes := make(chan push, 64)
	var refuseToken atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		match := regexp.MustCompile(`^` + hubPrefix + `/([^/]+)/directory/github(.*)$`).FindStringSubmatch(r.URL.Path)
		if len(match) != 3 {
			w.WriteHeader(404)
			return
		}
		body, _ := io.ReadAll(r.Body)
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "MegamindDirectory ts=")
		ts, sig, split := strings.Cut(raw, ",sig=")
		signature, _ := base64.StdEncoding.DecodeString(sig)
		digest := sha256.Sum256(body)
		msg := fmt.Sprintf("megamind-directory-v1\n%s\n%s\n%s\n%s\n%x", match[1], r.Method, r.URL.Path, ts, digest)
		if !ok || !split || !ed25519.Verify(pub, []byte(msg), signature) {
			t.Error("invalid directory signature")
			w.WriteHeader(401)
			return
		}
		accepted := !(match[2] == "/token" && refuseToken.Swap(false))
		if accepted {
			w.WriteHeader(204)
		} else {
			w.WriteHeader(503)
			fmt.Fprint(w, installationCredential)
		}
		pushes <- push{match[1], r.Method, match[2], ts, string(body), accepted}
	}))
	t.Cleanup(server.Close)
	f, mints, installationStatus := githubFixture(t, publicHubClient(server))
	pub = f.s.syncKey.Public().(ed25519.PublicKey)
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	owner := f.signIn(t, founderEmail)
	token := access(f.authenticate(t, owner, appClient, loopback))
	for _, slug := range []string{"alpha", "beta", "gamma"} {
		seedGitHubCompany(f, slug, owner, nil)
	}
	companyJSON := func() string {
		w := f.api("GET", "/me/companies", token, "")
		status(t, w, 200)
		return w.Body.String()
	}
	if strings.Count(companyJSON(), `"github":null`) != 3 {
		t.Fatal("missing unconnected company shape")
	}
	connect := func(slug string) {
		t.Helper()
		status(t, selectGitHub(f, owner, slug, pickGitHub(t, f, owner, startGitHub(t, f, owner, slug)), "42"), 303)
	}
	connect("alpha")
	started := f.clock.Load()
	refuseToken.Store(true)
	f.start(t)
	next := func() push {
		t.Helper()
		select {
		case p := <-pushes:
			return p
		case <-time.After(5 * time.Second):
			t.Fatal("missing signed GitHub push")
			return push{}
		}
	}
	seen := map[string]bool{}
	expect := func(slug, method, path, body string, accepted bool) {
		t.Helper()
		p := next()
		if p.slug != slug || p.method != method || p.path != path || p.body != body || p.accepted != accepted {
			t.Fatalf("unexpected signed push: %s %s %s (accepted: %v)", p.slug, p.method, p.path, p.accepted)
		}
		k := strings.Join([]string{p.slug, p.method, p.path, p.ts}, " ")
		if seen[k] {
			t.Fatal("reused a directory replay key")
		}
		seen[k] = true
	}
	config := `{"rev":1,"org":"OctoOrg","org_id":42,"installation_id":81}`
	expectToken := func(slug string, rev int, accepted bool) {
		t.Helper()
		expect(slug, "PUT", "/token", fmt.Sprintf(`{"rev":%d,"token":%q,"expires_at":%q}`, rev, installationCredential, f.s.now().Add(time.Hour).UTC().Format(time.RFC3339)), accepted)
	}
	expect("alpha", "PUT", "", config, true)
	expectToken("alpha", 1, false)
	// The failed push stays in the outbox and blocks sync until delivery succeeds.
	eventually(t, func() bool {
		return count(f.s.readDB, `SELECT count(*) FROM deliveries WHERE company='alpha' AND kind='github-token' AND attempts=1`) == 1
	})
	f.clock.Add(1)
	f.s.kick()
	expectToken("alpha", 1, true)
	expect("alpha", "POST", "/sync", "{}", true)
	// S0.4: connecting the same GitHub org/installation to a second company must be rejected (409).
	cbBeta := startGitHub(t, f, owner, "beta")
	wCB := f.request(owner, "GET", cbBeta, "", "", "")
	status(t, wCB, 200)
	if !strings.Contains(wCB.Body.String(), "já conectada à empresa alpha") {
		t.Fatalf("picker did not warn that org is already bound to alpha: %s", wCB.Body.String())
	}
	stSel := pickGitHub(t, f, owner, startGitHub(t, f, owner, "beta"))
	wDup := selectGitHub(f, owner, "beta", stSel, "42")
	githubError(t, wDup, 409, "github_org_already_bound")

	if strings.Count(companyJSON(), `"github":{"org":"OctoOrg","connected_at":`) != 1 {
		t.Fatal("missing connected company shape")
	}
	webhook := func(event, action, delivery string, signed bool, wantStatus int) {
		t.Helper()
		body := fmt.Sprintf(`{"action":%q,"installation":{"id":81}}`, action)
		if delivery == "real-delete" {
			body = `{"action":"deleted","installation":{"id":81},"sender":{"id":17}}`
		}
		r := httptest.NewRequest("POST", issuer+"/github/webhook", strings.NewReader(body))
		r.Header.Set("X-GitHub-Event", event)
		r.Header.Set("X-GitHub-Delivery", delivery)
		w := httptest.NewRecorder()
		if signed {
			m := hmac.New(sha256.New, []byte("fake-webhook-secret"))
			fmt.Fprint(m, body)
			r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(m.Sum(nil)))
		}
		f.handler.ServeHTTP(w, r)
		if signed {
			status(t, w, wantStatus)
		} else {
			githubError(t, w, 401, "github_invalid_signature")
		}
	}
	webhook("installation", "deleted", "invalid", false, 401)
	if strings.Count(companyJSON(), `"github":{"org":"OctoOrg"`) != 1 {
		t.Fatal("unsigned webhook mutated connection")
	}
	webhook("installation", "deleted", "forged-event", true, 204)
	if strings.Count(companyJSON(), `"github":{"org":"OctoOrg"`) != 1 {
		t.Fatal("disconnected without an upstream 404")
	}
	webhook("repository", "deleted", "repo-event", true, 204)
	// Token push must precede sync for the owning company only.
	p1 := next()
	p2 := next()
	if p1.slug != "alpha" || p1.method != "PUT" || p1.path != "/token" {
		t.Fatalf("webhook did not push token first to alpha: %+v", p1)
	}
	if p2.slug != "alpha" || p2.method != "POST" || p2.path != "/sync" || p2.body != "{}" {
		t.Fatalf("webhook did not trigger sync on alpha: %+v", p2)
	}
	for _, repeat := range []struct{ action, delivery string }{
		{"deleted", "repo-event"}, {"deleted", "changed-delivery-id"}, {"renamed", "repo-event"},
	} {
		webhook("repository", repeat.action, repeat.delivery, true, 204)
		select {
		case p := <-pushes:
			t.Fatalf("duplicate webhook pushed %s %s", p.method, p.path)
		case <-time.After(150 * time.Millisecond):
		}
	}
	// Disconnect alpha first, then gamma can bind the org cleanly.
	status(t, f.request(owner, "POST", "/companies/alpha/github/disconnect", "", githubForm, ""), 303)
	expect("alpha", "DELETE", "", `{"rev":2}`, true)
	connect("gamma")
	expect("gamma", "PUT", "", config, true)
	expectToken("gamma", 1, true)
	expect("gamma", "POST", "/sync", "{}", true)
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE companies SET state='pending' WHERE slug='gamma'`) })
	// Disconnect gamma (after restoring active state) and reconnect alpha for periodic refresh & real-delete checks.
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE companies SET state='active' WHERE slug='gamma'`) })
	status(t, f.request(owner, "POST", "/companies/gamma/github/disconnect", "", githubForm, ""), 303)
	expect("gamma", "DELETE", "", `{"rev":2}`, true)
	connect("alpha")
	expect("alpha", "PUT", "", `{"rev":3,"org":"OctoOrg","org_id":42,"installation_id":81}`, true)
	expectToken("alpha", 3, true)
	expect("alpha", "POST", "/sync", "{}", true)
	// 30 minutes from connect, only the still-connected active company refreshes.
	f.clock.Store(started + 1799)
	f.s.kick()
	select {
	case p := <-pushes:
		t.Fatalf("early refresh to %s", p.slug)
	case <-time.After(300 * time.Millisecond):
	}
	f.clock.Add(2)
	f.s.kick()
	expectToken("alpha", 3, true)
	token = access(f.authenticate(t, owner, appClient, loopback))
	installationStatus.Store(503)
	webhook("installation", "deleted", "real-delete", true, 502)
	if !strings.Contains(companyJSON(), `"github":{"org":"OctoOrg"`) {
		t.Fatal("disconnected on a transient GitHub error")
	}
	installationStatus.Store(404)
	webhook("installation", "deleted", "real-delete", true, 204)
	expect("alpha", "DELETE", "", `{"rev":4}`, true)
	if strings.Count(companyJSON(), `"github":null`) != 3 {
		t.Fatal("connections remained after disconnect")
	}
	if mints.Load() != 6 {
		t.Errorf("expected six metadata token mints, got %d", mints.Load())
	}
	f.s.kick()
	select {
	case p := <-pushes:
		t.Fatalf("unexpected push to %s", p.slug)
	case <-time.After(300 * time.Millisecond):
	}
	if strings.Contains(logs.String(), installationCredential) || strings.Contains(logs.String(), userCredential) {
		t.Fatal("GitHub credential leaked to logs")
	}
}

func TestGitHubPushRecoversFromClockSkew(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"flat", `{"error":"stale_signature"}`},
		{"nested", `{"error":{"code":"stale_signature","message":"Clock skew"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hubTime atomic.Int64
			stamps := make(chan string, 2)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.Path != hubPrefix+"/alpha/directory/github" {
					t.Errorf("unexpected outbox request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
					return
				}
				stamp, _, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "MegamindDirectory ts="), ",sig=")
				stamps <- stamp
				if stamp == fmt.Sprint(hubTime.Load()+1) {
					w.WriteHeader(204)
					return
				}
				w.Header().Set("Date", time.Unix(hubTime.Load(), 0).UTC().Format(http.TimeFormat))
				w.WriteHeader(401)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(server.Close)
			f, _, _ := githubFixture(t, publicHubClient(server))
			start := f.clock.Load()
			hubTime.Store(start + 600)
			owner := f.signIn(t, founderEmail)
			seedGitHubCompany(f, "alpha", owner, nil)
			status(t, selectGitHub(f, owner, "alpha", pickGitHub(t, f, owner, startGitHub(t, f, owner, "alpha")), "42"), 303)
			for attempt, want := range []int64{start, start + 601} {
				work := f.s.dueWork(context.Background())
				if len(work) != 1 {
					t.Fatalf("attempt %d: expected one due config push, got %d", attempt+1, len(work))
				}
				work[0].run()
				select {
				case got := <-stamps:
					if got != fmt.Sprint(want) {
						t.Fatalf("attempt %d: signature timestamp %s, want %d", attempt+1, got, want)
					}
				default:
					t.Fatal("config push did not reach hub")
				}
				f.clock.Add(1)
			}
		})
	}
}

// The interleaving from the review: attempt A's callback has consumed its
// state and waits on GitHub; the user starts attempt B, whose callback also
// consumes its state. A resuming must neither publish its picker state nor
// commit a connection, and B continues.
func TestGitHubStaleStepKeepsNewerAttempt(t *testing.T) {
	f, _, _ := githubFixture(t, nil)
	owner := f.signIn(t, founderEmail)
	seedGitHubCompany(f, "alpha", owner, nil)
	startGitHub(t, f, owner, "alpha")
	var a githubState
	var body string
	f.s.write(func(tx *sql.Tx) {
		scan(tx.QueryRow(`DELETE FROM github_states WHERE company='alpha' RETURNING session,company,generation,rev,expires_at,data`), &a.session, &a.company, &a.generation, &a.rev, &a.expires, &body)
	})
	var wrapped githubStateData
	if json.Unmarshal([]byte(body), &wrapped) != nil || wrapped.Attempt == "" {
		t.Fatal("state does not carry its attempt")
	}
	a.attempt = wrapped.Attempt
	newer := pickGitHub(t, f, owner, startGitHub(t, f, owner, "alpha"))
	stale := func(step func(tx *sql.Tx)) {
		t.Helper()
		defer func() {
			if p := recover(); p == nil {
				t.Fatal("a stale attempt went on after a newer Connect")
			}
		}()
		f.s.write(step)
	}
	stale(func(tx *sql.Tx) {
		f.s.checkGitHubState(tx, a, f.s.browser(&http.Request{Header: http.Header{"Cookie": {owner.session.String()}}}).ID)
	})
	stale(func(tx *sql.Tx) {
		f.s.checkGitHubState(tx, a, f.s.browser(&http.Request{Header: http.Header{"Cookie": {owner.session.String()}}}).ID)
		f.s.issueGitHubState(tx, a, "select", nil)
	})
	status(t, selectGitHub(f, owner, "alpha", newer, "42"), 303)
}
