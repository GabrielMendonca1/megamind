package account

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	"github.com/henrygd/beszel/internal/megamind"
)

const userCredential = "test-user-credential"
const installationCredential = "test-installation-credential"
const githubForm = "application/x-www-form-urlencoded"

// Fake GitHub switches: NewOrg gets the App installed; the App lacks Members: read.
var newInstalled, membersForbidden *atomic.Bool

func githubFixture(t *testing.T) (*fixture, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var f *fixture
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
		case "GET /installation/repositories":
			fmt.Fprint(w, `{"total_count":0,"repositories":[]}`)
		case "GET /app/installations/84":
			fmt.Fprint(w, `{"id":84,"account":{"login":"ThirdOrg","id":46,"type":"Organization"}}`)
		case "GET /app/installations/85":
			fmt.Fprint(w, `{"id":85,"account":{"login":"someone","id":45,"type":"User"}}`)
		case "POST /app/installations/81/access_tokens", "POST /app/installations/82/access_tokens":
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
	previous := megamind.GitHubAPI
	megamind.GitHubAPI = api.URL // the companies' own reads
	t.Cleanup(func() { megamind.GitHubAPI = previous })
	f = newFixture(t)
	f.s.GitHub = &githubApp{id: "123", slug: "megamind", clientID: "app-client", clientSecret: "fake-client-secret", webhookSecret: "fake-webhook-secret", apiBase: api.URL, webBase: api.URL, http: api.Client(), key: key}
	f.handler = f.s.Handler()
	return f, mints, installationStatus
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
	f, _, _ := githubFixture(t)
	owner := f.signIn(t, founderEmail)
	other := f.signIn(t, "creator@example.com")
	sameOwner := f.signIn(t, founderEmail)
	f.company(t, "alpha", owner, other)
	f.company(t, "beta", owner, nil)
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

// A connection gives its company, and only it, an installation token when the
// company asks. GitHub's signed events make it read the repositories again.
func TestGitHubConnection(t *testing.T) {
	f, mints, installationStatus := githubFixture(t)
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	owner := f.signIn(t, founderEmail)
	token := access(f.authenticate(t, owner, appClient, loopback))
	for _, slug := range []string{"alpha", "beta", "gamma"} {
		f.company(t, slug, owner, nil)
	}
	companyJSON := func() string {
		w := f.api("GET", "/me/companies", token, "")
		status(t, w, 200)
		return w.Body.String()
	}
	if strings.Count(companyJSON(), `"github":null`) != 3 {
		t.Fatal("missing unconnected company shape")
	}
	link := func(slug string) *githubLink { return f.s.companyGitHub(slug).(*githubLink) }
	connect := func(slug string) {
		t.Helper()
		status(t, selectGitHub(f, owner, slug, pickGitHub(t, f, owner, startGitHub(t, f, owner, slug)), "42"), 303)
	}
	alpha := link("alpha")
	if _, _, err := alpha.Token(t.Context()); err == nil {
		t.Fatal("token without a connection")
	}
	connect("alpha")
	at, ok := alpha.Connection()
	if !ok || at.Org != "OctoOrg" || at.OrgID != 42 || at.Installation != 81 || at.Rev != 1 {
		t.Fatalf("connection %+v %v", at, ok)
	}
	if _, ok := link("beta").Connection(); ok {
		t.Fatal("the connection reached another company")
	}
	// One token serves until shortly before it expires.
	base := mints.Load() // the company asked for one when it was connected
	for range 3 {
		got, _, err := alpha.Token(t.Context())
		if err != nil || got != installationCredential {
			t.Fatal(got, err)
		}
	}
	if n := mints.Load() - base; n > 2 { // this link, and the company's own
		t.Fatalf("minted %d tokens for one hour", n)
	}
	before := mints.Load()
	f.clock.Add(3600 - 299)
	if _, _, err := alpha.Token(t.Context()); err != nil || mints.Load() <= before {
		t.Fatal("token was not renewed before it expired", err)
	}
	f.clock.Add(-(3600 - 299))
	// S0.4: connecting the same GitHub org/installation to a second company must be rejected (409).
	wCB := f.request(owner, "GET", startGitHub(t, f, owner, "beta"), "", "", "")
	status(t, wCB, 200)
	if !strings.Contains(wCB.Body.String(), "já conectada à empresa alpha") {
		t.Fatalf("picker did not warn that org is already bound to alpha: %s", wCB.Body.String())
	}
	stSel := pickGitHub(t, f, owner, startGitHub(t, f, owner, "beta"))
	githubError(t, selectGitHub(f, owner, "beta", stSel, "42"), 409, "github_org_already_bound")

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
	recorded := func() int { return count(f.s.readDB, `SELECT count(*) FROM github_webhook_deliveries`) }
	webhook("repository", "deleted", "repo-event", true, 204)
	seen := recorded()
	for _, repeat := range []struct{ action, delivery string }{
		{"deleted", "repo-event"}, {"deleted", "changed-delivery-id"}, {"renamed", "repo-event"},
	} {
		webhook("repository", repeat.action, repeat.delivery, true, 204)
	}
	if recorded() != seen {
		t.Fatal("duplicate webhook was taken again")
	}
	// Disconnect alpha first, then gamma can bind the org cleanly.
	status(t, f.request(owner, "POST", "/companies/alpha/github/disconnect", "", githubForm, ""), 303)
	if _, _, err := alpha.Token(t.Context()); err == nil {
		t.Fatal("token after the disconnect")
	}
	connect("gamma")
	status(t, f.request(owner, "POST", "/companies/gamma/github/disconnect", "", githubForm, ""), 303)
	connect("alpha")
	if again, _ := alpha.Connection(); again.Rev <= at.Rev {
		t.Fatal("a new connection reused the old revision")
	}
	installationStatus.Store(503)
	webhook("installation", "deleted", "real-delete", true, 502)
	if !strings.Contains(companyJSON(), `"github":{"org":"OctoOrg"`) {
		t.Fatal("disconnected on a transient GitHub error")
	}
	installationStatus.Store(404)
	webhook("installation", "deleted", "real-delete", true, 204)
	if strings.Count(companyJSON(), `"github":null`) != 3 {
		t.Fatal("connections remained after disconnect")
	}
	f.s.Close() // the companies' background reads are over
	if strings.Contains(logs.String(), installationCredential) || strings.Contains(logs.String(), userCredential) {
		t.Fatal("GitHub credential leaked to logs")
	}
}

// The interleaving from the review: attempt A's callback has consumed its
// state and waits on GitHub; the user starts attempt B, whose callback also
// consumes its state. A resuming must neither publish its picker state nor
// commit a connection, and B continues.
func TestGitHubStaleStepKeepsNewerAttempt(t *testing.T) {
	f, _, _ := githubFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "alpha", owner, nil)
	startGitHub(t, f, owner, "alpha")
	var a githubState
	var body string
	f.s.write(func(tx *sql.Tx) {
		scan(tx.QueryRow(`DELETE FROM github_states WHERE company='alpha' RETURNING session,company,rev,expires_at,data`), &a.session, &a.company, &a.rev, &a.expires, &body)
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

// What changed while a step waited for GitHub stops it: neither the state of
// the next step nor a connection comes out.
func TestGitHubStepsCheckAgain(t *testing.T) {
	org := githubOrg{Login: "OctoOrg", ID: 42, Installation: 81}
	const connected = `INSERT INTO company_github SELECT ?,'x',?,?,id,1,1 FROM accounts LIMIT 1`
	run := func(name, code string, org githubOrg, connecting bool, change string, args ...any) {
		t.Helper()
		f, _, _ := githubFixture(t)
		owner := f.signIn(t, founderEmail)
		f.signIn(t, "other@example.com")
		f.company(t, "alpha", owner, nil)
		f.company(t, "beta", owner, nil)
		startGitHub(t, f, owner, "alpha")
		id := f.accountOf(owner).ID
		st := githubState{session: hash(owner.session.Value), company: "alpha", expires: f.s.unix() + githubStateAge}
		scan(f.s.readDB.QueryRow(`SELECT attempt FROM github_attempts`), &st.attempt)
		f.s.write(func(tx *sql.Tx) { exec(tx, change, args...) })
		err := func() (err error) {
			defer caught(&err)
			if connecting {
				f.s.connectGitHub(t.Context(), st, id, org)
			} else {
				f.s.nextGitHubState(t.Context(), st, id, "verify", org, org)
			}
			return nil
		}()
		if got := (fault{}); !errors.As(err, &got) || got.code != code {
			t.Errorf("%s, connecting=%v: %v, want %s", name, connecting, err, code)
		}
	}
	for _, connecting := range []bool{false, true} {
		run("another person", "github_invalid_state", org, connecting, `UPDATE browser_sessions SET account=(SELECT id FROM accounts WHERE email='other@example.com')`)
		run("signed out", "github_invalid_state", org, connecting, `UPDATE browser_sessions SET expires_at=1`)
		run("no longer an owner", "forbidden", org, connecting, `UPDATE memberships SET role='creator'`)
		run("a newer Connect", "github_invalid_state", org, connecting, `UPDATE github_attempts SET attempt='newer'`)
		run("another connection since", "github_invalid_state", org, connecting, `INSERT INTO github_revisions VALUES('alpha',1)`)
		run("connected", "github_already_connected", org, connecting, connected, "alpha", 7, 7)
		run("the organization is of another company", "github_org_already_bound", org, connecting, connected, "beta", 42, 7)
		run("the installation is of another company", "github_org_already_bound", org, connecting, connected, "beta", 7, 81)
	}
	for _, wrong := range []githubOrg{{Login: "OctoOrg", ID: 41, Installation: 81}, {Login: "NewOrg", ID: 42, Installation: 81}, {Login: "OctoOrg", ID: 42}} {
		run("another organization", "github_org_mismatch", wrong, true, `SELECT 1`)
	}
}

// The person administers the organization and reaches this very installation.
func TestGitHubAdminProof(t *testing.T) {
	f, _, _ := githubFixture(t)
	for org, code := range map[githubOrg]string{
		{Login: "OctoOrg", ID: 42, Installation: 81}: "", {Login: "OctoOrg", ID: 42, Installation: 99}: "github_not_admin",
		{Login: "OctoOrg", ID: 43, Installation: 81}: "github_not_admin", {Login: "MemberOrg", ID: 43, Installation: 83}: "github_not_admin",
	} {
		err := func() (err error) {
			defer caught(&err)
			f.s.requireGitHubAdmin(t.Context(), userCredential, org)
			return nil
		}()
		if got := (fault{}); errors.As(err, &got) != (code != "") || got.code != code {
			t.Errorf("%+v: %v, want %q", org, err, code)
		}
	}
}
