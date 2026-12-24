package account

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func (f *fixture) createInvite(t *testing.T, token, slug, email, role string) newInvite {
	t.Helper()
	r := f.api("POST", "/companies/"+slug+"/invites", token, jsonText(map[string]string{"email": email, "role": role}))
	status(t, r, 201)
	return parse[newInvite](t, r)
}

func (f *fixture) activeCompanies(t *testing.T, token string) []company {
	t.Helper()
	r := f.api("GET", "/me/companies", token, "")
	status(t, r, 200)
	return parse[[]company](t, r)
}

func (f *fixture) register(token, slug, credential string) *httptest.ResponseRecorder {
	return f.api("POST", "/me/companies/"+slug+"/devices", token, jsonText(map[string]string{"credential_hash": hash(credential), "label": "Test computer"}))
}

// alive is what a computer with credential gets from a company.
func (f *fixture) alive(slug, credential string) int {
	return f.api("GET", "/"+slug+"/me/device-prefs", credential, "").Code
}

func TestCompanyLifecycle(t *testing.T) {
	f := newFixture(t)
	if err := f.s.AddCompany("acme", "Acme", " Founder@Example.com "); err != nil {
		t.Fatal(err)
	}
	for slug, owner := range map[string]string{"acme": founderEmail, "me": founderEmail, "health": founderEmail, "A": founderEmail, "beta": "not an email"} {
		if err := f.s.AddCompany(slug, "X", owner); err == nil {
			t.Fatalf("created %q for %q", slug, owner)
		}
	}
	founder := f.signIn(t, founderEmail)
	owner := access(f.authenticate(t, founder, appClient, loopback))
	bobBrowser := f.signIn(t, "bob@example.com")
	bob := access(f.authenticate(t, bobBrowser, appClient, loopback))
	bobID := f.accountOf(bobBrowser).ID
	guest := access(f.authenticate(t, f.signIn(t, "guest@example.com"), appClient, loopback))
	want := company{"acme", "Acme", issuer + "/api/acme/mcp", issuer + "/api/acme/events", "/api/acme", "owner", "active", nil}
	if list := f.activeCompanies(t, owner); len(list) != 1 || list[0] != want {
		t.Fatalf("unexpected companies: %+v", list)
	}
	ownerID := f.accountOf(founder).ID
	errorCode(t, f.register(bob, "acme", secret(32)), 403, "not_a_member")
	errorCode(t, f.register(bob, "nothing", secret(32)), 403, "not_a_member")
	errorCode(t, f.api("DELETE", "/companies/acme/members/"+ownerID, owner, ""), 409, "last_owner")
	errorCode(t, f.api("PATCH", "/companies/acme/members/"+ownerID, owner, `{"role":"creator"}`), 409, "last_owner")

	invitation := f.createInvite(t, owner, "acme", " BOB@example.com ", "creator")
	if decoded, e := raw64.DecodeString(invitation.Code); e != nil || len(decoded) != 16 || invitation.URL != issuer+"/invites/"+invitation.Code {
		t.Fatal("malformed invitation")
	}
	var stored string
	if e := f.s.db.QueryRow(`SELECT code_hash FROM invites WHERE id=?`, invitation.ID).Scan(&stored); e != nil || stored != hash(invitation.Code) {
		t.Fatal("invite code was not stored as a SHA-256 digest")
	}
	listing := f.api("GET", "/companies/acme/invites", owner, "")
	status(t, listing, 200)
	if strings.Contains(listing.Body.String(), invitation.Code) {
		t.Fatal("invite listing leaked the code")
	}
	accept := "/invites/" + invitation.Code + "/accept"
	errorCode(t, f.api("POST", accept, guest, ""), 403, "email_mismatch")
	status(t, f.api("POST", accept, bob, ""), 204)
	errorCode(t, f.api("POST", accept, bob, ""), 400, "invite_invalid")
	errorCode(t, f.api("POST", "/companies/acme/invites", bob, `{"role":"owner"}`), 403, "forbidden")
	errorCode(t, f.api("POST", "/companies/acme/invites", owner, `{"role":"owner"}`), 400, "owner_email_required")
	upgrade := f.createInvite(t, owner, "acme", "bob@example.com", "owner")
	status(t, f.api("POST", "/invites/"+upgrade.Code+"/accept", bob, ""), 204)
	if list := f.activeCompanies(t, bob); len(list) != 1 || list[0].Role != "creator" {
		t.Fatal("invite changed an existing role")
	}

	// A computer, at once: no wait for anybody to be told.
	credential := secret(32)
	first := f.register(bob, "acme", credential)
	status(t, first, 200)
	if again := f.register(bob, "acme", credential); again.Body.String() != first.Body.String() {
		t.Fatal("a repeated registration changed the device")
	}
	errorCode(t, f.register(owner, "acme", credential), 409, "conflict")
	if got := f.alive("acme", credential); got != 200 {
		t.Fatalf("new computer: %d", got)
	}

	// Removal is over when the answer arrives.
	status(t, f.api("DELETE", "/companies/acme/members/"+bobID, owner, ""), 204)
	if got := f.alive("acme", credential); got != 401 {
		t.Fatalf("computer of a removed member: %d", got)
	}
	if len(f.activeCompanies(t, bob)) != 0 {
		t.Fatal("removed member still listed")
	}
	errorCode(t, f.register(bob, "acme", secret(32)), 403, "not_a_member")
	rejoin := f.createInvite(t, owner, "acme", "", "creator")
	status(t, f.api("POST", "/invites/"+rejoin.Code+"/accept", bob, ""), 204)
	if got := f.alive("acme", credential); got != 401 {
		t.Fatalf("rejoin revived an old computer: %d", got)
	}
	credential = secret(32)
	status(t, f.register(bob, "acme", credential), 200)

	// Signing out everywhere ends tokens, browsers and computers.
	status(t, f.request(bobBrowser, "POST", "/logout-all", "", "", ""), 303)
	status(t, f.api("GET", "/me", bob, ""), 401)
	if got := f.alive("acme", credential); got != 401 {
		t.Fatalf("computer after signing out everywhere: %d", got)
	}

	errorCode(t, f.api("DELETE", "/companies/acme", owner, `{"confirm":"other"}`), 400, "confirm_required")
	errorCode(t, f.api("DELETE", "/companies/acme", guest, `{"confirm":"acme"}`), 403, "forbidden")
	mine := secret(32)
	status(t, f.register(owner, "acme", mine), 200)
	status(t, f.api("DELETE", "/companies/acme", owner, `{"confirm":"acme"}`), 204)
	if got := f.alive("acme", mine); got != 410 {
		t.Fatalf("closed company: %d", got)
	}
	if len(f.activeCompanies(t, owner)) != 0 {
		t.Fatal("closed company listed")
	}
	if _, err := os.Stat(filepath.Join(f.s.Data, "companies", "acme", "data.db")); err != nil {
		t.Fatal("closing a company deleted its file")
	}
	if err := f.s.AddCompany("acme", "Again", founderEmail); err == nil {
		t.Fatal("a closed company's slug was reused")
	}
}

// Nothing of one company reaches another on the same server.
func TestCompaniesAreSeparate(t *testing.T) {
	f := newFixture(t)
	signIn := func(email string) (*browserTest, string) {
		b := f.signIn(t, email)
		return b, access(f.authenticate(t, b, appClient, loopback))
	}
	founderBrowser, founder := signIn(founderEmail)
	omniBrowser, omni := signIn("omni@example.com")
	arcaBrowser, arca := signIn("arca@example.com")
	_, guest := signIn("guest@example.com")
	f.company(t, "arca", founderBrowser, arcaBrowser)
	f.company(t, "omni", founderBrowser, omniBrowser)
	f.company(t, "lumen", founderBrowser, nil)
	for _, p := range []struct{ token, slugs, role string }{{founder, "arca,lumen,omni", "owner"}, {omni, "omni", "creator"}, {arca, "arca", "creator"}, {guest, "", ""}} {
		var got []string
		for _, c := range f.activeCompanies(t, p.token) {
			got = append(got, c.Slug)
			if c.Role != p.role || c.State != "active" {
				t.Fatalf("unexpected role or state for %s: %+v", p.slugs, c)
			}
		}
		if strings.Join(got, ",") != p.slugs {
			t.Errorf("companies = %v, want %q", got, p.slugs)
		}
	}
	errorCode(t, f.api("GET", "/companies/omni/members", arca, ""), 403, "forbidden")
	errorCode(t, f.register(arca, "omni", secret(32)), 403, "not_a_member")
	credential := secret(32)
	status(t, f.register(arca, "arca", credential), 200)
	if got := f.alive("omni", credential); got != 401 {
		t.Fatalf("a computer of arca got %d from omni", got)
	}
	// The same browser session is a member here and nobody there.
	status(t, f.request(arcaBrowser, "GET", "/api/arca/devices", "", "", ""), 200)
	status(t, f.request(arcaBrowser, "GET", "/api/omni/devices", "", "", ""), 403)
	status(t, f.request(arcaBrowser, "GET", "/companies/omni/devices", "", "", ""), 403)
	// An account token is not a company credential.
	status(t, f.api("GET", "/arca/me/device-prefs", arca, ""), 401)
	f.s.OpenCompanies()
	for _, slug := range []string{"arca", "omni", "lumen"} {
		if _, err := os.Stat(filepath.Join(f.s.Data, "companies", slug, "data.db")); err != nil {
			t.Fatalf("%s has no file of its own: %v", slug, err)
		}
	}
}

// Requests on a company's cookie routes need the same origin; ones with a
// bearer do not carry a cookie's authority.
func TestCompanyCookieRequests(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "acme", owner, nil)
	credential := secret(32)
	start := f.api("POST", "/acme/devices/enrollments", "", jsonText(map[string]string{"label": "Shop computer", "credential_hash": hash(credential)}))
	status(t, start, 200)
	enrollment := parse[map[string]any](t, start)
	if enrollment["verification_uri"] != issuer+"/companies/acme/devices" {
		t.Fatal(enrollment)
	}
	code := enrollment["user_code"].(string)
	const page = "/companies/acme/devices"
	if w := f.page(&browserTest{}, page, nil); w.Code != 303 || w.Header().Get("Location") != "/login?next="+url.QueryEscape(page) {
		t.Fatalf("signed out: %d %s", w.Code, w.Header().Get("Location"))
	}
	status(t, f.crossSite(owner, page), 403)
	status(t, f.crossSite(owner, "/api/acme/devices/enrollments/approve"), 403)
	r := httptest.NewRequest("POST", issuer+"/api/acme/devices/enrollments/approve", strings.NewReader(jsonText(map[string]any{"user_code": code, "confirm": true})))
	r.AddCookie(owner.session)
	r.Header.Set("Authorization", "Bearer "+secret(32))
	r.Header.Set("Origin", "https://attacker.example")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	status(t, w, 401)

	w = f.page(owner, page, url.Values{"action": {"inspect"}, "code": {code}})
	status(t, w, 200)
	pageContains(t, w, "Shop computer", founderEmail, `value="approve"`)
	// The same from a link with the code, which also survives the sign-in.
	pageContains(t, f.page(owner, page+"?code="+code, nil), "Shop computer", `value="approve"`)
	if w := f.page(&browserTest{}, page+"?code="+code, nil); w.Header().Get("Location") != "/login?next="+url.QueryEscape(page+"?code="+code) || localNext(page+"?code="+code) != page+"?code="+code {
		t.Fatal("the sign-in lost the code: ", w.Header().Get("Location"))
	}
	status(t, f.page(owner, page, url.Values{"action": {"inspect"}, "code": {"nope"}}), 400)
	status(t, f.page(owner, page, url.Values{"action": {"approve"}, "code": {code}}), 303)
	if got := f.alive("acme", credential); got != 200 {
		t.Fatalf("approved computer: %d", got)
	}
	w = f.page(owner, page, nil)
	pageContains(t, w, "Shop computer", "ativo", `value="revoke"`)
	id := strings.Split(strings.Split(w.Body.String(), `name="device" value="`)[1], `"`)[0]
	status(t, f.page(owner, page, url.Values{"action": {"revoke"}, "device": {id}}), 303)
	if got := f.alive("acme", credential); got != 401 {
		t.Fatalf("revoked computer: %d", got)
	}
}

// A stop between the write in server.db and the call into the company is
// repaired when the company opens again.
func TestCompanyCatchesUpAfterACrash(t *testing.T) {
	f := newFixture(t)
	owner, bobBrowser := f.signIn(t, founderEmail), f.signIn(t, "bob@example.com")
	bob := access(f.authenticate(t, bobBrowser, appClient, loopback))
	f.company(t, "acme", owner, bobBrowser)
	removed, signedOut := secret(32), secret(32)
	status(t, f.register(bob, "acme", removed), 200)
	mine := access(f.authenticate(t, owner, appClient, loopback))
	status(t, f.register(mine, "acme", signedOut), 200)
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE memberships SET state='removed' WHERE account=?`, f.accountOf(bobBrowser).ID)
		exec(tx, `UPDATE accounts SET signed_out_at=? WHERE id=?`, time.Now().UnixMilli(), f.accountOf(owner).ID)
	})
	f.restart(t)
	for name, credential := range map[string]string{"removed": removed, "signed out": signedOut} {
		if got := f.alive("acme", credential); got != 401 {
			t.Errorf("%s member's computer after the restart: %d", name, got)
		}
	}
	later := secret(32)
	time.Sleep(2 * time.Millisecond)
	status(t, f.register(access(f.authenticate(t, owner, appClient, loopback)), "acme", later), 200)
	f.restart(t)
	if got := f.alive("acme", later); got != 200 {
		t.Errorf("a restart ended a computer registered after the sign-out: %d", got)
	}
}

// A failed call into the company leaves nothing half done.
func TestMembershipIsAllOrNothing(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "acme", owner, nil)
	f.s.OpenCompanies()
	bobBrowser := f.signIn(t, "bob@example.com")
	inv := f.s.makeInvite("acme", f.accountOf(owner).ID, "bob@example.com", "creator")
	// The company already has a user with this e-mail that belongs to nobody
	// here (an old hub's): never joined silently.
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.s.Data, "companies", "acme", "data.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE users SET email='bob@example.com' WHERE email=?`, founderEmail); err != nil {
		t.Fatal(err)
	}
	status(t, f.request(bobBrowser, "POST", "/app/invites/"+inv.ID, "", "application/x-www-form-urlencoded", ""), 409)
	if used, _ := f.inviteState(inv.ID); used || f.isMember("acme", "bob@example.com") {
		t.Fatal("a refused member was written")
	}
	if _, err := db.Exec(`UPDATE users SET email=? WHERE email='bob@example.com'`, founderEmail); err != nil {
		t.Fatal(err)
	}
	status(t, f.request(bobBrowser, "POST", "/app/invites/"+inv.ID, "", "application/x-www-form-urlencoded", ""), 303)
}

// Registering a computer while the person signs out everywhere: whatever the
// order, no computer registered with the old token survives.
func TestSignOutRacesRegistration(t *testing.T) {
	f := newFixture(t)
	f.s.now = time.Now
	b := f.signIn(t, founderEmail)
	f.company(t, "acme", b, nil)
	token := access(f.authenticate(t, b, appClient, loopback))
	credentials := make([]string, 8)
	codes := make([]int, len(credentials))
	var wg sync.WaitGroup
	for i := range credentials {
		credentials[i] = secret(32)
		wg.Go(func() { codes[i] = f.register(token, "acme", credentials[i]).Code })
	}
	wg.Go(func() { status(t, f.request(b, "POST", "/logout-all", "", "", ""), 303) })
	wg.Wait()
	for i, credential := range credentials {
		if got := f.alive("acme", credential); got != 401 {
			t.Errorf("computer %d (registered: %d) still works: %d", i, codes[i], got)
		}
	}
}

func TestLoginLink(t *testing.T) {
	f := newFixture(t)
	f.s.Mail = nil
	link := func(email string) string {
		t.Helper()
		l, err := f.s.LoginLink(email)
		if err != nil || !strings.HasPrefix(l, issuer+"/login/link/") {
			t.Fatal(l, err)
		}
		return strings.TrimPrefix(l, issuer)
	}
	if _, err := f.s.LoginLink("nobody"); err == nil {
		t.Fatal("made a link for an invalid address")
	}
	// Without e-mail the login page says what to do.
	pageContains(t, f.page(&browserTest{}, "/login", nil), "megamind login-link")
	errorCode(t, f.send(&browserTest{}, "ana@example.com"), 503, "mail_not_configured")

	path := link("Ana@example.com")
	b := &browserTest{}
	for range 2 { // looking does not spend it
		w := f.page(b, path, nil)
		status(t, w, 200)
		pageContains(t, w, "ana@example.com", "<form")
		if b.session != nil {
			t.Fatal("opening the link signed in")
		}
	}
	r := httptest.NewRequest("POST", issuer+path, strings.NewReader(""))
	r.Header.Set("Origin", "https://attacker.example")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	status(t, w, 403)
	status(t, f.page(b, path, url.Values{}), 303)
	if b.session == nil || !b.session.HttpOnly || !b.session.Secure || f.accountOf(b).Email != "ana@example.com" {
		t.Fatal("not signed in")
	}
	status(t, f.page(&browserTest{}, path, url.Values{}), 410)
	status(t, f.page(&browserTest{}, path, nil), 410)
	if count(f.s.readDB, `SELECT count(*) FROM login_links WHERE hash=?`, strings.TrimPrefix(path, "/login/link/")) != 0 {
		t.Fatal("the link is stored in clear")
	}
	late := link("ana@example.com")
	f.clock.Add(loginLinkAge)
	status(t, f.page(&browserTest{}, late, url.Values{}), 410)
	unused := link("ana@example.com")
	status(t, f.page(b, "/logout-all", url.Values{}), 303)
	status(t, f.page(&browserTest{}, unused, url.Values{}), 410)
}

// The two calls of mm up to 0.5.0 (compat.go).
func TestOldMMRegistration(t *testing.T) {
	f := newFixture(t)
	b, other := f.signIn(t, founderEmail), f.signIn(t, "other@example.com")
	f.company(t, "acme", b, nil)
	f.company(t, "beta", b, nil)
	token, stranger := access(f.authenticate(t, b, appClient, loopback)), access(f.authenticate(t, other, appClient, loopback))
	credential := secret(32)
	body := jsonText(map[string]string{"credential_hash": hash(credential)})
	errorCode(t, f.api("POST", "/hubs/acme/exchange-assertion", stranger, body), 403, "not_a_member")
	errorCode(t, f.api("POST", "/hubs/acme/exchange-assertion", "", body), 401, "invalid_token")
	errorCode(t, f.api("POST", "/hubs/acme/exchange-assertion", token, `{"credential_hash":"x"}`), 400, "invalid_request")
	assert := func() string {
		w := f.api("POST", "/hubs/acme/exchange-assertion", token, body)
		status(t, w, 200)
		return parse[map[string]string](t, w)["assertion"]
	}
	exchange := func(slug, assertion, digest string) *httptest.ResponseRecorder {
		return f.api("POST", "/"+slug+"/devices/exchange", "", jsonText(map[string]string{"assertion": assertion, "credential_hash": digest, "label": "Old computer"}))
	}
	assertion := assert()
	errorCode(t, exchange("beta", assertion, hash(credential)), 401, "invalid_assertion")
	errorCode(t, exchange("acme", assertion, hash("another")), 401, "invalid_assertion")
	errorCode(t, exchange("acme", secret(32), hash(credential)), 401, "invalid_assertion")
	first := exchange("acme", assertion, hash(credential))
	status(t, first, 200)
	if again := exchange("acme", assertion, hash(credential)); again.Body.String() != first.Body.String() {
		t.Fatal("a lost answer cannot be repeated")
	}
	if got := f.alive("acme", credential); got != 200 {
		t.Fatalf("old computer: %d", got)
	}
	credential = secret(32)
	body = jsonText(map[string]string{"credential_hash": hash(credential)})
	expired := assert()
	f.clock.Add(oldAssertionAge)
	errorCode(t, exchange("acme", expired, hash(credential)), 401, "invalid_assertion")
	pending := assert()
	status(t, f.request(b, "POST", "/logout-all", "", "", ""), 303)
	errorCode(t, exchange("acme", pending, hash(credential)), 401, "invalid_assertion")
}

func TestServerNetworkAndHeaders(t *testing.T) {
	f := newFixture(t)
	request := func(headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://megamind.test/login", nil) // no TLS
		r.RemoteAddr = "10.0.0.5:1234"
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	forwarded := map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-For": "192.0.2.7"}
	errorCode(t, request(nil), 403, "https_required")
	errorCode(t, request(forwarded), 403, "https_required") // not a proxy we know
	t.Setenv("MEGAMIND_TRUSTED_PROXY_CIDRS", "10.0.0.0/24")
	errorCode(t, request(nil), 403, "https_required")
	status(t, request(forwarded), 200)
	// Limits count the person's address, not the proxy's.
	r := httptest.NewRequest("POST", "http://megamind.test/login/send", strings.NewReader("email=ana@example.com"))
	r.RemoteAddr = "10.0.0.5:1234"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-For", "203.0.113.1, 192.0.2.7")
	f.handler.ServeHTTP(httptest.NewRecorder(), r)
	if count(f.s.readDB, `SELECT count(*) FROM login_limits WHERE ip='192.0.2.7'`) != 1 {
		t.Fatal("the limit did not use the address the proxy added")
	}

	t.Setenv("MEGAMIND_MM_MIN_VERSION", "0.6.0")
	f.company(t, "acme", f.signIn(t, founderEmail), nil)
	for _, path := range []string{"/api/health", "/api/acme/health", "/login"} {
		w := f.request(nil, "GET", path, "", "", "")
		if got := w.Header().Get("Megamind-Min-Mm"); got != "0.6.0" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %q %v", path, got, w.Header())
		}
	}
	t.Setenv("MEGAMIND_MM_MIN_VERSION", "")
	if got := f.request(nil, "GET", "/api/health", "", "", "").Header().Get("Megamind-Min-Mm"); got != "" {
		t.Errorf("unset minimum still sent: %q", got)
	}
}

func TestServerFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(Config{URL: issuer, Data: dir})
	if err != nil {
		t.Fatal(err)
	}
	first := s.derive("a purpose")
	s.Close()
	for path, mode := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "server.key"): 0o600} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", path, info.Mode(), err)
		}
	}
	if s, err = Open(Config{URL: issuer, Data: dir}); err != nil {
		t.Fatal(err)
	}
	if string(first) != string(s.derive("a purpose")) || string(first) == string(s.derive("another")) {
		t.Fatal("the key changed, or purposes share it")
	}
	s.Close()
	if err := os.WriteFile(filepath.Join(dir, "server.key"), []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{URL: issuer, Data: dir}); err == nil {
		t.Fatal("started with a damaged key")
	}
}

// One company that does not open leaves the others and the login working.
func TestBrokenCompanyIsAlone(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "good", owner, nil)
	f.company(t, "bad", owner, nil)
	f.s.company("bad")
	f.s.Close()
	if err := os.WriteFile(filepath.Join(f.s.Data, "companies", "bad", "data.db"), []byte(strings.Repeat("not a database ", 400)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.open(t, f.s.Config)
	f.s.OpenCompanies()
	errorCode(t, f.request(nil, "GET", "/api/bad/health", "", "", ""), 503, "company_unavailable")
	status(t, f.request(nil, "GET", "/api/good/health", "", "", ""), 200)
	status(t, f.page(owner, "/app", nil), 200)
}

// A company that moved here keeps its address: mm registers a computer again
// when the address changes, and a connector's token is for one address.
func TestCompanyKeepsItsAddress(t *testing.T) {
	t.Setenv("OLD_HUB_PUBLIC_URL", "https://hub.old.example")
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "old-hub", owner, nil)
	f.company(t, "plain", owner, nil)
	token := f.authenticate(t, owner, appClient, "http://127.0.0.1:4567/callback")["access_token"].(string)
	urls := map[string][2]string{}
	for _, c := range f.activeCompanies(t, token) {
		urls[c.Slug] = [2]string{c.MCP, c.Events}
	}
	if want := (map[string][2]string{
		"old-hub": {"https://hub.old.example/api/old-hub/mcp", "https://hub.old.example/api/old-hub/events"},
		"plain":   {issuer + "/api/plain/mcp", issuer + "/api/plain/events"},
	}); !reflect.DeepEqual(urls, want) {
		t.Fatalf("addresses %v, want %v", urls, want)
	}
	// Connectors: the same resource as before; people sign in at the server.
	w := f.request(nil, "GET", "/.well-known/oauth-protected-resource/api/old-hub/mcp", "", "", "")
	if got := parse[map[string]any](t, w); got["resource"] != "https://hub.old.example/api/old-hub/mcp" || jsonText(got["authorization_servers"]) != `["`+issuer+`/api/old-hub"]` {
		t.Fatalf("connector document %v", got)
	}
	w = f.request(nil, "POST", "/api/old-hub/mcp", "", "application/json", "{}")
	if got := w.Header().Get("WWW-Authenticate"); w.Code != 401 || !strings.Contains(got, `"https://hub.old.example/.well-known/oauth-protected-resource/api/old-hub/mcp"`) {
		t.Fatalf("%d %q", w.Code, got)
	}
	// A wrong address stops that company, not the server.
	t.Setenv("PLAIN_PUBLIC_URL", "http://plain.example/path")
	f.restart(t)
	f.s.OpenCompanies()
	errorCode(t, f.request(nil, "GET", "/api/plain/health", "", "", ""), 503, "company_unavailable")
	status(t, f.request(nil, "GET", "/api/old-hub/health", "", "", ""), 200)
}

// Closing ends open event streams instead of waiting for them.
func TestCloseEndsStreams(t *testing.T) {
	f := newFixture(t)
	b := f.signIn(t, founderEmail)
	f.company(t, "acme", b, nil)
	credential := secret(32)
	status(t, f.register(access(f.authenticate(t, b, appClient, loopback)), "acme", credential), 200)
	server := httptest.NewTLSServer(f.handler)
	defer server.Close()
	r := httptest.NewRequest("GET", server.URL+"/api/acme/events", nil)
	r.RequestURI = ""
	r.Header.Set("Authorization", "Bearer "+credential)
	resp, err := server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if n, err := resp.Body.Read(make([]byte, 64)); err != nil || n == 0 {
		t.Fatal(n, err)
	}
	done := make(chan struct{})
	go func() { f.s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("closing waits for an open stream")
	}
	if _, err := io.ReadAll(resp.Body); err != nil && !strings.Contains(fmt.Sprint(err), "EOF") {
		t.Log("stream ended with", err)
	}
}

// A long poll longer than the time to receive a request. Reading for a client
// that left must not end it, nor cancel what comes next on the connection.
func TestLongRequestsKeepTheConnection(t *testing.T) {
	t.Setenv("MEGAMIND_ALLOW_LOCAL_HTTP", "true")
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "acme", owner, nil)
	token := access(f.authenticate(t, owner, appClient, loopback))
	credential := secret(32)
	status(t, f.register(token, "acme", credential), 200)
	f.s.bodyTimeout = 200 * time.Millisecond
	canceled := make(chan bool, 8)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		canceled <- r.Context().Err() != nil
		f.handler.ServeHTTP(w, r)
	}))
	server.Config.ReadTimeout = 300 * time.Millisecond
	server.Start()
	defer server.Close()
	var connections atomic.Int32
	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		connections.Add(1)
		return new(net.Dialer).DialContext(ctx, network, address)
	}}}
	var answer string
	call := func(method, path, bearer, body string) time.Duration {
		t.Helper()
		r, _ := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		began := time.Now()
		w, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Body.Close()
		raw, _ := io.ReadAll(w.Body)
		answer = string(raw)
		if w.StatusCode/100 != 2 {
			t.Fatalf("%s: %d %s", path, w.StatusCode, raw)
		}
		if <-canceled {
			t.Fatalf("%s started canceled", path)
		}
		return time.Since(began)
	}
	const device = "0123456789abcdef"
	call("PUT", "/api/me/personal/devices/"+device, token, `{"label":"Laptop","sessions":[]}`)
	if took := call("GET", "/api/me/personal/devices/"+device+"/commands?wait=1", token, ""); took < 900*time.Millisecond {
		t.Fatalf("the long poll ended after %s", took)
	}
	call("GET", "/api/me", token, "")
	wait := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_inbox","arguments":{"wait_s":1},"_meta":{"megamind/session_id":"af2b15d0-7cf2-4dd2-933f-a28413f2df31"}}}`
	hello := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hello","arguments":{"session_id":"af2b15d0-7cf2-4dd2-933f-a28413f2df31","label":"Waiting for news","harness":"pi"}}}`
	call("POST", "/api/acme/mcp", credential, hello)
	if strings.Contains(answer, `"isError":true`) {
		t.Fatal(answer)
	}
	if took := call("POST", "/api/acme/mcp", credential, wait); took < 900*time.Millisecond {
		t.Fatalf("the company's long poll ended after %s: %s", took, answer)
	}
	call("POST", "/api/acme/projects", credential, `{"repo_url":"https://github.com/acme/site"}`)
	if n := connections.Load(); n != 1 {
		t.Fatalf("%d connections", n)
	}
}
