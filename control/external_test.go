package main

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const hubOrigin = "https://example.com"
const hubPrefix = "/custom/v1"
const hubCallback = hubOrigin + hubPrefix + "/auth/oidc/callback"
const regBody = `{"origin":"https://example.com","api_prefix":"/custom/v1"}`

func publicHubClient(server *httptest.Server) *http.Client {
	c := externalClient(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	},
		func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		})
	c.Transport.(*http.Transport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	return c
}

type seenSync struct {
	method, path string
	ts           string
	member       memberBody
}
type fakeHub struct {
	slug                                     string
	mu                                       sync.Mutex
	secret                                   string
	key                                      ed25519.PublicKey
	linked, redirectVerify, refuseDeregister atomic.Bool
	collision                                string
	removeAttempts                           atomic.Int32
	redirected                               atomic.Int32
	requests                                 chan seenSync
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case hubPrefix + "/directory/verify":
		if r.Method != http.MethodPost {
			w.WriteHeader(405)
			return
		}
		if h.redirectVerify.Load() {
			w.Header().Set("Location", hubOrigin+"/should-not-follow")
			w.WriteHeader(307)
			return
		}
		h.mu.Lock()
		key := h.secret
		h.mu.Unlock()
		var in struct{ Nonce string }
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Nonce == "" {
			w.WriteHeader(400)
			return
		}
		m := hmac.New(sha256.New, []byte(key))
		fmt.Fprintf(m, "%s\n%s", in.Nonce, h.slug)
		respond(w, 200, map[string]string{"tenant": h.slug, "hmac": hex.EncodeToString(m.Sum(nil))})
		return
	case "/should-not-follow":
		h.redirected.Add(1)
		w.WriteHeader(418)
		return
	}
	body, e := io.ReadAll(r.Body)
	if e != nil {
		w.WriteHeader(400)
		return
	}
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "MegamindDirectory ts=")
	ts, sig, split := strings.Cut(raw, ",sig=")
	signature, e := base64.StdEncoding.DecodeString(sig)
	digest := sha256.Sum256(body)
	message := fmt.Sprintf("megamind-directory-v1\n%s\n%s\n%s\n%s\n%x", h.slug, r.Method, r.URL.Path, ts, digest)
	h.mu.Lock()
	key := h.key
	h.mu.Unlock()
	if !ok || !split || e != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, []byte(message), signature) {
		respond(w, 401, map[string]string{"error": "bad_signature"})
		return
	}
	if !strings.HasPrefix(r.URL.Path, hubPrefix+"/directory/") {
		w.WriteHeader(404)
		return
	}
	var member memberBody
	if r.Method == http.MethodPut {
		if json.Unmarshal(body, &member) != nil || !strings.HasPrefix(r.URL.Path, hubPrefix+"/directory/members/acc_") {
			w.WriteHeader(400)
			return
		}
		if member.State == "removed" {
			switch h.removeAttempts.Add(1) {
			case 1:
				h.requests <- seenSync{r.Method, r.URL.Path, ts, member}
				w.WriteHeader(503)
				return
			case 2:
				h.requests <- seenSync{r.Method, r.URL.Path, ts, member}
				respond(w, 401, map[string]string{"error": "stale_signature"})
				return
			}
		}
		if member.Email == h.collision && !h.linked.Load() {
			h.requests <- seenSync{r.Method, r.URL.Path, ts, member}
			respond(w, 409, map[string]string{"error": "link_required"})
			return
		}
	}
	h.requests <- seenSync{r.Method, r.URL.Path, ts, member}
	if r.Method == http.MethodGet {
		respond(w, 200, []any{})
		return
	}
	if r.URL.Path == hubPrefix+"/directory/deregister" {
		respond(w, 200, map[string]bool{"deregistered": !h.refuseDeregister.Load()})
		return
	}
	respond(w, 200, map[string]any{"rev": member.Rev})
}
func (h *fakeHub) next(t *testing.T, match func(seenSync) bool) seenSync {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case msg := <-h.requests:
			if match(msg) {
				return msg
			}
		case <-timeout:
			t.Fatal("no matching signed request")
			return seenSync{}
		}
	}
}
func registerFake(t *testing.T, f *fixture, h *fakeHub, token string) registration {
	t.Helper()
	r := f.api("POST", "/companies/"+h.slug+"/external", token, regBody)
	status(t, r, 202)
	reg := parse[registration](t, r)
	if reg.Secret == "" || reg.Job == "" {
		t.Fatal("registration did not return required credentials")
	}
	h.mu.Lock()
	h.secret = reg.Secret
	h.key = f.s.syncKey.Public().(ed25519.PublicKey)
	h.mu.Unlock()
	return reg
}
func (f *fixture) createInvite(t *testing.T, token, slug, email, role string) newInvite {
	t.Helper()
	r := f.api("POST", "/companies/"+slug+"/invites", token, jsonText(map[string]string{"email": email, "role": role}))
	status(t, r, 201)
	return parse[newInvite](t, r)
}
func (f *fixture) profile(t *testing.T, token string) account {
	t.Helper()
	r := f.api("GET", "/me", token, "")
	status(t, r, 200)
	return parse[account](t, r)
}
func (f *fixture) activeCompanies(t *testing.T, token string) []company {
	t.Helper()
	r := f.api("GET", "/me/companies", token, "")
	status(t, r, 200)
	return parse[[]company](t, r)
}

func TestExternalLifecycleInviteAssertionAndRemoval(t *testing.T) {
	h := &fakeHub{slug: "arca", requests: make(chan seenSync, 64)}
	server := httptest.NewTLSServer(http.HandlerFunc(h.serve))
	defer server.Close()
	f := newFixture(t, publicHubClient(server))
	f.s.now = time.Now
	founder := f.signIn(t, founderEmail)
	owner := access(f.authenticate(t, founder, appClient, loopback))
	bobBrowser := f.signIn(t, "bob@example.com")
	bob := access(f.authenticate(t, bobBrowser, appClient, loopback))
	bobID := f.profile(t, bob).ID
	guest := access(f.authenticate(t, f.signIn(t, "guest@example.com"), appClient, loopback))
	reg := registerFake(t, f, h, owner)
	replay := f.api("POST", "/companies/arca/external", owner, regBody)
	status(t, replay, 202)
	if r := parse[registration](t, replay); r.Secret != "" || r.Job != reg.Job {
		t.Fatal("duplicate registration was not idempotent")
	}
	if len(f.activeCompanies(t, owner)) != 0 {
		t.Fatal("pending company exposed")
	}
	status(t, f.request(founder, "GET", "/authorize?"+authQuery("hub-arca", hubCallback).Encode(), "", "", ""), 400)
	f.start(t)
	h.next(t, func(m seenSync) bool {
		return m.member.Rev == 1 && m.member.Email == founderEmail && m.member.Role == "owner"
	})
	eventually(t, func() bool { return f.activeCompanies(t, owner)[0].SyncState == syncReady })
	companies := f.activeCompanies(t, owner)
	if len(companies) != 1 || companies[0] != (company{"arca", "arca", hubOrigin + hubPrefix + "/mcp", hubOrigin + hubPrefix + "/events", hubPrefix, "owner", "active", nil, syncReady}) {
		t.Fatalf("unexpected directory: %+v", companies)
	}
	j := f.api("GET", "/companies/arca/jobs/"+reg.Job, owner, "")
	status(t, j, 200)
	if parse[job](t, j).State != "done" {
		t.Fatal(j.Body)
	}
	status(t, f.request(founder, "GET", "/authorize?"+authQuery("hub-arca", hubOrigin+"/api/arca/auth/oidc/callback").Encode(), "", "", ""), 400)
	token := f.authenticate(t, founder, "hub-arca", hubCallback)
	_, claims := f.verifyJWT(t, token["id_token"].(string))
	if claims["aud"] != "hub-arca" || claims["azp"] != "hub-arca" || claims["nonce"] != "rp-nonce" || claims["iss"] != issuer || claims["sub"] != f.profile(t, owner).ID {
		t.Fatal(claims)
	}
	digest := strings.Repeat("a1", 32)
	request := jsonText(map[string]string{"credential_hash": digest})
	path := "/hubs/arca/exchange-assertion"
	// Hub login credentials are not directory API credentials, even for an owner.
	for _, op := range []struct{ method, path, body string }{
		{"GET", "/companies/arca/members", ""},
		{"POST", "/companies/arca/invites", `{"email":"new@example.com","role":"creator"}`},
		{"POST", "/companies/arca/external", regBody},
		{"DELETE", "/companies/arca", `{"confirm":"arca"}`},
		{"POST", path, request},
	} {
		errorCode(t, f.api(op.method, op.path, access(token), op.body), 401, "invalid_token")
	}
	if _, ok := token["refresh_token"]; ok {
		t.Fatal("hub login issued a refresh token")
	}
	status(t, f.request(bobBrowser, "GET", "/authorize?"+authQuery("hub-arca", hubCallback).Encode(), "", "", ""), 403)
	errorCode(t, f.api("POST", path, bob, request), 403, "not_a_member")
	errorCode(t, f.api("DELETE", "/companies/arca/members/"+f.profile(t, owner).ID, owner, ""), 409, "last_owner")
	errorCode(t, f.api("PATCH", "/companies/arca/members/"+f.profile(t, owner).ID, owner, `{"role":"creator"}`), 409, "last_owner")
	invitation := f.createInvite(t, owner, "arca", " BOB@example.com ", "creator")
	decoded, e := raw64.DecodeString(invitation.Code)
	if e != nil || len(decoded) != 16 || invitation.URL != issuer+"/invites/"+invitation.Code {
		t.Fatal("malformed invitation")
	}
	var stored string
	if e = f.s.db.QueryRow(`SELECT code_hash FROM invites WHERE id=?`, invitation.ID).Scan(&stored); e != nil || stored != fmt.Sprintf("%x", sha256.Sum256([]byte(invitation.Code))) {
		t.Fatal("invite code was not stored as a SHA-256 digest")
	}
	listing := f.api("GET", "/companies/arca/invites", owner, "")
	status(t, listing, 200)
	if strings.Contains(listing.Body.String(), invitation.Code) {
		t.Fatal("invite listing leaked the code")
	}
	accept := "/invites/" + invitation.Code + "/accept"
	errorCode(t, f.api("POST", accept, guest, ""), 403, "email_mismatch")
	status(t, f.api("POST", accept, bob, ""), 204)
	errorCode(t, f.api("POST", accept, bob, ""), 400, "invite_invalid")
	h.next(t, func(m seenSync) bool {
		return m.member.Email == "bob@example.com" && m.member.Rev == 1 && m.member.Role == "creator"
	})
	errorCode(t, f.api("POST", "/companies/arca/invites", bob, `{"role":"owner"}`), 403, "forbidden")
	errorCode(t, f.api("POST", "/companies/arca/invites", owner, `{"role":"owner"}`), 400, "owner_email_required")
	upgrade := f.createInvite(t, owner, "arca", "bob@example.com", "owner")
	status(t, f.api("POST", "/invites/"+upgrade.Code+"/accept", bob, ""), 204)
	if list := f.activeCompanies(t, bob); len(list) != 1 || list[0].Role != "creator" {
		t.Fatal("invite changed an existing role")
	}
	assertion := f.api("POST", path, bob, request)
	status(t, assertion, 200)
	header, c := f.verifyJWT(t, parse[map[string]string](t, assertion)["assertion"])
	jti, e := raw64.DecodeString(c["jti"].(string))
	if len(c) != 11 || c["membership_rev"] != float64(1) || c["session_generation"] != float64(0) || header["typ"] != "megamind-exchange+jwt" || c["iss"] != issuer || c["sub"] != bobID || c["aud"] != "hub:arca" || c["azp"] != appClient || c["purpose"] != "device_exchange" || e != nil || len(jti) != 16 || c["exp"].(float64)-c["iat"].(float64) != 120 {
		t.Fatal(header, c)
	}
	if cnf := c["cnf"].(map[string]any); len(cnf) != 1 || cnf["credential_hash"] != digest {
		t.Fatal(cnf)
	}
	started := time.Now()
	memberPath := "/companies/arca/members/" + bobID
	status(t, f.api("DELETE", memberPath, owner, ""), 204)
	isRemove := func(m seenSync) bool {
		return m.member.Rev == 2 && m.member.State == "removed" && m.path == hubPrefix+"/directory/members/"+bobID && m.method == "PUT"
	}
	first := h.next(t, isRemove)
	if time.Since(started) > time.Second {
		t.Fatal("removal was not pushed immediately")
	}
	if len(f.activeCompanies(t, bob)) != 0 {
		t.Fatal("removed member still listed")
	}
	errorCode(t, f.api("POST", path, bob, request), 403, "not_a_member")
	rejoin := f.createInvite(t, owner, "arca", "", "creator")
	status(t, f.api("POST", "/invites/"+rejoin.Code+"/accept", bob, ""), 204)

	// A quick rejoin must not supersede the unacknowledged revocation.
	for range 2 {
		m := h.next(t, func(m seenSync) bool { return m.member.Email == "bob@example.com" })
		if !isRemove(m) || m.ts == first.ts {
			t.Fatalf("expected freshly signed removal before rejoin: %+v", m)
		}
		first = m
	}
	h.next(t, func(m seenSync) bool {
		return m.member.Rev == 3 && m.member.State == "active" && m.member.Email == "bob@example.com"
	})
	status(t, f.request(bobBrowser, "POST", "/logout-all", "", "", ""), 303)
	h.next(t, func(m seenSync) bool {
		return m.method == "POST" && m.path == hubPrefix+"/directory/members/"+bobID+"/sessions/revoke"
	})
	status(t, f.api("GET", "/me", bob, ""), 401)
	deletion := f.api("DELETE", "/companies/arca", owner, `{"confirm":"arca"}`)
	status(t, deletion, 202)
	h.next(t, func(m seenSync) bool { return m.method == "POST" && m.path == hubPrefix+"/directory/deregister" })
	d := parse[map[string]string](t, deletion)
	eventually(t, func() bool {
		return parse[job](t, f.api("GET", "/companies/arca/jobs/"+d["job"], owner, "")).State == "done"
	})
	status(t, f.api("GET", "/me", access(token), ""), 401)
}

func TestLinkRequiredWaitsForReconcile(t *testing.T) {
	h := &fakeHub{slug: "omni", collision: founderEmail, requests: make(chan seenSync, 64)}
	server := httptest.NewTLSServer(http.HandlerFunc(h.serve))
	defer server.Close()
	f := newFixture(t, publicHubClient(server))
	b := f.signIn(t, founderEmail)
	owner := access(f.authenticate(t, b, appClient, loopback))
	registerFake(t, f, h, owner)
	f.start(t)
	isOwner := func(m seenSync) bool { return m.member.Email == founderEmail && m.member.Rev == 1 }
	h.next(t, isOwner)
	eventually(t, func() bool {
		return strings.Contains(f.request(b, "GET", "/companies/omni", "", "", "").Body.String(), "precisa vincular")
	})
	f.clock.Add(60)
	f.s.kick()
	select {
	case msg := <-h.requests:
		t.Fatalf("link-required delivery should not be requeued by backoff: %+v", msg)
	case <-time.After(600 * time.Millisecond):
	}
	h.linked.Store(true)
	f.s.reconcile(context.Background(), destination{h.slug, hubOrigin, hubPrefix, 1})
	h.next(t, isOwner)
	eventually(t, func() bool {
		return !strings.Contains(f.request(b, "GET", "/companies/omni", "", "", "").Body.String(), "precisa vincular")
	})
}

func TestFounderReservationIsTransactional(t *testing.T) {
	f := newFixture(t, nil)
	owner := access(f.authenticate(t, f.signIn(t, founderEmail), appClient, loopback))
	guest := access(f.authenticate(t, f.signIn(t, "guest@example.com"), appClient, loopback))
	errorCode(t, f.api("POST", "/companies/arca/external", guest, regBody), 403, "forbidden")
	var wg sync.WaitGroup
	outcomes := make(chan *httptest.ResponseRecorder, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outcomes <- f.api("POST", fmt.Sprintf("/companies/company-%d/external", i), owner, regBody)
		}()
	}
	wg.Wait()
	close(outcomes)
	var reserved int
	for w := range outcomes {
		if w.Code == 202 {
			reserved++
			r := parse[registration](t, w)
			status(t, f.api("GET", "/companies/"+r.Slug+"/jobs/"+r.Job, owner, ""), 200)
		} else {
			errorCode(t, w, 409, "company_limit")
		}
	}
	if reserved != 3 {
		t.Fatalf("reserved %d companies, want exactly 3", reserved)
	}
	if len(f.activeCompanies(t, owner)) != 0 {
		t.Fatal("unverified companies exposed")
	}
}

func TestExternalConnectionRefusesRedirectAndPrivateIPs(t *testing.T) {
	t.Run("redirect", func(t *testing.T) {
		h := &fakeHub{slug: "arca", requests: make(chan seenSync, 64)}
		h.redirectVerify.Store(true)
		server := httptest.NewTLSServer(http.HandlerFunc(h.serve))
		defer server.Close()
		f := newFixture(t, publicHubClient(server))
		owner := access(f.authenticate(t, f.signIn(t, founderEmail), appClient, loopback))
		reg := registerFake(t, f, h, owner)
		// Run the first verification synchronously so we can inspect its result.
		f.s.verifyHub(context.Background(), destination{h.slug, hubOrigin, hubPrefix, 1}, reg.Secret)
		if h.redirected.Load() != 0 || len(f.activeCompanies(t, owner)) != 0 {
			t.Fatal("followed a redirect")
		}
		h.redirectVerify.Store(false)
		h.mu.Lock()
		h.secret = "wrong-registration-secret"
		h.mu.Unlock()
		f.s.verifyHub(context.Background(), destination{h.slug, hubOrigin, hubPrefix, 1}, reg.Secret)
		if len(f.activeCompanies(t, owner)) != 0 {
			t.Fatal("accepted the wrong HMAC")
		}
		h.mu.Lock()
		h.secret = reg.Secret
		h.mu.Unlock()
		f.clock.Add(15)
		f.start(t)
		h.next(t, func(m seenSync) bool { return m.member.Rev == 1 })
	})
	t.Run("mixed public and private DNS results", func(t *testing.T) {
		for _, address := range []string{"10.2.3.4", "127.0.0.1", "169.254.169.254", "::1", "::ffff:192.168.1.1", "fe80::1", "fc00::20"} {
			lookup := func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr(address)}, nil
			}
			dial := func(context.Context, string, string) (net.Conn, error) {
				t.Errorf("Dial called with unsafe DNS result %s", address)
				return nil, fmt.Errorf("unexpected dial")
			}
			c := externalClient(lookup, dial)
			res, e := c.Get(hubOrigin)
			if res != nil {
				res.Body.Close()
			}
			if e == nil || !strings.Contains(e.Error(), "non-public address") {
				t.Fatalf("unexpected result for %s: %v", address, e)
			}
		}
	})
}

func TestDirectoryPersonas(t *testing.T) {
	var secrets sync.Map
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/"), "/directory/verify")
		key, ok := secrets.Load(slug)
		var in struct{ Nonce string }
		if !ok || r.URL.Path != "/api/"+slug+"/directory/verify" || json.NewDecoder(r.Body).Decode(&in) != nil || in.Nonce == "" {
			w.WriteHeader(400)
			return
		}
		mac := hmac.New(sha256.New, []byte(key.(string)))
		fmt.Fprintf(mac, "%s\n%s", in.Nonce, slug)
		respond(w, 200, map[string]string{"tenant": slug, "hmac": hex.EncodeToString(mac.Sum(nil))})
	}))
	defer server.Close()
	f := newFixture(t, publicHubClient(server))
	signIn := func(email string) string { return access(f.authenticate(t, f.signIn(t, email), appClient, loopback)) }
	founder, omni, arca, guest := signIn(founderEmail), signIn("omni@example.com"), signIn("arca@example.com"), signIn("guest@example.com")
	for _, slug := range []string{"arca", "omni", "lumen"} {
		prefix := "/api/" + slug
		w := f.api("POST", "/companies/"+slug+"/external", founder, jsonText(map[string]string{"origin": hubOrigin, "api_prefix": prefix}))
		status(t, w, 202)
		reg := parse[registration](t, w)
		secrets.Store(slug, reg.Secret)
		f.s.verifyHub(context.Background(), destination{slug, hubOrigin, prefix, 1}, reg.Secret)
	}
	// The founder is an owner on both A and B. A real grant for hub A must
	// not carry any authority on B, even though the owner can act there.
	hubA := f.authenticate(t, f.signIn(t, founderEmail), "hub-arca", hubOrigin+"/api/arca/auth/oidc/callback")
	for _, op := range []struct{ method, path, body string }{
		{"GET", "/companies/omni/members", ""},
		{"POST", "/companies/omni/invites", `{"email":"new@example.com","role":"creator"}`},
		{"POST", "/companies/omni/external", `{"origin":"https://example.org","api_prefix":"/api/omni"}`},
		{"DELETE", "/companies/omni", `{"confirm":"omni"}`},
	} {
		errorCode(t, f.api(op.method, op.path, access(hubA), op.body), 401, "invalid_token")
	}
	status(t, f.api("GET", "/companies/omni/members", founder, ""), 200)
	for _, member := range []struct{ token, slug string }{{omni, "omni"}, {arca, "arca"}} {
		i := f.createInvite(t, founder, member.slug, "", "creator")
		status(t, f.api("POST", "/invites/"+i.Code+"/accept", member.token, ""), 204)
	}
	for _, p := range []struct{ token, slugs, role string }{{founder, "arca,lumen,omni", "owner"}, {omni, "omni", "creator"}, {arca, "arca", "creator"}, {guest, "", ""}} {
		var got []string
		for _, c := range f.activeCompanies(t, p.token) {
			if c.Slug == "lumen" && c.Name != "Personal" {
				t.Fatalf("personal hub display name = %q", c.Name)
			}
			got = append(got, c.Slug)
			if c.Role != p.role || c.State != "active" {
				t.Fatalf("unexpected role or state for %s: %+v", p.slugs, c)
			}
		}
		if strings.Join(got, ",") != p.slugs {
			t.Errorf("directory = %v, want %q", got, p.slugs)
		}
	}
	errorCode(t, f.api("GET", "/companies/omni/members", arca, ""), 403, "forbidden")
	i := f.createInvite(t, founder, "lumen", "guest@example.com", "creator")
	status(t, f.api("POST", "/invites/"+i.Code+"/accept", guest, ""), 204)
	if got := f.activeCompanies(t, guest); len(got) != 1 || got[0].Slug != "lumen" {
		t.Fatalf("invited guest directory = %+v, want Lumen only", got)
	}
}

func TestReplacementKeepsOldDestinationUntilAcknowledged(t *testing.T) {
	h := &fakeHub{slug: "arca", requests: make(chan seenSync, 64)}
	server := httptest.NewTLSServer(http.HandlerFunc(h.serve))
	defer server.Close()
	f := newFixture(t, publicHubClient(server))
	owner := access(f.authenticate(t, f.signIn(t, founderEmail), appClient, loopback))
	reg := registerFake(t, f, h, owner)
	ctx := context.Background()
	f.s.verifyHub(ctx, destination{h.slug, hubOrigin, hubPrefix, 1}, reg.Secret)
	h.refuseDeregister.Store(true)
	const replacement = "https://example.org"
	const body = `{"origin":"` + replacement + `","api_prefix":"/custom/v1"}`
	r := f.api("POST", "/companies/arca/external", owner, body)
	status(t, r, 202)
	next := parse[registration](t, r)
	path := "/companies/arca/jobs/" + next.Job
	for _, w := range f.s.dueWork(ctx) {
		if w.id != "replace:arca:" {
			t.Fatalf("unexpected work before acknowledgement: %s", w.id)
		}
		w.run()
	}
	if j := parse[job](t, f.api("GET", path, owner, "")); j.State != "deregister_unconfirmed" {
		t.Fatal(j)
	}
	if len(f.activeCompanies(t, owner)) != 0 {
		t.Fatal("replacement activated without deregistration")
	}
	var origin string
	must(f.s.db.QueryRow(`SELECT origin FROM companies WHERE slug='arca'`).Scan(&origin))
	if origin != hubOrigin {
		t.Fatal("lost old destination")
	}
	h.refuseDeregister.Store(false)
	f.clock.Add(300)
	for _, w := range f.s.dueWork(ctx) {
		w.run()
	}
	must(f.s.db.QueryRow(`SELECT origin FROM companies WHERE slug='arca'`).Scan(&origin))
	if origin != replacement {
		t.Fatal("replacement was not promoted after acknowledgement")
	}
	if j := parse[job](t, f.api("GET", path, owner, "")); j.State != "queued" || j.Step != "verify" {
		t.Fatal(j)
	}
}
