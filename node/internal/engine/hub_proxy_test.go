package engine

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"megamind/node/internal/mcp"
	"megamind/node/internal/vault"
)

// gateVault holds the first Get of an armed key after it has read the stored
// value, so the caller continues with the value it read before release. Set
// fails for failSet.
type gateVault struct {
	vault.Vault
	mu      sync.Mutex
	key     string
	failSet string
	failGet string
	entered chan struct{}
	release chan struct{}
}

func (g *gateVault) arm(key string) (entered, release chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.key, g.entered, g.release = key, make(chan struct{}), make(chan struct{})
	return g.entered, g.release
}

func (g *gateVault) Get(key string) (string, error) {
	g.mu.Lock()
	var entered, release chan struct{}
	if g.key != "" && key == g.key {
		entered, release, g.key = g.entered, g.release, ""
	}
	fail := key == g.failGet
	g.mu.Unlock()
	if fail {
		return "", errors.New("keychain locked")
	}
	v, err := g.Vault.Get(key)
	if entered != nil {
		close(entered)
		<-release
	}
	return v, err
}

func (g *gateVault) Set(key, value string) error {
	g.mu.Lock()
	fail := key == g.failSet || g.failSet == "*"
	g.mu.Unlock()
	if fail {
		return errors.New("keychain locked")
	}
	return g.Vault.Set(key, value)
}

// holdTransport holds the first request matching an armed predicate until
// release, or until its context ends; it reports that context's error.
type holdTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	match   func(*http.Request) bool
	entered chan struct{}
	release chan struct{}
	ended   chan error
}

func (h *holdTransport) arm(match func(*http.Request) bool) (entered, release chan struct{}, ended chan error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.match, h.entered, h.release, h.ended = match, make(chan struct{}), make(chan struct{}), make(chan error, 1)
	return h.entered, h.release, h.ended
}

func (h *holdTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	var entered, release chan struct{}
	var ended chan error
	if h.match != nil && h.match(r) {
		entered, release, ended, h.match = h.entered, h.release, h.ended, nil
	}
	h.mu.Unlock()
	if entered != nil {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			ended <- r.Context().Err()
			return nil, r.Context().Err()
		}
	}
	return h.base.RoundTrip(r)
}

func proxyHarness(t *testing.T) (*harness, *gateVault, *holdTransport) {
	t.Helper()
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	gate := &gateVault{Vault: h.vault}
	opt := h.e.opt
	opt.Vault = gate
	client := *opt.HTTP
	hold := &holdTransport{base: client.Transport}
	client.Transport = hold
	opt.HTTP = &client
	var err error
	if h.e, err = New(opt); err != nil {
		t.Fatal(err)
	}
	h.login()
	return h, gate, hold
}

type bindingEnd struct {
	name string
	run  func(*harness) error
}

var bindingEnds = []bindingEnd{
	{"site sign-out", func(h *harness) error { h.e.serverSignedOut(accA, h.site.URL, errors.New("test")); return nil }},
	{"site sign-out and login", func(h *harness) error {
		h.e.serverSignedOut(accA, h.site.URL, errors.New("test"))
		h.login()
		return nil
	}},
	{"device removal", func(h *harness) error {
		h.e.op.Lock()
		defer h.e.op.Unlock()
		h.e.dropDevice(accA, "lumen", true)
		return nil
	}},
	{"rotation", func(h *harness) error { return h.e.Rotate(context.Background(), "lumen") }},
	{"logout", func(h *harness) error { return h.e.Logout(context.Background(), "") }},
}

// Both hub proxy requests and MCP hub calls acquire a lease.
var leaseOpeners = []struct {
	name string
	open func(*Engine) (*HubProxy, error)
}{
	{"proxy", func(e *Engine) (*HubProxy, error) { return e.OpenHubProxy(context.Background(), accA, "lumen") }},
	{"mcp", func(e *Engine) (*HubProxy, error) {
		return e.mcpLease(context.Background(), "lumen", "tools/list", nil)
	}},
}

// leaseValid reports whether a lease that survived the transition still
// matches the current binding: signed in, same live device, current bearer.
func leaseValid(h *harness, p *HubProxy) bool {
	h.e.mu.Lock()
	a := h.e.st.Accounts[accA]
	live := h.e.st.Active == accA && a != nil && a.SignedIn && a.Devices["lumen"] == p.dev
	h.e.mu.Unlock()
	current, err := h.vault.Get(deviceKey(accA, "lumen"))
	return live && err == nil && current == p.bearer
}

// A lease opened after the leases were cancelled but before the transition
// finished must not outlive the transition with the old binding.
func TestHubProxyOpenedDuringCancellationEnds(t *testing.T) {
	for _, opener := range leaseOpeners {
		for _, end := range bindingEnds {
			t.Run(opener.name+"/"+end.name, func(t *testing.T) {
				h, _, _ := proxyHarness(t)
				var leases []*HubProxy
				h.e.proxies.stopped = func(account, slug string) {
					if p, err := opener.open(h.e); err == nil {
						leases = append(leases, p)
					}
				}
				if err := end.run(h); err != nil {
					t.Fatal(err)
				}
				for _, p := range leases {
					if p.Context().Err() == nil && !leaseValid(h, p) {
						t.Fatal("lease opened during the transition survived it with the old binding")
					}
				}
			})
		}
	}
}

// A lease whose bearer was read before the transition and that registers
// after it must be refused.
func TestHubProxyOpenAcrossTransitionRefused(t *testing.T) {
	for _, opener := range leaseOpeners {
		for _, end := range bindingEnds {
			t.Run(opener.name+"/"+end.name, func(t *testing.T) {
				h, gate, _ := proxyHarness(t)
				entered, release := gate.arm(deviceKey(accA, "lumen"))
				type result struct {
					p   *HubProxy
					err error
				}
				done := make(chan result, 1)
				go func() {
					p, err := opener.open(h.e)
					done <- result{p, err}
				}()
				<-entered
				if err := end.run(h); err != nil {
					t.Fatal(err)
				}
				close(release)
				r := <-done
				if r.err == nil && r.p.Context().Err() == nil {
					t.Fatal("lease registered with a binding that ended while it was opening")
				}
			})
		}
	}
}

// When the hub rotated the bearer but the new one cannot be stored, the
// stored bearer is stale and no credential is granted from it.
func TestRotationStoreFailureGrantsNoStaleBearer(t *testing.T) {
	h, gate, _ := proxyHarness(t)
	old, err := h.vault.Get(deviceKey(accA, "lumen"))
	if err != nil {
		t.Fatal(err)
	}
	gate.mu.Lock()
	gate.failSet = deviceKey(accA, "lumen")
	gate.mu.Unlock()
	if err := h.e.Rotate(context.Background(), "lumen"); err == nil {
		t.Fatal("rotation reported success without storing the bearer")
	}
	if p, err := h.e.OpenHubProxy(context.Background(), accA, "lumen"); err == nil {
		t.Fatalf("proxy lease granted after failed rotation store (stale=%v)", p.bearer == old)
	}
	if _, err := h.e.mcpLease(context.Background(), "lumen", "tools/list", nil); err == nil {
		t.Fatal("MCP lease granted after failed rotation store")
	}
	if cred, err := h.e.byeDevice(context.Background(), "lumen"); err == nil {
		t.Fatalf("device credential granted after failed rotation store (stale=%v)", cred.bearer == old)
	}
}

// A reconcile that read a bearer before removal or rotation must not install
// a runner with it afterwards.
func TestRunnerReconcileAcrossTransition(t *testing.T) {
	for _, end := range []bindingEnd{bindingEnds[2], bindingEnds[3]} {
		t.Run(end.name, func(t *testing.T) {
			h, gate, _ := proxyHarness(t)
			t.Cleanup(func() {
				h.e.runners.stopAll()
				h.e.bg.Wait()
			})
			h.e.runners.mu.Lock()
			h.e.runners.enabled = true
			h.e.runners.mu.Unlock()
			entered, release := gate.arm(deviceKey(accA, "lumen"))
			done := make(chan struct{})
			go func() {
				defer close(done)
				h.e.runners.reconcile()
			}()
			<-entered
			if err := end.run(h); err != nil {
				t.Fatal(err)
			}
			close(release)
			<-done
			current, err := h.vault.Get(deviceKey(accA, "lumen"))
			h.e.runners.mu.Lock()
			r := h.e.runners.active["lumen"]
			h.e.runners.mu.Unlock()
			if r != nil && (err != nil || r.bearer != current) {
				t.Fatal("runner installed with a bearer read before the transition")
			}
		})
	}
}

// The company snapshot of a lease, an MCP call and a device credential is
// copied under mu, while sync rewrites it.
func TestHubProxyCompanySnapshotUnderLock(t *testing.T) {
	h, _, _ := proxyHarness(t)
	h.e.mu.Lock()
	dev := h.e.st.Accounts[accA].Devices["lumen"]
	c := dev.Company
	h.e.mu.Unlock()
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			h.e.mu.Lock()
			dev.Company = c
			h.e.mu.Unlock()
		}
	})
	for range 100 {
		if p, err := h.e.OpenHubProxy(context.Background(), accA, "lumen"); err == nil {
			_ = p.Company.MCPURL
			p.Close()
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel() // the calls read the company and then fail without network
	for range 100 {
		_, _ = h.e.MCPHub(cancelled, "lumen", "tools/list", nil)
		_, _ = h.e.projects(cancelled, "lumen", false)
	}
	close(stop)
	writer.Wait()
}

// startRunner enables the inbox runners and returns the one for lumen.
func startRunner(t *testing.T, h *harness) *runner {
	t.Helper()
	t.Cleanup(func() {
		h.e.runners.stopAll()
		h.e.bg.Wait()
	})
	h.e.runners.mu.Lock()
	h.e.runners.enabled = true
	h.e.runners.mu.Unlock()
	h.e.runners.reconcile()
	h.e.runners.mu.Lock()
	defer h.e.runners.mu.Unlock()
	r := h.e.runners.active["lumen"]
	if r == nil {
		t.Fatal("no runner started")
	}
	return r
}

func runnerActive(h *harness, r *runner) bool {
	h.e.runners.mu.Lock()
	defer h.e.runners.mu.Unlock()
	return h.e.runners.active[r.slug] == r
}

// A rotation stops the runner of the old bearer even when writing the Agent
// files afterwards fails.
func TestRotationStopsRunnerBeforeFileWrite(t *testing.T) {
	h, _, _ := proxyHarness(t)
	old := startRunner(t, h)
	// Without reconciliation only the transition itself can stop the runner.
	h.e.runners.mu.Lock()
	h.e.runners.enabled = false
	h.e.runners.mu.Unlock()
	token := h.e.files.TokenPath(accA, "lumen")
	if err := os.Remove(token); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(token, "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Rotate(context.Background(), "lumen"); err == nil {
		t.Fatal("rotation reported success without writing the Agent files")
	}
	if runnerActive(h, old) {
		t.Fatal("runner with the replaced bearer still active")
	}
}

// A sync that finds the bearer missing stops the device's runner when it
// retires the device, not at the end of the sync.
func TestMissingBearerStopsRunnerAtRemoval(t *testing.T) {
	h, _, _ := proxyHarness(t)
	old := startRunner(t, h)
	if err := h.vault.Delete(deviceKey(accA, "lumen")); err != nil {
		t.Fatal(err)
	}
	stopped := false
	h.e.proxies.stopped = func(account, slug string) {
		if slug == "lumen" {
			stopped = true
			if runnerActive(h, old) {
				t.Error("runner still active when the device was retired")
			}
		}
	}
	_ = h.e.Sync(context.Background())
	if !stopped {
		t.Fatal("sync did not retire the device")
	}
}

// When nothing can be stored, the rotated bearer is revoked at once instead
// of being lost.
func TestRotationStoreFailureRevokesNewBearer(t *testing.T) {
	h, gate, _ := proxyHarness(t)
	gate.mu.Lock()
	gate.failSet = "*"
	gate.mu.Unlock()
	if err := h.e.Rotate(context.Background(), "lumen"); err == nil {
		t.Fatal("rotation reported success without storing the bearer")
	}
	revoked := false
	h.site.Lock(func() {
		for _, d := range h.site.Devices {
			revoked = revoked || (d.Slug == "lumen" && d.Revoked)
		}
	})
	if !revoked {
		t.Fatal("the rotated bearer was neither stored nor revoked")
	}
}

// openMappedSession opens a local session bound to lumen.
func openMappedSession(t *testing.T, h *harness) string {
	t.Helper()
	h.site.Lock(func() { h.site.Projects["lumen"] = []map[string]any{{"id": "site"}} })
	cwd := t.TempDir()
	if _, err := h.e.MapProject(accA, "lumen", "site", cwd); err != nil {
		t.Fatal(err)
	}
	id := mcp.NewUUID()
	if _, err := h.e.OpenSession(context.Background(), SessionOpen{ID: id, Harness: "pi", Cwd: cwd, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	return id
}

func withBearer(t *testing.T, h *harness) func(*http.Request) bool {
	t.Helper()
	bearer, err := h.vault.Get(deviceKey(accA, "lumen"))
	if err != nil {
		t.Fatal(err)
	}
	return func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer "+bearer }
}

// A context_delta hub call in flight ends when the site session ends.
func TestContextDeltaInFlightEndsAtSignOut(t *testing.T) {
	h, _, hold := proxyHarness(t)
	id := openMappedSession(t, h)
	entered, _, ended := hold.arm(withBearer(t, h))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = h.e.SessionDelta(context.Background(), id, "")
	}()
	<-entered
	h.e.serverSignedOut(accA, h.site.URL, errors.New("test"))
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Fatalf("hub call ended with %v, not by the sign-out", err)
	}
	<-done
}

// Once logout has ended the account's bindings, context_delta sends nothing
// to the hub.
func TestContextDeltaDuringLogoutReachesNoHub(t *testing.T) {
	h, _, hold := proxyHarness(t)
	id := openMappedSession(t, h)
	device := withBearer(t, h)
	var during atomic.Bool
	var calls atomic.Int32
	hold.arm(func(r *http.Request) bool {
		if during.Load() && device(r) {
			calls.Add(1)
		}
		return false
	})
	during.Store(true)
	_, _, _ = h.e.SessionDelta(context.Background(), id, "")
	during.Store(false)
	if calls.Swap(0) == 0 {
		t.Fatal("fixture: context_delta reached no hub while signed in")
	}
	ran := false
	h.e.proxies.stopped = func(account, slug string) {
		if slug == "" && !ran {
			ran = true
			during.Store(true)
			_, _, _ = h.e.SessionDelta(context.Background(), id, "")
			during.Store(false)
		}
	}
	if err := h.e.Logout(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("logout did not end the account's bindings")
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("%d hub calls with the device bearer during logout", n)
	}
}

// A failed rotation store retires the device before the self-revoke request,
// so while it runs no lease of the old binding is live or granted.
func TestRotationStoreFailureRetiresBeforeRevoke(t *testing.T) {
	h, gate, hold := proxyHarness(t)
	lease, err := h.e.OpenHubProxy(context.Background(), accA, "lumen")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	gate.mu.Lock()
	gate.failSet = deviceKey(accA, "lumen")
	gate.mu.Unlock()
	entered, release, _ := hold.arm(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/devices/self/revoke") })
	done := make(chan error, 1)
	go func() { done <- h.e.Rotate(context.Background(), "lumen") }()
	<-entered
	live := lease.Context().Err() == nil
	_, openErr := h.e.OpenHubProxy(context.Background(), accA, "lumen")
	close(release)
	if err := <-done; err == nil {
		t.Fatal("rotation reported success without storing the bearer")
	}
	if live || openErr == nil {
		t.Fatalf("during self-revoke: old lease live=%v, new lease granted=%v", live, openErr == nil)
	}
}

// A restart while the self-revoke of a failed rotation store runs keeps the
// device retired: the new daemon grants nothing from the stale bearer until
// sync enrolls a new device.
func TestRotationStoreFailureRetirementSurvivesRestart(t *testing.T) {
	h, gate, hold := proxyHarness(t)
	old, err := h.vault.Get(deviceKey(accA, "lumen"))
	if err != nil {
		t.Fatal(err)
	}
	gate.mu.Lock()
	gate.failSet = deviceKey(accA, "lumen")
	gate.mu.Unlock()
	entered, release, _ := hold.arm(func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/devices/self/revoke") })
	done := make(chan error, 1)
	go func() { done <- h.e.Rotate(context.Background(), "lumen") }()
	<-entered

	// The daemon restarts here: a new engine over the same state and vault.
	restarted, err := New(h.e.opt)
	if err != nil {
		t.Fatal(err)
	}
	p, openErr := restarted.OpenHubProxy(context.Background(), accA, "lumen")
	_, mcpErr := restarted.mcpLease(context.Background(), "lumen", "tools/list", nil)
	_, byeErr := restarted.byeDevice(context.Background(), "lumen")
	rotateErr := restarted.Rotate(context.Background(), "lumen")
	close(release)
	if err := <-done; err == nil {
		t.Fatal("rotation reported success without storing the bearer")
	}
	if openErr == nil {
		t.Fatalf("proxy lease granted after restart (stale=%v)", p.bearer == old)
	}
	if mcpErr == nil || byeErr == nil {
		t.Fatalf("credential granted after restart: mcp=%v bye=%v", mcpErr, byeErr)
	}
	if rotateErr == nil {
		t.Fatal("retired device rotated after restart")
	}

	// Sync finishes the removal and enrolls a new device, which is live.
	gate.mu.Lock()
	gate.failSet = ""
	gate.mu.Unlock()
	if err := restarted.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	lease, err := restarted.OpenHubProxy(context.Background(), accA, "lumen")
	if err != nil {
		t.Fatalf("no lease after re-enrollment: %v", err)
	}
	defer lease.Close()
	if lease.bearer == old {
		t.Fatal("lease granted with the stale bearer after re-enrollment")
	}
	st, err := loadState(h.e.opt.Layout.StateFile())
	if err != nil {
		t.Fatal(err)
	}
	if d := st.Accounts[accA].Devices["lumen"]; d == nil || d.Retired {
		t.Fatalf("saved device after re-enrollment: %+v", d)
	}
}

// A vault failure while reading the device bearer is reported as such, not
// as a company that is not connected, and without the backend detail.
func TestProjectsReportsVaultFailure(t *testing.T) {
	h, gate, _ := proxyHarness(t)
	gate.mu.Lock()
	gate.failGet = deviceKey(accA, "lumen")
	gate.mu.Unlock()
	_, err := h.e.Projects(context.Background(), "lumen")
	if !errors.Is(err, ErrVaultUnavailable) || strings.Contains(err.Error(), "not connected") || strings.Contains(err.Error(), "keychain") {
		t.Fatalf("vault failure reported as %v", err)
	}
	gate.mu.Lock()
	gate.failGet = ""
	gate.mu.Unlock()
	if _, err := h.e.Projects(context.Background(), "nope"); err == nil || !strings.Contains(err.Error(), "is not connected") {
		t.Fatalf("unknown company reported as %v", err)
	}
	if err := h.vault.Delete(deviceKey(accA, "lumen")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Projects(context.Background(), "lumen"); err == nil || !strings.Contains(err.Error(), "is not connected") {
		t.Fatalf("missing bearer reported as %v", err)
	}
}
