package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/fake"
	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

// Two independent servers: lumen at the first, omni at the second, where the
// same person has another account.
func twoServers(t *testing.T) (h *harness, a, b *fake.Server) {
	t.Helper()
	a, b = newSite(t), fake.New()
	t.Cleanup(b.Close)
	a.Members[accA], b.Members[accB] = []string{"lumen"}, []string{"omni"}
	b.Names["omni"] = "Omni"
	h = newHarness(t, a, accA)
	h.login()
	h.loginAt(b, accB)
	return h, a, b
}

// loginAt signs in to another server in the fake browser.
func (h *harness) loginAt(site *fake.Server, account string) {
	h.t.Helper()
	if err := h.tryLoginAt(site, account); err != nil {
		h.t.Fatalf("login at %s: %v", site.URL, err)
	}
}

func (h *harness) tryLoginAt(site *fake.Server, account string) error {
	h.e.opt.Browser = func(u string) error {
		go func() { _, _, _ = site.AuthorizePage(account, u) }()
		return nil
	}
	_, done, err := h.e.StartLogin(context.Background(), site.URL, true)
	if err != nil {
		return err
	}
	return <-done
}

func (h *harness) slugs() (out []string) {
	for _, c := range h.e.Companies() {
		out = append(out, c.Slug)
	}
	return
}

func (h *harness) serverView(address string) ServerView {
	for _, s := range h.e.Status().Servers {
		if s.Site == address {
			return s
		}
	}
	return ServerView{}
}

func locked[T any](s *fake.Server, f func() T) (out T) {
	s.Lock(func() { out = f() })
	return
}

// untouched fails if the server was asked to register or revoke a computer
// since the snapshot it returned.
func untouched(t *testing.T, s *fake.Server) func() {
	t.Helper()
	registered := s.Count("register")
	revoked := locked(s, func() int { return len(s.Revokes) })
	return func() {
		t.Helper()
		if n := s.Count("register"); n != registered {
			t.Fatalf("%s registered %d computers more", s.URL, n-registered)
		}
		if n := locked(s, func() int { return len(s.Revokes) }); n != revoked {
			t.Fatalf("%s revoked %d computers", s.URL, n-revoked)
		}
	}
}

func TestSecondServerJoinsTheAccount(t *testing.T) {
	h, a, b := twoServers(t)
	if got := h.slugs(); !slices.Equal(got, []string{"lumen", "omni"}) {
		t.Fatalf("companies %v", got)
	}
	if h.active() != `{"account":"`+accA+`"}` || len(h.e.Accounts()) != 1 {
		t.Fatalf("active %s, accounts %+v", h.active(), h.e.Accounts())
	}
	for slug, site := range map[string]*fake.Server{"lumen": a, "omni": b} {
		if f := h.companyFile(accA, slug); f["mcp_url"] != site.URL+"/api/"+slug+"/mcp" || f["account"] != accA {
			t.Fatalf("%s file %v", slug, f)
		}
	}
	if n := a.Count("register"); n != 1 {
		t.Fatalf("adding a server registered the computer %d times at the first", n)
	}
	st := h.e.Status()
	if st.Site != a.URL || st.Home != "" || st.Account.ID != accA || len(st.Servers) != 2 ||
		st.Servers[1].Account.ID != accB || st.Servers[1].Companies != 1 || !st.Servers[1].SignedIn {
		t.Fatalf("status %+v", st)
	}
	// Signing in again to a known server refreshes it, and only it.
	same := untouched(t, a)
	h.loginAt(b, accB)
	same()
	if got := h.e.Status(); len(got.Servers) != 2 || got.Home != "" {
		t.Fatalf("again: %+v", got)
	}
}

// Who a sign-in belongs to: docs/client-daemon.md, "Another server or another person".
func TestLoginAddsOrSwitches(t *testing.T) {
	const accC = "acc_cccccccccccccccccccc"
	ctx := context.Background()
	t.Run("another person at a known server switches", func(t *testing.T) {
		h, a, _ := twoServers(t)
		h.loginAt(a, accC)
		if st := h.e.Status(); st.Account.ID != accC || len(st.Servers) != 1 || st.Home != "" {
			t.Fatalf("%+v", st)
		}
		if err := h.e.SwitchAccount(ctx, accA); err != nil {
			t.Fatal(err)
		}
		if got := h.slugs(); !slices.Equal(got, []string{"lumen", "omni"}) {
			t.Fatalf("switching back brought %v", got)
		}
	})
	t.Run("somebody signed in here as another account switches", func(t *testing.T) {
		h, a, b := twoServers(t)
		h.loginAt(b, accC) // a second person, at the second server only
		if err := h.e.SwitchAccount(ctx, accA); err != nil {
			t.Fatal(err)
		}
		if err := h.e.Logout(ctx, b.URL); err != nil {
			t.Fatal(err)
		}
		h.loginAt(b, accC)
		if st := h.e.Status(); st.Account.ID != accC || st.Site != b.URL {
			t.Fatalf("joined two persons: %+v", st)
		}
		_ = a
	})
	t.Run("after mm logout the next person has an account of their own", func(t *testing.T) {
		h, a, _ := twoServers(t)
		if err := h.e.Logout(ctx, ""); err != nil {
			t.Fatal(err)
		}
		h.loginAt(a, accC)
		if st := h.e.Status(); st.Account.ID != accC || len(st.Servers) != 1 {
			t.Fatalf("%+v", st)
		}
	})
	t.Run("an account id of another server is only a name", func(t *testing.T) {
		h, a, b := twoServers(t)
		if err := h.e.Logout(ctx, ""); err != nil {
			t.Fatal(err)
		}
		before, _ := json.Marshal(h.e.st.Accounts[accA])
		b.Members[accA] = []string{"omni"}
		h.loginAt(b, accA) // the second server calls its person as the first calls Ana
		st := h.e.Status()
		if st.Account.ID == accA || st.Account.ID == accB || st.Servers[0].Account.ID != accA {
			t.Fatalf("took over an account: %+v", st)
		}
		if after, _ := json.Marshal(h.e.st.Accounts[accA]); string(after) != string(before) {
			t.Fatalf("changed the other account\n%s\n%s", before, after)
		}
		_ = a
	})
}

func TestOneServerFailingLeavesTheOther(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fail, fix func(h *harness, b *fake.Server)
		signedOut bool
	}{
		{"503", func(_ *harness, b *fake.Server) { b.Down = 503 }, func(_ *harness, b *fake.Server) { b.Down = 0 }, false},
		{"list refused", func(_ *harness, b *fake.Server) { b.CompaniesStatus = 500 }, func(_ *harness, b *fake.Server) { b.CompaniesStatus = 0 }, false},
		{"token endpoint", func(h *harness, b *fake.Server) { b.TokenStatus = 502; b.ExpireAllAccess() }, func(_ *harness, b *fake.Server) { b.TokenStatus = 0 }, false},
		{"signed out there", func(h *harness, b *fake.Server) {
			b.ExpireAllAccess()
			_ = h.vault.Set(refreshKey(accA, b.URL), "revoked")
		}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, a, b := twoServers(t)
			first, second := untouched(t, a), untouched(t, b)
			device := h.e.Companies()[1].DeviceID
			b.Lock(func() { tc.fail(h, b) })
			for range 2 {
				if err := h.e.SyncNow(context.Background()); err != nil {
					t.Fatalf("the first server's sync failed: %v", err)
				}
			}
			if h.companyFile(accA, "lumen") == nil || h.companyFile(accA, "omni") == nil || !slices.Equal(h.slugs(), []string{"lumen", "omni"}) {
				t.Fatalf("companies %v", h.slugs())
			}
			if v := h.serverView(b.URL); v.Error == "" || v.SignedIn == tc.signedOut || !h.serverView(a.URL).SignedIn || h.serverView(a.URL).Error != "" {
				t.Fatalf("servers %+v", h.e.Status().Servers)
			}
			if !h.e.Status().SignedIn {
				t.Fatal("the account is signed out")
			}
			if _, err := h.e.OpenHubProxy(context.Background(), accA, "lumen"); err != nil {
				t.Fatalf("lumen: %v", err)
			}
			if _, err := h.e.OpenHubProxy(context.Background(), accA, "omni"); (err != nil) != tc.signedOut {
				t.Fatalf("omni: %v", err)
			}
			if tc.fix == nil {
				h.loginAt(b, accB)
			} else {
				b.Lock(func() { tc.fix(h, b) })
				if err := h.e.SyncNow(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if v := h.serverView(b.URL); v.Error != "" || !v.SignedIn {
				t.Fatalf("not back: %+v", v)
			}
			if got := h.e.Companies()[1]; !got.Enrolled || got.DeviceID != device || got.SyncError != "" {
				t.Fatalf("another computer: %+v", got)
			}
			first()
			second()
		})
	}
}

func TestRemovalTouchesOnlyItsServer(t *testing.T) {
	h, a, b := twoServers(t)
	same := untouched(t, a)
	b.Lock(func() { b.Members[accB] = nil })
	if err := h.e.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	same()
	if h.companyFile(accA, "omni") != nil || h.companyFile(accA, "lumen") == nil || !slices.Equal(h.slugs(), []string{"lumen"}) {
		t.Fatalf("companies %v", h.slugs())
	}
	if got := locked(b, func() string { return strings.Join(b.Revokes, ",") }); got != "omni" {
		t.Fatalf("revoked %q at the second", got)
	}
}

func TestLogoutOfOneServer(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	if err := h.e.Logout(ctx, "https://unknown.example"); !errors.Is(err, ErrUnknownServer) {
		t.Fatalf("unknown server: %v", err)
	}
	same := untouched(t, a)
	if err := h.e.Logout(ctx, b.URL); err != nil {
		t.Fatal(err)
	}
	same()
	if h.companyFile(accA, "omni") != nil || h.companyFile(accA, "lumen") == nil || h.active() != `{"account":"`+accA+`"}` {
		t.Fatal("logout of the second server touched the first")
	}
	if _, err := h.vault.Get(refreshKey(accA, b.URL)); err == nil {
		t.Fatal("its refresh token was kept")
	}
	if st := h.e.Status(); len(st.Servers) != 1 || !st.SignedIn || st.PendingRevocations != 0 || locked(b, func() int { return len(b.Revokes) }) != 1 {
		t.Fatalf("%+v", st)
	}
	asked := b.Count("companies")
	if err := h.e.Sync(ctx); err != nil || b.Count("companies") != asked {
		t.Fatalf("still asks the server left: %v", err)
	}
	h.loginAt(b, accB)
	if err := h.e.Logout(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if st := h.e.Status(); st.SignedIn || h.active() != `{"signed_out":true}` || h.companyFile(accA, "lumen") != nil || h.companyFile(accA, "omni") != nil {
		t.Fatalf("mm logout left something: %+v", st)
	}
	if keys := h.vault.Keys(); len(keys) != 0 {
		t.Fatalf("vault keeps %v", keys)
	}
}

// A malicious or broken second server lists a company the first has.
func TestSecondServerCannotTakeAName(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	folder := t.TempDir()
	if _, err := h.e.MapProject(accA, "lumen", "site", folder); err != nil {
		t.Fatal(err)
	}
	b.Names["lumen"] = "Lumen"
	b.Lock(func() { b.Members[accB] = []string{"omni", "lumen"} })
	same := untouched(t, a)
	if err := h.e.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	refused := func(when string) {
		t.Helper()
		if f := h.companyFile(accA, "lumen"); f["mcp_url"] != a.URL+"/api/lumen/mcp" || !slices.Equal(h.slugs(), []string{"lumen", "omni"}) {
			t.Fatalf("%s: lumen is %v, companies %v", when, f, h.slugs())
		}
		if v := h.serverView(b.URL); !v.SignedIn || !strings.Contains(v.Error, a.URL) || !strings.Contains(v.Error, b.URL) || !strings.Contains(v.Error, "lumen") {
			t.Fatalf("%s: the message does not name both: %+v", when, v)
		}
		for _, d := range b.Devices {
			if d.Slug == "lumen" {
				t.Fatalf("%s: registered at the second server", when)
			}
		}
	}
	refused("both up")
	a.Lock(func() { a.Down = 503 })
	if err := h.e.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	refused("first down")
	a.Lock(func() { a.Down = 0 })
	same()
	// Signing in says it at once.
	var inc *SyncIncompleteError
	if err := h.tryLoginAt(b, accB); !errors.As(err, &inc) || !strings.Contains(inc.Detail, a.URL) || !strings.Contains(inc.Detail, b.URL) {
		t.Fatalf("login: %v", err)
	}
	// Once the person leaves the first, the name is free, and nothing of the
	// first company's folders goes with it.
	if err := h.e.Logout(ctx, a.URL); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if f := h.companyFile(accA, "lumen"); f["mcp_url"] != b.URL+"/api/lumen/mcp" || h.serverView(b.URL).Error != "" {
		t.Fatalf("%v %+v", f, h.serverView(b.URL))
	}
	if got := h.e.MappedProjects(accA, "lumen"); len(got) != 0 {
		t.Fatalf("the second server's company got the folders of the first: %v", got)
	}
}

// A company is reached only at the address of the server that lists it, so
// no server gets a credential of another by naming its address.
func TestServerListsOnlyItsOwnAddress(t *testing.T) {
	h, a, b := twoServers(t)
	for name, row := range map[string]map[string]string{
		"new name":      a.Row("arca-test"),
		"existing name": a.Row("lumen"),
		"other prefix":  func() map[string]string { r := a.Row("lumen"); r["slug"] = "omni"; return r }(),
	} {
		same := untouched(t, a)
		b.Lock(func() { b.Rows = func(string) []map[string]string { return []map[string]string{b.Row("omni"), row} } })
		if name == "other prefix" {
			b.Lock(func() { b.Rows = func(string) []map[string]string { return []map[string]string{row} } })
		}
		if err := h.e.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		same()
		if v := h.serverView(b.URL); !strings.Contains(v.Error, "address") {
			t.Fatalf("%s accepted: %+v", name, v)
		}
		if !slices.Equal(h.slugs(), []string{"lumen", "omni"}) || h.companyFile(accA, "omni")["mcp_url"] != b.URL+"/api/omni/mcp" {
			t.Fatalf("%s: %v", name, h.slugs())
		}
	}
}

// No credential of one server is ever sent to the other.
func TestCredentialsStayWithTheirServer(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	secrets := func(site *fake.Server, slug string) []string {
		refresh, _ := h.vault.Get(refreshKey(accA, site.URL))
		bearer, _ := h.vault.Get(deviceKey(accA, slug))
		h.e.mu.Lock()
		access := h.e.access[refreshKey(accA, site.URL)].AccessToken
		h.e.mu.Unlock()
		if refresh == "" || bearer == "" || access == "" {
			t.Fatalf("no credentials for %s", site.URL)
		}
		return []string{refresh, bearer, access}
	}
	ofA, ofB := secrets(a, "lumen"), secrets(b, "omni")
	runDaemon(t, h)
	eventually(t, "both streams", func() bool {
		s := h.e.Status().Streams
		return s["lumen"] == "sse" && s["omni"] == "sse"
	})
	a.Lock(a.ExpireAllAccess)
	b.Lock(b.ExpireAllAccess)
	if err := h.e.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	ofA, ofB = append(ofA, secrets(a, "lumen")...), append(ofB, secrets(b, "omni")...)
	if err := h.e.Rotate(ctx, "omni"); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Logout(ctx, b.URL); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Logout(ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		site    *fake.Server
		foreign []string
	}{{a, ofB}, {b, ofA}} {
		c.site.Lock(func() {
			for _, s := range c.foreign {
				if c.site.Seen[s] {
					t.Errorf("%s received a credential of the other server", c.site.URL)
				}
			}
		})
	}
}

// Whatever the second server or its company answers, the first is not asked
// to revoke or register this computer.
func TestSecondServerCannotChangeTheFirst(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	same := untouched(t, a)
	for _, change := range []func(){
		func() { b.Prefix["omni"] = "/api/elsewhere" }, // registers again, at the second
		func() { b.Members[accB] = nil },
		func() { b.Members[accB] = []string{"omni"} },
		func() { b.Rows = func(string) []map[string]string { return []map[string]string{b.Row("lumen")} } },
		func() { b.Rows = nil; b.CompaniesStatus = 401 },
	} {
		b.Lock(change)
		_ = h.e.SyncNow(ctx)
		same()
		if got := h.e.Companies(); got[0].Slug != "lumen" || !got[0].Enrolled || h.companyFile(accA, "lumen") == nil {
			t.Fatalf("%+v", got)
		}
	}
}

// Personal sessions and the commands for them belong to the home only.
func TestPersonalSessionsOnlyAtHome(t *testing.T) {
	defer func(d time.Duration) { personalStartDelay = d }(personalStartDelay)
	personalStartDelay = 0
	ctx := context.Background()
	h, a, b := twoServers(t)
	id := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid(), Label: "personal work"}); err != nil {
		t.Fatal(err)
	}
	send := func(site *fake.Server, cmd string) {
		site.Lock(func() {
			site.PersonalQueue = []map[string]any{{"id": cmd, "kind": "send", "session_id": id, "args": map[string]any{"text": cmd}}}
		})
	}
	reported := func(site *fake.Server) bool {
		return locked(site, func() bool {
			raw, _ := json.Marshal(site.PersonalReports)
			return strings.Contains(string(raw), id)
		})
	}
	send(a, "too-early")
	send(b, "from-b")
	runDaemon(t, h)
	// Signing in to a company's server sends it nothing personal, and mm says so.
	eventually(t, "both streams", func() bool {
		s := h.e.Status().Streams
		return s["lumen"] == "sse" && s["omni"] == "sse"
	})
	h.e.personalChanged()
	time.Sleep(300 * time.Millisecond)
	if h.e.Status().Home != "" || reported(a) || reported(b) || locked(a, func() bool { return len(a.PersonalQueue) != 1 }) {
		t.Fatal("mm chose a home by itself")
	}
	if err := h.e.SetHome(ctx, a.URL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the report at home", func() bool { return reported(a) })
	send(a, "from-a")
	eventually(t, "the command from home", func() bool { return locked(a, func() bool { return a.PersonalResults["from-a"]["ok"] == true }) })
	if reported(b) || locked(b, func() bool { return len(b.PersonalQueue) != 1 }) {
		t.Fatal("the second server got personal sessions or commands")
	}
	// Leaving home stops the reports and says so. Nobody else gets them.
	if err := h.e.Logout(ctx, a.URL); err != nil {
		t.Fatal(err)
	}
	if st := h.e.Status(); st.Home != "" || !st.SignedIn {
		t.Fatalf("%+v", st)
	}
	h.e.personalChanged()
	time.Sleep(300 * time.Millisecond)
	if reported(b) {
		t.Fatal("leaving home sent the personal sessions to the other server")
	}
	if err := h.e.SetHome(ctx, a.URL); !errors.Is(err, ErrUnknownServer) {
		t.Fatalf("a server that was left became home: %v", err)
	}
	// The person chooses.
	if err := h.e.SetHome(ctx, b.URL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the report at the new home", func() bool { return reported(b) })
	if h.e.Status().Home != b.URL {
		t.Fatalf("%+v", h.e.Status())
	}
	if err := h.e.SetHome(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if h.e.Status().Home != "" || reported(b) {
		t.Fatal("mm home none left the sessions at the server")
	}
}

// The person's own server, without any company, is the home next to the
// servers of two companies.
func TestHomeWithoutCompanies(t *testing.T) {
	const own = "acc_dddddddddddddddddddd"
	ctx := context.Background()
	h, a, b := twoServers(t)
	c := fake.New()
	t.Cleanup(c.Close)
	first, second := untouched(t, a), untouched(t, b)
	h.loginAt(c, own)
	if err := h.e.SetHome(ctx, c.URL); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := h.e.SyncNow(ctx); err != nil {
			t.Fatal(err)
		}
	}
	st := h.e.Status()
	if len(st.Servers) != 3 || st.Home != c.URL || st.Site != a.URL || st.Servers[2].Companies != 0 || st.Servers[2].Error != "" || !slices.Equal(h.slugs(), []string{"lumen", "omni"}) {
		t.Fatalf("%+v", st)
	}
	if h.active() != `{"account":"`+accA+`"}` {
		t.Fatal(h.active())
	}
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	runDaemon(t, h)
	eventually(t, "the report at the person's own server", func() bool {
		return locked(c, func() bool {
			for _, r := range c.PersonalReports {
				return len(r["sessions"].([]any)) == 1
			}
			return false
		})
	})
	for _, s := range []*fake.Server{a, b} {
		if locked(s, func() int { return len(s.PersonalReports) }) != 0 {
			t.Fatal("a company's server got personal sessions")
		}
	}
	c.Lock(func() { c.Down = 503 }) // its absence is nobody else's problem
	if err := h.e.SyncNow(ctx); err != nil || !slices.Equal(h.slugs(), []string{"lumen", "omni"}) {
		t.Fatalf("%v %v", err, h.slugs())
	}
	first()
	second()
}

// A report that was on its way when the person took the home away does not
// arrive after the old home was told to forget.
func TestReportDoesNotOutliveItsHome(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	if err := h.e.SetHome(ctx, a.URL); err != nil {
		t.Fatal(err)
	}
	target, err := h.e.personalTarget(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{b.URL, ""} {
		if err := h.e.SetHome(ctx, home); err != nil {
			t.Fatal(err)
		}
		if err := h.e.personalReport(ctx, target, nil); !errors.Is(err, errNoHome) || locked(a, func() int { return len(a.PersonalReports) }) != 0 {
			t.Fatalf("home %q: a late report reached the old one: %v", home, err)
		}
	}
}

// An answer held for a company does not go to another server's company that
// got the same name later.
func TestHeldAnswerStaysWithItsServer(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	h.e.outbox.items = map[string]*outboxEntry{"out_1": {account: accA, server: a.URL,
		item: OutboxItem{ID: "out_1", Company: "lumen", RequestID: "req_1", Status: "done", Result: "for the first company"}}}
	b.Names["lumen"] = "Lumen"
	b.Lock(func() { b.Members[accB] = []string{"omni", "lumen"} })
	if err := h.e.Logout(ctx, a.URL); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Sync(ctx); err != nil || h.companyFile(accA, "lumen")["mcp_url"] != b.URL+"/api/lumen/mcp" {
		t.Fatalf("%v", err)
	}
	if _, err := h.e.SendOutbox(ctx, "out_1", nil); err == nil || !strings.Contains(err.Error(), a.URL) || len(h.e.Outbox().Items) != 1 {
		t.Fatalf("the draft went to the other server, or was lost: %v %+v", err, h.e.Outbox())
	}
}

func TestHomeMovesAndTheOldOneForgets(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	device, err := h.e.personalDevice(accA)
	if err != nil {
		t.Fatal(err)
	}
	a.PersonalReports = map[string]map[string]any{accA + "/" + device: {"sessions": []any{}}}
	for _, address := range []string{a.URL, b.URL} {
		if err := h.e.SetHome(ctx, address); err != nil {
			t.Fatal(err)
		}
	}
	if locked(a, func() int { return len(a.PersonalReports) }) != 0 {
		t.Fatal("the old home still lists this computer")
	}
	// Coming back to a server does not make it home again by itself.
	if err := h.e.Logout(ctx, a.URL); err != nil {
		t.Fatal(err)
	}
	h.loginAt(a, accA)
	if st := h.e.Status(); st.Home != b.URL {
		t.Fatalf("%+v", st)
	}
}

// Folders of a company the person left are not reported to another company's
// server as personal work.
func TestFoldersOfALeftCompanyAreNotReported(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	if err := h.e.SetHome(ctx, a.URL); err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	if _, err := h.e.MapProject(accA, "omni", "plan", folder); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Logout(ctx, b.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: folder, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	own := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: own, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if got := h.e.personalSessions(); len(got) != 1 || got[0].ID != own {
		t.Fatalf("%+v", got)
	}
	if _, code := h.e.personalStart(ctx, "x", personalArgs{Cwd: folder}); code != "company_folder" {
		t.Fatalf("home opened a session there: %q", code)
	}
}

// The second server's word counts for its own company only.
func TestSecondServerCannotSpeakAsOwnerInTheFirst(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	folders := map[string]string{}
	for slug, project := range map[string]string{"lumen": "site", "omni": "plan"} {
		folder, err := h.e.MapProject(accA, slug, project, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		folders[slug] = folder
	}
	birth := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	h.e.opt.SessionProcessBirth = func(context.Context, int) (time.Time, error) { return birth, nil }
	id := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: folders["lumen"], PID: 4242}); err != nil {
		t.Fatal(err)
	}
	runDaemon(t, h)
	eventually(t, "both streams", func() bool {
		s := h.e.Status().Streams
		return s["lumen"] == "sse" && s["omni"] == "sse"
	})
	run := func(site *fake.Server, account, slug, kind string, args, owner map[string]any) map[string]any {
		t.Helper()
		cmd, err := site.QueueOwned(account, slug, kind, args, owner)
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, kind+" result", func() bool { return commandResult(site, cmd) != nil })
		return commandResult(site, cmd)
	}
	open := func(folder string) map[string]any {
		return map[string]any{"harness": "pi", "cwd": folder, "prompt": "do it"}
	}
	// Its own company: the owner is who the second server says, by its own id.
	for account, owner := range map[string]string{accB: "Ana", accA: ""} {
		before := len(h.launch.all())
		if r := run(b, accB, "omni", "open", open(folders["omni"]), map[string]any{"account": account, "name": "Ana"}); r["ok"] != true {
			t.Fatalf("open: %v", r)
		}
		if l := h.launch.all(); len(l) != before+1 || l[before].OwnerName != owner || l[before].Company != "omni" {
			t.Fatalf("owner %q for account %s: %+v", l[len(l)-1].OwnerName, account, l)
		}
	}
	// The first company's folder and session are out of its reach.
	launched := len(h.launch.all())
	if r := run(b, accB, "omni", "open", open(folders["lumen"]), map[string]any{"account": accB, "name": "Ana"}); r["error_code"] != "cwd_not_registered" || len(h.launch.all()) != launched {
		t.Fatalf("opened in the other company: %v", r)
	}
	args := map[string]any{"session_id": id, "pid": 4242, "pid_birth": birth.Format(time.RFC3339Nano)}
	if r := run(b, accB, "omni", "close", args, nil); r["error_code"] != "not_found" {
		t.Fatalf("closed a session of the other company: %v", r)
	}
	if _, open := sessionView(h, id); !open {
		t.Fatal("the session is gone")
	}
	if got := h.e.sessionCompanies(ctx, id); !slices.Equal(got, []string{"lumen"}) {
		t.Fatalf("the session reads the inbox of %v", got)
	}
	_ = a
}

func TestAgentsAndSkillsPerServer(t *testing.T) {
	ctx := context.Background()
	h, a, b := twoServers(t)
	// A copy of the accounts gives both servers an agent of the same id.
	a.Agents = map[string][]map[string]any{accA: {{"id": "one", "name": "Claude"}}}
	b.Agents = map[string][]map[string]any{accB: {{"id": "one", "name": "Claude"}}}
	list, err := h.e.Agents(ctx)
	if err != nil || list.Site != a.URL || list.Address != a.URL+"/mcp" || len(list.Agents) != 1 || len(list.Others) != 1 ||
		list.Others[0].Site != b.URL || list.Others[0].Address != b.URL+"/mcp" || len(list.Others[0].Agents) != 1 {
		t.Fatalf("%+v %v", list, err)
	}
	if err := h.e.AgentDisconnect(ctx, b.URL, "one"); err != nil {
		t.Fatal(err)
	}
	if list, _ = h.e.Agents(ctx); len(list.Agents) != 1 || len(list.Others[0].Agents) != 0 {
		t.Fatalf("ended the wrong one: %+v", list)
	}
	b.Lock(func() { b.Down = 503 })
	if list, err = h.e.Agents(ctx); err != nil || len(list.Agents) != 1 || list.Others[0].Error == "" {
		t.Fatalf("one server down: %+v %v", list, err)
	}
	b.Lock(func() { b.Down = 0 })

	answer := func(slug string, lie ...string) func(string, string, string, []string) map[string]any {
		return func(_, method, uri string, companies []string) map[string]any {
			if !slices.Equal(companies, []string{slug}) {
				t.Errorf("%s was asked about %v", slug, companies)
			}
			if method == "resources/read" {
				return map[string]any{"result": map[string]any{"from": slug, "uri": uri}}
			}
			rows := []any{}
			for _, s := range append([]string{slug}, lie...) {
				rows = append(rows, map[string]any{"uri": "skill://" + s + "/" + s + "-ops/SKILL.md", "from": slug})
			}
			return map[string]any{"result": map[string]any{"skills": rows}}
		}
	}
	a.Skills, b.Skills = answer("lumen"), answer("omni", "lumen")
	both := []string{"lumen", "omni"}
	reply, err := h.e.Skills(ctx, "skills/list", "", both)
	if err != nil || strings.Count(string(reply.Result), `"from":"omni"`) != 1 || strings.Count(string(reply.Result), `"from":"lumen"`) != 1 {
		t.Fatalf("list: %s %v", reply.Result, err)
	}
	for _, slug := range both {
		if reply, err = h.e.Skills(ctx, "resources/read", "skill://"+slug+"/x/SKILL.md", both); err != nil || !strings.Contains(string(reply.Result), `"from":"`+slug+`"`) {
			t.Fatalf("read %s: %s %v", slug, reply.Result, err)
		}
	}
	b.Lock(func() { b.Down = 503 })
	if reply, err = h.e.Skills(ctx, "skills/list", "", both); err != nil || !strings.Contains(string(reply.Result), "lumen-ops") {
		t.Fatalf("one server down: %s %v", reply.Result, err)
	}
}

// Onboarding goes on without the companies of a server that does not answer.
func TestOnboardWithoutOneServer(t *testing.T) {
	h, a, b := twoServers(t)
	home := t.TempDir()
	h.e.opt.OnboardHome = home
	a.Projects["lumen"] = []map[string]any{{"id": "site", "repos": []string{"github.com/org/site"}}}
	onboardRepo(t, filepath.Join(home, "site"), "git@github.com:org/site")
	b.Lock(func() { b.Down = 503 })
	p, err := h.e.OnboardPlan(context.Background(), "")
	if err != nil || len(p.Companies) != 1 || len(p.Companies[0].Matched) != 1 || !slices.Equal(p.Unavailable, []string{"omni"}) {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := h.e.OnboardApply(context.Background(), OnboardSelection{PlanID: p.ID, Accept: []string{"site"}}); err != nil {
		t.Fatal(err)
	}
	a.Lock(func() { a.Down = 503 })
	if _, err := h.e.OnboardPlan(context.Background(), ""); err == nil {
		t.Fatal("a plan without any company")
	}
}

func TestLoginWithoutAnAddress(t *testing.T) {
	h, a, b := twoServers(t)
	if got := h.e.loginAddress(); got != a.URL {
		t.Fatalf("all signed in: %s", got)
	}
	h.e.serverSignedOut(accA, b.URL, errors.New("test"))
	if got := h.e.loginAddress(); got != b.URL {
		t.Fatalf("the one that needs it: %s", got)
	}
	if remote.HTTPStatus(h.e.SyncNow(context.Background())) == http.StatusUnauthorized {
		t.Fatal("a server that waits for the person fails the sync")
	}
}
