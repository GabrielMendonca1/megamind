package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPersonalMetadata(t *testing.T) {
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example/megamind")
	t.Setenv("BROKER_PERSONAL_PUBLIC_URL", "https://broker.example/pessoal")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(c)
	if err != nil {
		t.Fatal(err)
	}
	defer b.db.Close()
	h := b.handler()
	for path, want := range map[string]map[string]string{
		"/.well-known/oauth-protected-resource/pessoal/mcp": {"resource": "https://broker.example/pessoal/mcp"},
		"/.well-known/openid-configuration/pessoal":         {"issuer": "https://broker.example/pessoal"},
		"/.well-known/oauth-authorization-server/pessoal":   {"issuer": "https://broker.example/pessoal", "token_endpoint": "https://broker.example/pessoal/oauth/token"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Megamind-Route", "pessoal")
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		got := jsonAs[map[string]any](t, w.Body.Bytes())
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("%s %s: %v", path, k, got[k])
			}
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/pessoal/mcp", nil)
	req.Header.Set("X-Megamind-Route", "pessoal")
	h.ServeHTTP(w, req)
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != `Bearer resource_metadata="https://broker.example/.well-known/oauth-protected-resource/pessoal/mcp"` {
		t.Fatalf("401 pessoal: %d %v", w.Code, w.Header())
	}
	for _, tag := range []string{"megamind", ""} {
		req := httptest.NewRequest("POST", "/pessoal/mcp", nil)
		if tag != "" {
			req.Header.Set("X-Megamind-Route", tag)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 404 {
			t.Fatalf("rota pessoal alcançada com tag %q: %d", tag, rec.Code)
		}
	}

	t.Setenv("BROKER_PERSONAL_PUBLIC_URL", "")
	disabled, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	disabled.db = t.TempDir() + "/disabled.sqlite"
	onlyMain, err := newBroker(disabled)
	if err != nil {
		t.Fatal(err)
	}
	defer onlyMain.db.Close()
	w = httptest.NewRecorder()
	onlyMain.handler().ServeHTTP(w, httptest.NewRequest("POST", "/pessoal/mcp", nil))
	if w.Code != 404 {
		t.Fatalf("Pessoal ativo sem configuração: %d", w.Code)
	}

}

func TestPersonalOAuthAudienceAndOwner(t *testing.T) {
	hub := makeHub(t, "omni")
	var handler http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	defer srv.Close()
	origin := "https://" + srv.Listener.Addr().String()
	base := origin + "/pessoal"
	hub.callback = base + "/oauth/hub-callback"
	data, _ := json.Marshal([]company{hub.company})
	t.Setenv("BROKER_PUBLIC_URL", origin+"/megamind")
	t.Setenv("BROKER_PERSONAL_PUBLIC_URL", base)
	t.Setenv("BROKER_COMPANIES_JSON", string(data))
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	// Only the ownership claim is needed for this browser-flow test. Separate
	// SSH tests exercise tool discovery and calls with real fake transports.
	cfg.remote.mac = &macConfig{Owners: []string{"omni:omni-owner"}}
	b, err := newBroker(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.db.Close()
	h := b.handler()
	ingress := http.NewServeMux()
	tag := func(name string, next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("X-Megamind-Route", name)
			next.ServeHTTP(w, r)
		})
	}
	ingress.Handle("/megamind/", tag("megamind", http.StripPrefix("/megamind", h)))
	ingress.Handle("/pessoal/", tag("pessoal", h))
	ingress.Handle("/", h)
	handler = ingress
	srv.StartTLS()
	browser := srv.Client()
	browser.Jar, _ = cookiejar.New(nil)
	browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	register := func(base string) string {
		x := do(t, browser, "POST", base+"/oauth/register", "application/json", "", `{"redirect_uris":["`+claude+`"],"grant_types":["authorization_code","refresh_token"]}`).expect(t, 201)
		return jsonAs[registered](t, x.body).ID
	}
	personalClient := register(base)
	mainClient := register(origin + "/megamind")
	authorize := func(client string) string {
		params := url.Values{"client_id": {client}, "redirect_uri": {claude}, "response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {pkce}, "state": {"personal-state"}, "resource": {base + "/mcp"}}
		return base + "/oauth/authorize?" + params.Encode()
	}
	get := func(target string) httpExchange { return do(t, browser, "GET", target, "", "", "") }
	get(authorize(mainClient)).expect(t, 400)
	get(origin+"/megamind/pessoal/oauth/authorize").expect(t, 404)
	get(origin+"/megamind/.well-known/openid-configuration/pessoal").expect(t, 404)
	for range maxHubCalls {
		b.hubCalls <- struct{}{}
	}

	login := func(owner, unavailable string) *url.URL {
		hub.mu.Lock()
		hub.ownerOverride = owner
		hub.mu.Unlock()
		auth := getLocation(t, get(authorize(personalClient)))
		if !strings.HasPrefix(auth, hub.Issuer+"/discovered/authorize?") {
			t.Fatalf("login não foi direto ao hub: %s", auth)
		}
		callback := getLocation(t, get(auth))
		// The state cannot be consumed on the other connector's callback.
		get(strings.Replace(callback, "/pessoal/oauth/", "/megamind/oauth/", 1)).expect(t, 400)
		get(strings.Replace(callback, "/pessoal/oauth/", "/megamind/pessoal/oauth/", 1)).expect(t, 404)
		hub.mu.Lock()
		hub.tokenUnavailable = unavailable == "token"
		hub.offline = unavailable == "hello"
		hub.mu.Unlock()
		var dest string
		if unavailable == "pool" {
			ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, "GET", callback, nil)
			for _, cookie := range browser.Jar.Cookies(req.URL) {
				req.AddCookie(cookie)
			}
			rec := httptest.NewRecorder()
			for range cap(b.oauthCalls[1]) {
				b.oauthCalls[1] <- struct{}{}
			}
			handler.ServeHTTP(rec, req)
			for range cap(b.oauthCalls[1]) {
				<-b.oauthCalls[1]
			}
			if rec.Code != 303 {
				t.Fatalf("callback com pool saturado: %d", rec.Code)
			}
			dest = rec.Header().Get("Location")
		} else {
			dest = getLocation(t, get(callback))
		}

		hub.mu.Lock()
		hub.tokenUnavailable = false
		hub.offline = false
		hub.mu.Unlock()
		get(callback).expect(t, 400)
		parsed, err := url.Parse(dest)
		if err != nil || parsed.Host != "claude.ai" || parsed.Query().Get("state") != "personal-state" {
			t.Fatalf("callback inválido: %s", dest)
		}
		return parsed
	}
	denied := login("another-owner", "").Query()
	if denied.Get("error") != "access_denied" || denied.Has("code") {
		t.Fatalf("não-dono: %v", denied)
	}
	for _, failure := range []string{"token", "hello", "pool"} {
		blocked := login("", failure).Query()
		if blocked.Get("error") != "temporarily_unavailable" || blocked.Has("code") {
			t.Fatalf("hub indisponível (%s): %v", failure, blocked)
		}
	}

	var count int
	if err = b.db.QueryRow(`SELECT COUNT(*) FROM grants`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("grant criado para não-dono: %d %v", count, err)
	}
	for range cap(b.oauthCalls[0]) {
		b.oauthCalls[0] <- struct{}{}
	}
	for range cap(b.refreshCalls[0]) {
		b.refreshCalls[0] <- struct{}{}
	}
	approved := login("", "").Query()
	code := approved.Get("code")
	if code == "" || approved.Has("error") {
		t.Fatalf("dono rejeitado: %v", approved)
	}
	redeem := url.Values{"grant_type": {"authorization_code"}, "client_id": {personalClient}, "redirect_uri": {claude}, "code": {code}, "code_verifier": {verifier}}
	form(t, browser, origin+"/megamind/oauth/token", redeem, origin).expect(t, 400)
	tok := jsonAs[tokens](t, form(t, browser, base+"/oauth/token", redeem, origin).expect(t, 200).body)
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {personalClient}, "refresh_token": {tok.Refresh}}
	form(t, browser, origin+"/megamind/oauth/token", refresh, origin).expect(t, 400)
	form(t, browser, base+"/oauth/token", refresh, origin).expect(t, 200)
	// Keep Megamind's pools full and saturate Pessoal's login pool too. Live
	// hello must refresh the actual newly linked account using Pessoal's refresh pool.
	for range cap(b.oauthCalls[1]) {
		b.oauthCalls[1] <- struct{}{}
	}
	hub.mu.Lock()
	hub.expired = true
	attempts := hub.refreshAttempts
	hub.mu.Unlock()
	listing := do(t, browser, "POST", base+"/mcp", "application/json", tok.Access, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`).expect(t, 200)
	hub.mu.Lock()
	refreshed := hub.refreshAttempts == attempts+1 && !hub.expired
	hub.mu.Unlock()
	if !refreshed || !strings.Contains(string(listing.body), `"name":"mac_exec"`) {
		t.Fatalf("hello pessoal não renovou vínculo: %s", listing.body)
	}
	for range cap(b.oauthCalls[1]) {
		<-b.oauthCalls[1]
	}
	for range cap(b.oauthCalls[0]) {
		<-b.oauthCalls[0]
	}
	for range cap(b.refreshCalls[0]) {
		<-b.refreshCalls[0]
	}

	for range maxHubCalls {
		<-b.hubCalls
	}
	hub.mu.Lock()
	hub.access = "fixture-token"
	hub.mu.Unlock()
	megamind := seedRemoteGrant(t, b, hub.company, "")
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for _, tc := range []struct {
		path, token string
		want        int
	}{{"/pessoal/mcp", tok.Access, 200}, {"/megamind/mcp", tok.Access, 401}, {"/pessoal/mcp", megamind, 401}, {"/megamind/mcp", megamind, 200}} {
		do(t, browser, "POST", origin+tc.path, "application/json", tc.token, ping).expect(t, tc.want)
	}
	init := do(t, browser, "POST", base+"/mcp", "application/json", tok.Access, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`).expect(t, 200)
	result := jsonAs[struct {
		Result struct{ ServerInfo struct{ Name, Title string } }
	}](t, init.body)
	if result.Result.ServerInfo.Name != "Pessoal (Mac + WhatsApp)" || result.Result.ServerInfo.Title != result.Result.ServerInfo.Name {
		t.Fatalf("serverInfo: %s", init.body)
	}
}
