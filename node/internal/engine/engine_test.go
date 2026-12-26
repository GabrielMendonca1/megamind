package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"megamind/node/internal/fake"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

const accA = "acc_aaaaaaaaaaaaaaaaaaaa"

type fakeLauncher struct {
	mu       sync.Mutex
	launches []Launch
	stopped  []int
}

// Stop accepts only pid 4242 born at fakeBirth.
func (f *fakeLauncher) Stop(_ context.Context, pid int, birth time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pid != 4242 || !birth.Equal(fakeBirth) {
		return ErrNotLaunched
	}
	f.stopped = append(f.stopped, pid)
	return nil
}

var fakeBirth = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func (f *fakeLauncher) Start(l Launch) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launches = append(f.launches, l)
	return "headless:test", nil
}
func (f *fakeLauncher) Close() {}
func (f *fakeLauncher) all() []Launch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Launch(nil), f.launches...)
}

type harness struct {
	t      *testing.T
	site   *fake.Server
	e      *Engine
	root   string
	vault  *vault.File
	launch *fakeLauncher
	// as is the account the fake browser signs in.
	as string
}

func newHarness(t *testing.T, site *fake.Server, account string) *harness {
	t.Helper()
	root := filepath.Join(t.TempDir(), ".config", "megamind")
	layout := paths.New(root)
	v := vault.NewFile(layout.VaultFile())
	h := &harness{t: t, site: site, root: root, vault: v, launch: &fakeLauncher{}, as: account}
	e, err := New(Options{Layout: layout, Vault: v, HTTP: site.Client(), Site: site.URL, Hostname: "test-host",
		OnboardHome: filepath.Dir(filepath.Dir(root)), Launcher: h.launch, Logf: t.Logf, Browser: func(u string) error {
			go func() {
				if status, _, err := site.AuthorizePage(h.as, u); err != nil || (status != 200 && status != 400) {
					t.Errorf("authorize: callback status %d, %v", status, err)
				}
			}()
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	h.e = e
	return h
}

func newSite(t *testing.T) *fake.Server {
	s := fake.New()
	t.Cleanup(s.Close)
	s.Names["lumen"], s.Names["arca-test"] = "Lumen", "ARCA"
	s.Prefix["arca-test"] = "/api/local-arca"
	return s
}

func (h *harness) login() {
	h.t.Helper()
	_, done, err := h.e.StartLogin(context.Background(), "", true)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := <-done; err != nil {
		h.t.Fatalf("login: %v", err)
	}
}

func (h *harness) companyFile(account, slug string) map[string]string {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.root, "accounts", account, "companies", slug+".json"))
	if err != nil {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		h.t.Fatal(err)
	}
	return m
}

func (h *harness) active() string {
	raw, _ := os.ReadFile(filepath.Join(h.root, "active.json"))
	return string(raw)
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second) // slow Windows runners (CI 47660710065)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestExchangeDeviceLabel(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"192.168.0.52", map[string]string{"darwin": "Mac", "windows": "Windows PC", "linux": "Linux"}[runtime.GOOS] + " Megamind"},
		{strings.Repeat("a", 85), strings.Repeat("a", 71) + " Megamind"},
	} {
		site := newSite(t)
		site.Members[accA] = []string{"lumen"}
		h := newHarness(t, site, accA)
		opt := h.e.opt
		opt.Hostname = ""
		opt.MachineName = func() string { return tc.name }
		var err error
		h.e, err = New(opt)
		if err != nil {
			t.Fatal(err)
		}
		h.login()
		site.Lock(func() {
			for _, d := range site.Devices {
				if d.Label != tc.want {
					t.Errorf("exchange label = %q, want %q", d.Label, tc.want)
				}
			}
			if len(site.Devices) == 0 {
				t.Error("no device exchanged")
			}
		})
	}
}

func TestSyncRelabelsPreviouslyEnrolledDevice(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	previous := h.e.Companies()[0].DeviceID
	opt := h.e.opt
	opt.Hostname = "Renamed workstation"
	restarted, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.Companies()[0].DeviceID; got != previous || got == "" {
		t.Fatalf("device was not reused: %q -> %q", previous, got)
	}
	site.Lock(func() {
		for _, d := range site.Devices {
			if got := d.Prefs["label"]; got != "Renamed workstation Megamind" {
				t.Errorf("synced label = %v", got)
			}
		}
	})
}

func TestLoginEnrollsAndWritesAgentFiles(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test", "lumen"}
	h := newHarness(t, site, accA)
	h.login()

	if h.active() != `{"account":"`+accA+`"}` {
		t.Fatalf("active.json = %s", h.active())
	}
	arca := h.companyFile(accA, "arca-test")
	if arca == nil || arca["mcp_url"] != site.URL+"/api/local-arca/mcp" || arca["events_url"] != site.URL+"/api/local-arca/events" || arca["name"] != "ARCA" {
		t.Fatalf("arca file %v", arca)
	}
	token, _ := os.ReadFile(arca["token_file"])
	bearer := strings.TrimSuffix(string(token), "\n")
	site.Lock(func() {
		d := site.Devices[remote.CredentialHash(bearer)]
		if d == nil || d.Account != accA || d.Slug != "arca-test" {
			t.Fatalf("token file bearer is not the exchanged device: %+v", d)
		}
		want := map[string]any{"auto_open": "projects", "home_set": false, "os": osName(), "label": deviceLabel(runtime.GOOS, h.e.opt.Hostname)}
		for k, v := range want {
			if d.Prefs[k] != v {
				t.Fatalf("prefs %v, want %v", d.Prefs, want)
			}
		}
		if len(d.Prefs) != 4 {
			t.Fatalf("prefs carry more than §7 fields: %v", d.Prefs)
		}
	})
	if got, _ := h.vault.Get(deviceKey(accA, "lumen")); got == "" {
		t.Fatal("lumen bearer not in vault")
	}
	views := h.e.Companies()
	if len(views) != 2 || !views[0].Enrolled || !views[1].Enrolled {
		t.Fatalf("views %+v", views)
	}
	for _, view := range views {
		if view.Slug == "lumen" && view.Name != "Personal" {
			t.Fatalf("personal hub display name = %q", view.Name)
		}
	}

	// State file holds no secrets.
	state, _ := os.ReadFile(filepath.Join(h.root, "mm", "state.json"))
	for _, k := range []string{refreshKey(accA, site.URL), deviceKey(accA, "lumen")} {
		secret, _ := h.vault.Get(k)
		if secret == "" || strings.Contains(string(state), secret) {
			t.Fatalf("secret %s missing from vault or present in state", k)
		}
	}
}

func TestRefreshRotatesAndNeverReuses(t *testing.T) {
	site := newSite(t)
	site.AccessTTL = 25 // under the 30 s margin: a refresh on every sync, and no token expires on a slow machine
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	first, _ := h.vault.Get(refreshKey(accA, site.URL))
	for range 3 {
		if err := h.e.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	last, _ := h.vault.Get(refreshKey(accA, site.URL))
	if first == last || last == "" {
		t.Fatal("refresh token was not rotated")
	}
	site.Lock(func() {
		if site.Reused != 0 {
			t.Fatalf("a spent refresh token was reused %d times", site.Reused)
		}
	})
}

// A login whose confirmation timed out while waiting for the engine lock must
// not switch accounts afterwards (review 2026-12-05).
func TestTimedOutLoginDoesNotCommitLate(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	site.Members[accB] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	ep, _ := h.e.at(site.URL)
	ep.oidc.ConfirmTimeout = 200 * time.Millisecond
	h.as = accB
	h.e.op.Lock()
	_, done, err := h.e.StartLogin(context.Background(), "", true)
	if err != nil {
		h.e.op.Unlock()
		t.Fatal(err)
	}
	err = <-done
	h.e.op.Unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("login err = %v, want deadline exceeded", err)
	}
	time.Sleep(300 * time.Millisecond) // let the abandoned confirmation run
	if st := h.e.Status(); st.Account == nil || st.Account.ID != accA {
		t.Fatalf("account switched after a failed login: %+v", st.Account)
	}
	if _, err := h.vault.Get(refreshKey(accB, site.URL)); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("late login wrote a refresh token: %v", err)
	}
}

// A committed sign-in is not reported as failed because the first sync hit a
// transient site error; the sync loop retries.
func TestLoginSucceedsWhenFirstSyncIsTransient(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	site.CompaniesStatus = http.StatusServiceUnavailable
	h := newHarness(t, site, accA)
	h.login()
	if st := h.e.Status(); !st.SignedIn || st.Account == nil || st.Account.ID != accA {
		t.Fatalf("not signed in: %+v", st)
	}
}

func TestRejectedRefreshSignsOut(t *testing.T) {
	site := newSite(t)
	site.AccessTTL = 25
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	if err := h.vault.Set(refreshKey(accA, site.URL), "spent-or-unknown"); err != nil {
		t.Fatal(err)
	}
	err := h.e.Sync(context.Background())
	if !errors.Is(err, ErrSignedOut) {
		t.Fatalf("sync error %v", err)
	}
	if h.e.Status().SignedIn {
		t.Fatal("still signed in after the site rejected the refresh")
	}
	if _, err := h.vault.Get(refreshKey(accA, site.URL)); !errors.Is(err, vault.ErrNotFound) {
		t.Fatal("rejected refresh token kept")
	}
	// Alignment §13: a sign-out decided by sync never self-revokes devices nor
	// removes the Agent files; only mm logout / mm switch do.
	if h.companyFile(accA, "lumen") == nil {
		t.Fatal("company file removed by a sync sign-out")
	}
	var revokes []string
	site.Lock(func() { revokes = append(revokes, site.Revokes...) })
	if len(revokes) != 0 {
		t.Fatalf("sync sign-out self-revoked %v", revokes)
	}
	// Later syncs stay quiet until mm login.
	if err := h.e.Sync(context.Background()); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("second sync: %v", err)
	}
	site.Lock(func() { revokes = append(revokes[:0], site.Revokes...) })
	if len(revokes) != 0 {
		t.Fatalf("second sync self-revoked %v", revokes)
	}
}

// After the Mac sleeps, a cached access token can be expired on the site while
// mm still believes it valid. A 401 from the site must trigger one refresh and
// a retry, never a sign-out (2026-12-05: wake from sleep signed Gabriel out).
func TestStaleAccessAfterWakeRefreshes(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	site.Lock(func() { site.ExpireAllAccess() })
	if err := h.e.Sync(context.Background()); err != nil {
		t.Fatalf("sync after the site expired the access token: %v", err)
	}
	if !h.e.Status().SignedIn || h.companyFile(accA, "lumen") == nil {
		t.Fatal("signed out by a stale access token")
	}
	var revokes []string
	site.Lock(func() { revokes = append(revokes, site.Revokes...) })
	if len(revokes) != 0 {
		t.Fatalf("self-revoked %v", revokes)
	}
	h.e.mu.Lock()
	exp := h.e.access[refreshKey(accA, site.URL)].ExpiresAt
	h.e.mu.Unlock()
	if strings.Contains(exp.String(), "m=") {
		t.Fatalf("access expiry keeps a monotonic reading (stops during sleep): %v", exp)
	}
}

// A refresh that fails for a reason other than a rejected grant (proxy 5xx,
// timeout, network) is not a sign-out: the refresh token is kept and no device
// is revoked. On 2026-12-04 a short network outage signed Gabriel out of every
// company and revoked all his devices.
func TestTransientRefreshFailureKeepsSession(t *testing.T) {
	for _, status := range []int{502, 503, 500} {
		site := newSite(t)
		site.AccessTTL = 25
		site.Members[accA] = []string{"lumen"}
		h := newHarness(t, site, accA)
		h.login()
		before, _ := h.vault.Get(refreshKey(accA, site.URL))
		site.Lock(func() { site.TokenStatus = status })
		err := h.e.Sync(context.Background())
		if err == nil || errors.Is(err, ErrSignedOut) {
			t.Fatalf("status %d: sync error %v, want a transient error", status, err)
		}
		if h.active() == `{"signed_out":true}` || h.companyFile(accA, "lumen") == nil {
			t.Fatalf("status %d: signed out by a transient failure: %s", status, h.active())
		}
		if got, _ := h.vault.Get(refreshKey(accA, site.URL)); got != before {
			t.Fatalf("status %d: refresh token not restored", status)
		}
		site.Lock(func() { site.TokenStatus = 0 })
		if err := h.e.Sync(context.Background()); err != nil {
			t.Fatalf("status %d: sync after recovery: %v", status, err)
		}
	}
}

func TestRemovalDeletesFilesAndRevokes(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test", "lumen"}
	h := newHarness(t, site, accA)
	h.login()
	site.Lock(func() { site.Members[accA] = []string{"lumen"} })
	if err := h.e.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.companyFile(accA, "arca-test") != nil {
		t.Fatal("removed company file kept")
	}
	if _, err := os.Stat(filepath.Join(h.root, "accounts", accA, "companies", "arca-test.token")); !os.IsNotExist(err) {
		t.Fatal("removed company token kept")
	}
	if h.companyFile(accA, "lumen") == nil {
		t.Fatal("remaining company lost")
	}
	site.Lock(func() {
		if strings.Join(site.Revokes, ",") != "arca-test" {
			t.Fatalf("revokes %v", site.Revokes)
		}
	})
	if st := h.e.Status(); st.PendingRevocations != 0 || st.Companies != 1 {
		t.Fatalf("status %+v", st)
	}
	// Last company gone: the Agent runs personal.
	site.Lock(func() { site.Members[accA] = nil })
	if err := h.e.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.active() != `{"personal":true}` {
		t.Fatalf("active.json = %s", h.active())
	}
}

func TestLogoutKeepsRevocationPendingWithoutHubRoute(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	site.SelfRevokeMissing = true
	h := newHarness(t, site, accA)
	h.login()
	if err := h.e.Logout(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if h.active() != `{"signed_out":true}` || h.companyFile(accA, "lumen") != nil {
		t.Fatal("logout left Agent files")
	}
	st := h.e.Status()
	if st.SignedIn || st.PendingRevocations != 1 {
		t.Fatalf("status %+v", st)
	}
	if _, err := h.vault.Get(refreshKey(accA, site.URL)); !errors.Is(err, vault.ErrNotFound) {
		t.Fatal("refresh token kept after logout")
	}
	// Once the hub gains the route the pending bearer is revoked.
	site.Lock(func() { site.SelfRevokeMissing = false })
	h.e.mu.Lock()
	h.e.st.Pending[0].Next = time.Time{}
	h.e.mu.Unlock()
	h.e.revokePending(context.Background())
	if st := h.e.Status(); st.PendingRevocations != 0 {
		t.Fatalf("still pending: %+v", st)
	}
	if keys := h.vault.Keys(); len(keys) != 0 {
		t.Fatalf("vault keeps %v", keys)
	}
}

// A 401 from self-revoke is final only when the bearer is refused elsewhere
// too: an unknown bearer (device gone from the hub) is not kept pending.
func TestLogoutDropsRevocationForUnknownBearer(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	site.Lock(func() { clear(site.Devices) })
	if err := h.e.Logout(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if st := h.e.Status(); st.PendingRevocations != 0 {
		t.Fatalf("unknown bearer kept pending: %+v", st)
	}
	if keys := h.vault.Keys(); len(keys) != 0 {
		t.Fatalf("vault keeps %v", keys)
	}
}

func TestPersonasAreIsolated(t *testing.T) {
	const accB = "acc_bbbbbbbbbbbbbbbbbbbb"
	site := newSite(t)
	site.Members[accA] = []string{"lumen", "arca-test"}
	site.Members[accB] = []string{"lumen"}
	a, b := newHarness(t, site, accA), newHarness(t, site, accB)
	a.login()
	b.login()
	if a.companyFile(accA, "lumen") == nil || b.companyFile(accB, "lumen") == nil {
		t.Fatal("persona files missing")
	}
	if b.companyFile(accA, "lumen") != nil || a.companyFile(accB, "lumen") != nil {
		t.Fatal("persona files leaked across roots")
	}
	if err := b.e.Logout(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if a.companyFile(accA, "lumen") == nil || a.active() != `{"account":"`+accA+`"}` {
		t.Fatal("logout of one persona touched the other")
	}
}

func TestMapProjectAndGate(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen", "arca-test"}
	h := newHarness(t, site, accA)
	h.login()
	dir := t.TempDir()
	canonical, err := h.e.MapProject(accA, "lumen", "site", dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.MapProject(accA, "arca-test", "web", dir); err == nil {
		t.Fatal("folder of another company accepted")
	}
	if _, err := h.e.MapProject(accA, "lumen", "../x", dir); err == nil {
		t.Fatal("bad project id accepted")
	}
	if _, err := h.e.MapProject(accA, "lumen", "x", "relative/path"); err == nil {
		t.Fatal("relative folder accepted")
	}
	if _, err := h.e.MapProject(accA, "lumen", "x", "//server/share"); err == nil {
		t.Fatal("network folder accepted")
	}
	cases := []struct{ target, cwd, code string }{
		{"project:site", canonical, ""},
		{"project:other", "", "project_not_mapped"},
		{"home", "", "home_not_set"},
	}
	for _, c := range cases {
		cwd, code := h.e.InboxFolder(accA, "lumen", c.target)
		if cwd != c.cwd || code != c.code {
			t.Fatalf("%s: got %q %q", c.target, cwd, code)
		}
	}
	base := t.TempDir()
	if _, err := h.e.SetPrefs(context.Background(), accA, "lumen", PrefsChange{BaseFolder: &base}); err != nil {
		t.Fatal(err)
	}
	if _, code := h.e.InboxFolder(accA, "lumen", "home"); code != "auto_open_off" {
		t.Fatalf("home with auto_open=projects: %q", code)
	}
	all := "all"
	if _, err := h.e.SetPrefs(context.Background(), accA, "lumen", PrefsChange{AutoOpen: &all}); err != nil {
		t.Fatal(err)
	}
	if cwd, code := h.e.InboxFolder(accA, "lumen", "home"); code != "" || cwd == "" {
		t.Fatalf("home with all: %q %q", cwd, code)
	}
	site.Lock(func() {
		for _, d := range site.Devices {
			if d.Slug == "lumen" && (d.Prefs["home_set"] != true || d.Prefs["auto_open"] != "all") {
				t.Fatalf("prefs not pushed: %v", d.Prefs)
			}
			raw, _ := json.Marshal(d.Prefs)
			if strings.Contains(string(raw), filepath.Base(base)) || strings.Contains(string(raw), filepath.Base(dir)) {
				t.Fatal("a local path reached the hub")
			}
		}
	})
	off := "off"
	_, _ = h.e.SetPrefs(context.Background(), accA, "lumen", PrefsChange{AutoOpen: &off})
	if _, code := h.e.InboxFolder(accA, "lumen", "project:site"); code != "auto_open_off" {
		t.Fatalf("off: %q", code)
	}
	// A folder that disappeared is rejected, not resolved elsewhere.
	projects := "projects"
	_, _ = h.e.SetPrefs(context.Background(), accA, "lumen", PrefsChange{AutoOpen: &projects})
	_ = os.Remove(canonical)
	if _, code := h.e.InboxFolder(accA, "lumen", "project:site"); code != "path_rejected" {
		t.Fatalf("missing folder: %q", code)
	}
}

func TestParseInboxArgsIsStrict(t *testing.T) {
	good := `{"v":2,"harness":"pi","target":"project:site","title":"Megamind: x","inbox_item":"abc"}`
	if _, ok := ParseInboxArgs(json.RawMessage(good)); !ok {
		t.Fatal("valid args refused")
	}
	for _, bad := range []string{
		`{"v":2,"harness":"pi","target":"project:site","title":"t","inbox_item":"abc","cwd":"/tmp"}`,
		`{"v":2,"harness":"pi","target":"project:site","title":"t","inbox_item":"abc","prompt":"x"}`,
		`{"v":1,"harness":"pi","target":"project:site","title":"t","inbox_item":"abc"}`,
		`{"v":2,"harness":"claude","target":"project:site","title":"t","inbox_item":"abc"}`,
		`{"v":2,"harness":"pi","target":"project:../x","title":"t","inbox_item":"abc"}`,
		`{"v":2,"harness":"pi","target":"home","title":"t","inbox_item":""}`,
	} {
		if _, ok := ParseInboxArgs(json.RawMessage(bad)); ok {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func inboxArgs(target string) map[string]any {
	return map[string]any{"v": 2, "harness": "pi", "target": target, "title": "Megamind: review", "inbox_item": "item1"}
}

func runDaemon(t *testing.T, h *harness) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.e.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func commandResult(site *fake.Server, c *fake.Command) map[string]any {
	var r map[string]any
	site.Lock(func() { r = c.Result })
	return r
}

func TestInboxOpenLaunchesHeadlessWithoutApp(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	dir := t.TempDir()
	folder, err := h.e.MapProject(accA, "lumen", "site", dir)
	if err != nil {
		t.Fatal(err)
	}
	runDaemon(t, h)
	eventually(t, "SSE connected", func() bool { return h.e.Status().Streams["lumen"] == "sse" })
	eventually(t, "desktop hello", func() bool {
		seen := false
		site.Lock(func() {
			for _, d := range site.Devices {
				seen = seen || len(d.Hellos) > 0
			}
		})
		return seen
	})
	site.Lock(func() {
		for _, d := range site.Devices {
			if len(d.Hellos) == 0 || d.Hellos[0]["harness"] != "desktop" {
				t.Fatalf("no desktop hello: %v", d.Hellos)
			}
			if f, _ := d.Hellos[0]["features"].([]any); len(f) != 6 || f[0] != "inbox_open_v2" || f[1] != OpenProjectFeature || f[2] != OpenWorktreeFeature || f[3] != OpenOriginFeature || f[4] != SessionResultsFeature || f[5] != TeamsFeature {
				t.Fatalf("hello features %v", d.Hellos[0]["features"])
			}
			// Project ids only: the folder stays on this computer.
			if m, _ := d.Hellos[0]["mapped_projects"].([]any); len(m) != 1 || m[0] != "site" {
				t.Fatalf("hello mapped_projects %v", d.Hellos[0]["mapped_projects"])
			}
		}
	})
	cmd, err := site.Queue(accA, "lumen", inboxArgs("project:site"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "command result", func() bool { return commandResult(site, cmd) != nil })
	res := commandResult(site, cmd)
	if res["ok"] != true || res["terminal_handle"] != "headless:test" {
		t.Fatalf("result %v", res)
	}
	l := h.launch.all()
	if len(l) != 1 || l[0].Cwd != folder || l[0].CommandID != cmd.ID || !strings.HasSuffix(l[0].ConfigPath, filepath.Join(accA, "companies", "lumen.json")) {
		t.Fatalf("launch %+v", l)
	}
	unmapped, _ := site.Queue(accA, "lumen", inboxArgs("project:other"))
	eventually(t, "unmapped result", func() bool { return commandResult(site, unmapped) != nil })
	if r := commandResult(site, unmapped); r["ok"] != false || r["error_code"] != "project_not_mapped" {
		t.Fatalf("unmapped result %v", r)
	}
}

func TestInboxOpenGoesToAppSubscriber(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	if _, err := h.e.MapProject(accA, "lumen", "site", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	app := h.e.Bus.Subscribe(HandleInboxOpen)
	defer h.e.Bus.Unsubscribe(app)
	runDaemon(t, h)
	eventually(t, "SSE connected", func() bool { return h.e.Status().Streams["lumen"] == "sse" })
	cmd, _ := site.Queue(accA, "lumen", inboxArgs("project:site"))
	var ev InboxOpenEvent
	deadline := time.After(5 * time.Second)
	for ev.ID == "" {
		select {
		case m := <-app.C:
			if m.Kind == "inbox_open" {
				_ = json.Unmarshal(m.Data, &ev)
			}
		case <-deadline:
			t.Fatal("no inbox_open event")
		}
	}
	if ev.ID != cmd.ID || ev.Env["MEGAMIND_SPAWN_COMMAND"] != cmd.ID || ev.Company != "lumen" || ev.Cwd == "" || ev.Env["MEGAMIND_COMPANY"] != "lumen" || ev.Env["MEGAMIND_ACCOUNT"] != accA || ev.Env["MEGAMIND_CONFIG"] != ev.ConfigPath {
		t.Fatalf("event %+v", ev)
	}
	if err := h.e.AppResult(ev.ID, remote.Result{OK: true, Terminal: "pane-7"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "command result", func() bool { return commandResult(site, cmd) != nil })
	if r := commandResult(site, cmd); r["ok"] != true || r["terminal_handle"] != "pane-7" {
		t.Fatalf("result %v", r)
	}
	if len(h.launch.all()) != 0 {
		t.Fatal("launched headless although the App handled it")
	}
}

func TestHubRefusalRemovesFilesAtOnce(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen", "arca-test"}
	h := newHarness(t, site, accA)
	h.login()
	runDaemon(t, h)
	eventually(t, "SSE connected", func() bool { return h.e.Status().Streams["arca-test"] == "sse" })
	// The hub removes the member before the site listing changes.
	site.Lock(func() { site.Members[accA] = []string{"lumen"} })
	site.CloseStreams()
	eventually(t, "arca files removed", func() bool { return h.companyFile(accA, "arca-test") == nil })
	if h.companyFile(accA, "lumen") == nil {
		t.Fatal("other company lost")
	}
}

func TestRotateReplacesBearer(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	before, _ := h.vault.Get(deviceKey(accA, "lumen"))
	if err := h.e.Rotate(context.Background(), "lumen"); err != nil {
		t.Fatal(err)
	}
	after, _ := h.vault.Get(deviceKey(accA, "lumen"))
	token, _ := os.ReadFile(h.companyFile(accA, "lumen")["token_file"])
	if after == before || string(token) != after+"\n" {
		t.Fatal("rotation did not replace the bearer everywhere")
	}
}

// A failed company sync names the company, route, status, hub code and flag.
func TestLoginSyncReportsCausePerCompany(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test", "lumen"}
	site.PrefsDisabled = map[string]bool{"arca-test": true}
	h := newHarness(t, site, accA)
	page := make(chan string, 1)
	h.e.opt.Browser = func(u string) error {
		go func() {
			st, body, err := site.AuthorizePage(accA, u)
			if err != nil || st != http.StatusOK {
				t.Errorf("browser page %d %v", st, err)
			}
			page <- body
		}()
		return nil
	}
	_, done, err := h.e.StartLogin(context.Background(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	err = <-done
	var inc *SyncIncompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("login with a hub lacking device prefs: err = %v, want a sync-incomplete warning", err)
	}
	if st := h.e.Status(); !st.SignedIn || st.Login.State != "done" || st.Login.Warning == "" {
		t.Fatalf("partial sync must sign in with a warning: %+v", st.Login)
	}
	if body := <-page; !strings.Contains(body, "Você entrou no Megamind") {
		t.Fatalf("browser page for a partial sync: %q", body)
	}
	want := "arca-test: device prefs: Megamind request failed: PUT /api/local-arca/me/device-prefs (501 feature_disabled, hub flag MEGAMIND_DEVICE_PREFS is off)"
	if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "lumen") {
		t.Fatalf("sync error = %q, want it to contain %q and not lumen", err, want)
	}
	for _, c := range h.e.Companies() {
		if (c.Slug == "arca-test") != (c.SyncError != "") || c.Slug == "arca-test" && !strings.Contains(want, c.SyncError) {
			t.Fatalf("company view %s sync_error = %q", c.Slug, c.SyncError)
		}
	}
}

// mm knows no server by itself, released or not.
func TestNoDefaultServer(t *testing.T) {
	defer func(c string) { ReleaseChannel = c }(ReleaseChannel)
	for _, ReleaseChannel = range []string{"", "testing", "production"} {
		layout := paths.New(t.TempDir())
		e, err := New(Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), Hostname: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.StartLogin(context.Background(), "", false); !errors.Is(err, ErrNoSite) || !strings.Contains(err.Error(), "mm login <server address>") || e.Status().Site != "" {
			t.Fatalf("%q build without a server: %v, site %q", ReleaseChannel, err, e.Status().Site)
		}
		e.opt.Site = "https://configured.example"
		if got := e.loginAddress(); got != "https://configured.example" {
			t.Fatalf("configured server: %q", got)
		}
	}
}

// The server a person signed in to is in mm's state. A later start needs no
// address, and another configured one does not take the account away. Naming
// another one adds it: TestSecondServerJoinsTheAccount.
// e2e/directory/upgrade.sh does this with the state a real mm 0.5.0 wrote.
func TestSignedInStaysOnItsServer(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	layout := paths.New(h.root)
	for _, configured := range []string{"", "https://other.example"} {
		e, err := New(Options{Layout: layout, Vault: h.vault, HTTP: site.Client(), Site: configured, Hostname: "test-host", Logf: t.Logf})
		if err != nil {
			t.Fatal(err)
		}
		if st := e.Status(); st.Site != site.URL || !st.SignedIn {
			t.Fatalf("configured %q: %+v", configured, st)
		}
		if _, err := e.accessToken(context.Background(), accA, site.URL); err != nil {
			t.Fatalf("configured %q: %v", configured, err)
		}
		if got := e.loginAddress(); got != site.URL {
			t.Fatalf("configured %q: mm login without an address goes to %s", configured, got)
		}
	}
}
