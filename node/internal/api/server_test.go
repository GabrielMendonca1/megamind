package api

import (
	"bufio"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/fake"
	"megamind/node/internal/paths"
	"megamind/node/internal/vault"
)

const acc = "acc_aaaaaaaaaaaaaaaaaaaa"

func start(t *testing.T) (*Client, *engine.Engine, *fake.Server, paths.Layout) {
	t.Helper()
	return startWith(t, nil)
}

func startWith(t *testing.T, stop func()) (*Client, *engine.Engine, *fake.Server, paths.Layout) {
	t.Helper()
	return startWithOptions(t, stop, nil)
}

func startWithOptions(t *testing.T, stop func(), configure func(*engine.Options)) (*Client, *engine.Engine, *fake.Server, paths.Layout) {
	t.Helper()
	site := fake.New()
	t.Cleanup(site.Close)
	site.Names["lumen"] = "Lumen"
	site.Members[acc] = []string{"lumen"}
	layout := paths.New(filepath.Join(t.TempDir(), ".config", "megamind"))
	opt := engine.Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), HTTP: site.Client(), Site: site.URL, Logf: t.Logf,
		Browser: func(u string) error { go func() { _ = site.Authorize(acc, u) }(); return nil }}
	if configure != nil {
		configure(&opt)
	}
	e, err := engine.New(opt)
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return serve(t, &Server{E: e, Layout: layout, Context: ctx, Stop: stop}), e, site, layout
}

func TestAPIFileIsPrivate(t *testing.T) {
	_, _, _, layout := start(t)
	if runtime.GOOS == "windows" {
		t.Skip("ACLs, not modes")
	}
	info, err := os.Stat(layout.APIFile())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("api.json %v %v", info.Mode(), err)
	}
}

func TestGuardRefusesUnauthenticated(t *testing.T) {
	c, _, _, _ := start(t)
	try := func(mutate func(*http.Request)) int {
		req := request(t, c, t.Context(), "GET", "/v1/status", nil)
		mutate(req)
		res, _ := fetch(t, c, req)
		return res.StatusCode
	}
	if s := try(func(*http.Request) {}); s != 200 {
		t.Fatalf("valid request: %d", s)
	}
	if s := try(func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong") }); s != 401 {
		t.Fatalf("wrong token: %d", s)
	}
	if s := try(func(r *http.Request) { r.Header.Del("Authorization") }); s != 401 {
		t.Fatalf("no token: %d", s)
	}
	if s := try(func(r *http.Request) { r.Host = "evil.example" }); s != 403 {
		t.Fatalf("rebinding host: %d", s)
	}
	if s := try(func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }); s != 403 {
		t.Fatalf("browser origin: %d", s)
	}
}

func TestLoginCompaniesMapConsentAndEvents(t *testing.T) {
	c, e, site, _ := start(t)
	ctx := context.Background()
	// Subscribe as the App before signing in.
	events := subscribe(t, c, ctx, "?handle=inbox_open")
	if !events.Scan() || events.Text() != "event: status" {
		t.Fatalf("first frame %q", events.Text())
	}
	if e.Status().AppSubscribers != 1 {
		t.Fatal("App subscriber not counted")
	}
	var started map[string]string
	must(t, c.Do(ctx, http.MethodPost, "/v1/account/login", map[string]any{"open_browser": true}, &started))
	if !strings.HasPrefix(started["authorize_url"], site.URL+"/authorize?") {
		t.Fatalf("authorize url %q", started["authorize_url"])
	}
	signedIn(t, c, acc)
	var companies []engine.CompanyView
	if err := c.Do(ctx, http.MethodGet, "/v1/companies", nil, &companies); err != nil || len(companies) != 1 || !companies[0].Enrolled {
		t.Fatalf("companies %+v %v", companies, err)
	}
	dir := t.TempDir()
	var mapped map[string]string
	if err := c.DoForAccount(ctx, acc, http.MethodPut, "/v1/companies/lumen/projects/site/folder", map[string]string{"folder": dir}, &mapped); err != nil || mapped["folder"] == "" {
		t.Fatalf("map %v %v", mapped, err)
	}
	if err := c.DoForAccount(ctx, acc, http.MethodPut, "/v1/companies/lumen/projects/site/folder", map[string]string{"folder": "relative"}, nil); err == nil {
		t.Fatal("relative folder accepted")
	}
	if err := c.Do(ctx, http.MethodPost, "/v1/inbox-open/unknown/result", map[string]any{"ok": true}, nil); err == nil {
		t.Fatal("result for unknown command accepted")
	}
	// The stream carried account/companies frames.
	seen := map[string]bool{}
	for len(seen) < 2 && events.Scan() {
		if kind, ok := strings.CutPrefix(events.Text(), "event: "); ok && (kind == "account" || kind == "companies") {
			seen[kind] = true
		}
	}
	if !seen["account"] || !seen["companies"] {
		t.Fatalf("events seen %v", seen)
	}
	var out engine.StatusView
	if err := c.Do(ctx, http.MethodPost, "/v1/account/logout", nil, &out); err != nil || out.SignedIn {
		t.Fatalf("logout %+v %v", out, err)
	}
}

func TestAccountsHandlesAndShutdown(t *testing.T) {
	stopped := make(chan struct{})
	c, e, _, layout := startWith(t, func() { close(stopped) })
	ctx := context.Background()
	var accounts []engine.AccountView
	if err := c.Do(ctx, http.MethodGet, "/v1/accounts", nil, &accounts); err != nil || accounts == nil || len(accounts) != 0 {
		t.Fatalf("accounts %v %v", accounts, err)
	}
	var apiErr *Error
	err := c.Do(ctx, http.MethodPost, "/v1/account/switch", map[string]string{"account": acc}, nil)
	if !errors.As(err, &apiErr) || apiErr.Status != 404 || apiErr.Code != "unknown_account" {
		t.Fatalf("switch to unknown account: %v", err)
	}
	stream := func(query string) *http.Response {
		resp, err := http.DefaultClient.Do(request(t, c, ctx, "GET", "/v1/events"+query, nil))
		must(t, err)
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	if r := stream("?handle=Bad!"); r.StatusCode != 400 {
		t.Fatalf("invalid handle: %d", r.StatusCode)
	}
	if r := stream("?handle=inbox_open,operator"); r.StatusCode != 200 {
		t.Fatalf("handle list: %d", r.StatusCode)
	}
	eventually(t, "the handles", func() bool { return e.Bus.HandlersFor("open") == 1 && e.Bus.HandlersFor("inbox_open") == 1 })
	var out map[string]bool
	if err := c.Do(ctx, http.MethodPost, "/v1/shutdown", nil, &out); err != nil || !out["stopping"] {
		t.Fatalf("shutdown %v %v", out, err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not stop the daemon")
	}
	if _, err := os.Stat(layout.APIFile()); !os.IsNotExist(err) {
		t.Fatalf("api.json after shutdown: %v", err)
	}
}

func TestShutdownNeedsAToken(t *testing.T) {
	c, _, _, layout := start(t)
	req, _ := http.NewRequest(http.MethodPost, c.Endpoint.URL+"/v1/shutdown", nil)
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated shutdown: %d", resp.StatusCode)
	}
	var apiErr *Error
	if err := c.Do(context.Background(), http.MethodPost, "/v1/shutdown", nil, nil); !errors.As(err, &apiErr) || apiErr.Status != 409 {
		t.Fatalf("shutdown without a daemon stop: %v", err)
	}
	if _, err := os.Stat(layout.APIFile()); err != nil {
		t.Fatalf("api.json removed: %v", err)
	}
}

type gatedLoginVault struct {
	vault.Vault
	entered chan struct{}
	release chan struct{}
	fail    bool
}

func (v *gatedLoginVault) Set(key, value string) error {
	if strings.HasPrefix(key, "refresh.") {
		close(v.entered)
		<-v.release
		if v.fail {
			return errors.New("fixture vault write failed")
		}
	}
	return v.Vault.Set(key, value)
}

func TestLoginCallbackWaitsForEngineAndDuplicateGetsPending(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "commits"
		if fail {
			name = "vault rejects"
		}
		t.Run(name, func(t *testing.T) {
			gate := &gatedLoginVault{entered: make(chan struct{}), release: make(chan struct{}), fail: fail}
			release := sync.OnceFunc(func() { close(gate.release) })
			defer release()
			c, _, site, _ := startWithOptions(t, nil, func(opt *engine.Options) { gate.Vault = opt.Vault; opt.Vault = gate })
			var login struct {
				URL string `json:"authorize_url"`
			}
			sessionCall(t, c, "POST", "/v1/account/login", map[string]bool{"open_browser": false}, &login)
			req, _ := http.NewRequest("GET", login.URL, nil)
			req.Header.Set("X-Fake-Account", acc)
			resp, err := site.Client().Do(req)
			must(t, err)
			resp.Body.Close()
			callback := resp.Header.Get("Location")
			if callback == "" {
				t.Fatal("missing callback redirect")
			}
			type page struct {
				status int
				body   string
				err    error
			}
			get := func() page {
				httpClient := http.Client{Timeout: 3 * time.Second}
				response, err := httpClient.Get(callback)
				if err != nil {
					return page{err: err}
				}
				defer response.Body.Close()
				raw, err := io.ReadAll(response.Body)
				return page{response.StatusCode, string(raw), err}
			}
			first := make(chan page, 1)
			go func() { first <- get() }()
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("engine did not reach vault persistence")
			}
			select {
			case p := <-first:
				t.Fatalf("first callback returned before login finished: status=%d err=%v", p.status, p.err)
			default:
			}
			duplicate := get()
			if duplicate.err != nil || duplicate.status != http.StatusOK || !strings.Contains(duplicate.body, "Quase lá") {
				t.Fatalf("duplicate did not get pending: status=%d err=%v", duplicate.status, duplicate.err)
			}
			release()
			p := <-first
			wantStatus, wantText := 200, "Você entrou no Megamind"
			if fail {
				wantStatus, wantText = 400, "Não foi possível entrar"
			}
			if p.err != nil || p.status != wantStatus || !strings.Contains(p.body, wantText) {
				t.Fatalf("first callback: status=%d err=%v; want %d %q", p.status, p.err, wantStatus, wantText)
			}
		})
	}
}

func TestStatusHasAutostart(t *testing.T) {
	var calls atomic.Int32
	want := engine.AutostartView{Kind: "launchagent", Name: "fixture", Program: "/fixture/mm"}
	c, _, _, _ := startWithOptions(t, nil, func(opt *engine.Options) {
		opt.ReadAutostart = func() engine.AutostartView { calls.Add(1); return want }
	})
	for range 2 {
		var status engine.StatusView
		must(t, c.Do(t.Context(), "GET", "/v1/status", nil, &status))
		if status.Autostart != want {
			t.Fatalf("autostart: %+v", status.Autostart)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("read autostart %d times", calls.Load())
	}
}

// must ends the test on an error.
func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// onHub answers the proxied requests of every company.
func onHub(hub *fake.Server, handle http.HandlerFunc) {
	hub.Lock(func() { hub.ProxyHandler = handle })
}

// fetch sends r and reads the whole answer.
func fetch(t *testing.T, c *Client, r *http.Request) (*http.Response, []byte) {
	t.Helper()
	res, err := c.HTTP.Do(r)
	must(t, err)
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res, body
}

// request is a call with the daemon's token, for what Client.Do hides.
func request(t *testing.T, c *Client, ctx context.Context, method, path string, body io.Reader) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, method, c.Endpoint.URL+path, body)
	must(t, err)
	r.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	return r
}

// subscribe opens the event stream until the test or ctx ends.
func subscribe(t *testing.T, c *Client, ctx context.Context, query string) *bufio.Scanner {
	t.Helper()
	res, err := http.DefaultClient.Do(request(t, c, ctx, "GET", "/v1/events"+query, nil))
	must(t, err)
	t.Cleanup(func() { res.Body.Close() })
	return bufio.NewScanner(res.Body)
}

// runEngine runs the daemon loop until the test ends.
func runEngine(t *testing.T, e *engine.Engine) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

// eventually waits for done, long enough for slow Windows runners (CI 47660710065).
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still waiting for: " + what)
		}
	}
}

// signedIn waits for the sign-in of account to finish.
func signedIn(t *testing.T, c *Client, account string) {
	t.Helper()
	eventually(t, "sign-in", func() bool {
		var st engine.StatusView
		sessionCall(t, c, "GET", "/v1/status", nil, &st)
		if st.Login.State == "failed" {
			t.Fatalf("login: %+v", st.Login)
		}
		return st.Login.State == "done" && st.SignedIn && st.Account.ID == account
	})
}

// signInOther signs a second person in, in a browser of their own.
func signInOther(t *testing.T, c *Client, hub *fake.Server, account string) {
	t.Helper()
	var login struct {
		URL string `json:"authorize_url"`
	}
	sessionCall(t, c, "POST", "/v1/account/login", map[string]bool{"open_browser": false}, &login)
	must(t, hub.Authorize(account, login.URL))
	signedIn(t, c, account)
}

// restart starts a second daemon on the state of the first, which is no longer
// used.
func restart(t *testing.T, layout paths.Layout, birth func(context.Context, int) (time.Time, error)) *Client {
	t.Helper()
	e, err := engine.New(engine.Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), SessionProcessBirth: birth})
	must(t, err)
	return serve(t, &Server{E: e, Layout: layout})
}

func serve(t *testing.T, srv *Server) *Client {
	t.Helper()
	_, err := srv.Listen()
	must(t, err)
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	})
	c, err := Dial(srv.Layout)
	must(t, err)
	return c
}
