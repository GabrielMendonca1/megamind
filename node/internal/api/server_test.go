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
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srv := &Server{E: e, Layout: layout, Context: ctx, Stop: stop}
	if _, err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() {
		cancel()
		sctx, c := context.WithTimeout(context.Background(), time.Second)
		defer c()
		srv.Shutdown(sctx)
	})
	c, err := Dial(layout)
	if err != nil {
		t.Fatal(err)
	}
	return c, e, site, layout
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
		req, _ := http.NewRequest(http.MethodGet, c.Endpoint.URL+"/v1/status", nil)
		req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
		mutate(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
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
	req, _ := http.NewRequest(http.MethodGet, c.Endpoint.URL+"/v1/events?handle=inbox_open", nil)
	req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	events := bufio.NewScanner(resp.Body)
	if !events.Scan() || events.Text() != "event: status" {
		t.Fatalf("first frame %q", events.Text())
	}
	if e.Status().AppSubscribers != 1 {
		t.Fatal("App subscriber not counted")
	}
	var started map[string]string
	if err := c.Do(ctx, http.MethodPost, "/v1/account/login", map[string]any{"open_browser": true}, &started); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(started["authorize_url"], site.URL+"/authorize?") {
		t.Fatalf("authorize url %q", started["authorize_url"])
	}
	deadline := time.Now().Add(15 * time.Second) // slow Windows runners (CI 47660710065)
	for {
		var st engine.StatusView
		if err := c.Do(ctx, http.MethodGet, "/v1/status", nil, &st); err != nil {
			t.Fatal(err)
		}
		if st.Login.State == "done" && st.SignedIn {
			break
		}
		if st.Login.State == "failed" || time.Now().After(deadline) {
			t.Fatalf("login %+v", st.Login)
		}
		time.Sleep(20 * time.Millisecond)
	}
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
	var consent map[string]string
	if err := c.Do(ctx, http.MethodGet, "/v1/companies/lumen/owner-consent?origin="+site.URL, nil, &consent); err != nil || consent["url"] != site.URL+"/static/owner-consent" {
		t.Fatalf("consent %v %v", consent, err)
	}
	if err := c.Do(ctx, http.MethodGet, "/v1/companies/lumen/owner-consent?origin=https://evil.example", nil, nil); err == nil {
		t.Fatal("foreign origin accepted")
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
		req, _ := http.NewRequest(http.MethodGet, c.Endpoint.URL+"/v1/events"+query, nil)
		req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	if r := stream("?handle=Bad!"); r.StatusCode != 400 {
		t.Fatalf("invalid handle: %d", r.StatusCode)
	}
	if r := stream("?handle=inbox_open,operator"); r.StatusCode != 200 {
		t.Fatalf("handle list: %d", r.StatusCode)
	}
	for start := time.Now(); e.Bus.HandlersFor("open") != 1 || e.Bus.HandlersFor("inbox_open") != 1; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("handle list not registered")
		}
	}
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
	if err != nil {
		t.Fatal(err)
	}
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
			if err != nil {
				t.Fatal(err)
			}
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
		if err := c.Do(t.Context(), "GET", "/v1/status", nil, &status); err != nil {
			t.Fatal(err)
		}
		if status.Autostart != want {
			t.Fatalf("autostart: %+v", status.Autostart)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("read autostart %d times", calls.Load())
	}
}
