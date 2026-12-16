package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// fakeSite is the Megamind site (control) side of the account link.
type fakeSite struct {
	mu       sync.Mutex
	nonce    string
	commands []map[string]any
	refreshs int
}

func (s *fakeSite) serve(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case r.URL.Path == "/authorize":
			q := r.URL.Query()
			if q.Get("client_id") != accountClient || q.Get("code_challenge_method") != "S256" {
				http.Error(w, "bad", 400)
				return
			}
			s.nonce = q.Get("nonce")
			http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {"site-code"}, "state": {q.Get("state")}}.Encode(), 303)
		case r.URL.Path == "/token":
			_ = r.ParseForm()
			claims, _ := json.Marshal(map[string]string{"sub": "acct-gabriel", "email": "gabriel@example.com", "nonce": s.nonce, "aud": accountClient})
			idToken := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
			if r.PostForm.Get("grant_type") == "refresh_token" {
				s.refreshs++
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "site-access", "refresh_token": "site-refresh", "expires_in": 900, "id_token": idToken})
		case r.URL.Path == "/api/me/personal" && r.Header.Get("Authorization") == "Bearer site-access":
			json.NewEncoder(w).Encode(map[string]any{"devices": []any{map[string]any{"device": "mac", "online": true}}, "sessions": []any{map[string]any{"session_id": "s1", "cwd": "/Users/g/Projects/agent"}}})
		case r.URL.Path == "/api/me/personal/commands" && r.Header.Get("Authorization") == "Bearer site-access":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			s.commands = append(s.commands, in)
			if in["kind"] == "spaces" {
				json.NewEncoder(w).Encode(map[string]any{"id": "c", "state": "done", "result": map[string]any{"spaces": []any{map[string]any{"id": "s9", "name": "Go Live", "visibility": "only_me"}}}})
				return
			}
			if in["kind"] == "space" {
				json.NewEncoder(w).Encode(map[string]any{"id": "c", "state": "failed", "error": "no_desktop"})
				return
			}
			if in["kind"] == "stop" {
				json.NewEncoder(w).Encode(map[string]any{"id": "c", "state": "failed", "error": "not_closable"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": "c", "state": "done", "result": map[string]any{"text": "conversa"}})
		default:
			w.WriteHeader(401)
			w.Write([]byte(`{"error":"invalid_token"}`))
		}
	}
}

func TestAccountLinkPersonalTools(t *testing.T) {
	arca := makeHub(t, "arca")
	cfgJSON, _ := json.Marshal([]company{arca.company})
	site := &fakeSite{}
	siteSrv := httptest.NewServer(site.serve(t))
	t.Cleanup(siteSrv.Close)
	const mount = "/megamind"
	var ingress http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ingress.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	host := "https://" + srv.Listener.Addr().String()
	base := host + mount
	arca.callback = base + "/oauth/hub-callback"
	t.Setenv("BROKER_PUBLIC_URL", base)
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32)))
	t.Setenv("BROKER_COMPANIES_JSON", string(cfgJSON))
	t.Setenv("BROKER_SITE_ISSUER", siteSrv.URL)
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.db.Close() })
	ingress = http.StripPrefix(mount, b.handler())
	srv.StartTLS()
	browser := srv.Client()
	browser.Jar, _ = cookiejar.New(nil)
	browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	get := func(target string) httpExchange { return do(t, browser, "GET", target, "", "", "") }
	post := func(target string, q url.Values) httpExchange { return form(t, browser, base+target, q, host) }
	reg := jsonAs[registered](t, do(t, browser, "POST", base+"/oauth/register", "application/json", "", `{"client_name":"Claude Duet","redirect_uris":["`+claude+`"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"]}`).expect(t, 201).body)
	auth := url.Values{"client_id": {reg.ID}, "redirect_uri": {claude}, "resource": {base + "/mcp"}, "state": {"s"}, "code_challenge": {pkce}, "code_challenge_method": {"S256"}, "response_type": {"code"}}
	page := get(getLocation(t, get(base+"/oauth/authorize?"+auth.Encode()))).expect(t, 200)
	if !bytes.Contains(page.body, []byte("Conta Megamind")) {
		t.Fatal("the consent page does not offer the account link")
	}
	field := func(name string) string {
		m := regexp.MustCompile(`name="` + name + `" value="([^" ]+)"`).FindSubmatch(page.body)
		if m == nil {
			t.Fatalf("missing %s", name)
		}
		return string(m[1])
	}
	action := url.Values{"flow": {field("flow")}, "csrf": {field("csrf")}, "company": {accountLinkID}}
	siteAuth := getLocation(t, post("/oauth/companies", action))
	if !strings.HasPrefix(siteAuth, siteSrv.URL+"/authorize?") {
		t.Fatalf("unexpected: %s", siteAuth)
	}
	// The hub callback refuses an account state.
	back := getLocation(t, do(t, &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, "GET", siteAuth, "", "", "").expect(t, 303))
	if !strings.HasPrefix(back, base+accountCallback+"?") {
		t.Fatalf("unexpected callback: %s", back)
	}
	get(strings.Replace(back, accountCallback, "/oauth/hub-callback", 1)).expect(t, 400)
	linked := getLocation(t, get(back))
	if !strings.Contains(string(get(linked).expect(t, 200).body), "gabriel@example.com") {
		t.Fatal("account identity missing on the page")
	}
	// Only the account is linked: confirm is allowed.
	action.Del("company")
	action.Set("action", "confirm")
	target, _ := url.Parse(getLocation(t, post("/oauth/companies", action)))
	code := url.Values{"grant_type": {"authorization_code"}, "code": {target.Query().Get("code")}, "client_id": {reg.ID}, "redirect_uri": {claude}, "resource": {base + "/mcp"}, "code_verifier": {verifier}}
	tok := jsonAs[tokens](t, post("/oauth/token", code).expect(t, 200).body)
	mcp := func(body string) []byte {
		return do(t, browser, "POST", base+"/mcp", "application/json", tok.Access, body).expect(t, 200).body
	}
	list := mcp(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	for _, name := range []string{"pessoal_sessoes", "pessoal_ler", "pessoal_enviar", "pessoal_abrir", "pessoal_fechar", "pessoal_spaces", "pessoal_space_criar", "pessoal_space_renomear", "pessoal_space_apagar", "pessoal_space_visibilidade"} {
		if !bytes.Contains(list, []byte(`"`+name+`"`)) {
			t.Fatalf("%s missing: %s", name, list)
		}
	}
	if out := mcp(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"pessoal_sessoes","arguments":{}}}`); !bytes.Contains(out, []byte("Projects/agent")) {
		t.Fatalf("sessoes: %s", out)
	}
	if out := mcp(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"pessoal_ler","arguments":{"session_id":"s1"}}}`); !bytes.Contains(out, []byte("conversa")) {
		t.Fatalf("ler: %s", out)
	}
	if out := mcp(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"pessoal_fechar","arguments":{"session_id":"s1"}}}`); !bytes.Contains(out, []byte(`"isError":true`)) || !bytes.Contains(out, []byte("Megamind")) {
		t.Fatalf("fechar: %s", out)
	}
	if out := mcp(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"pessoal_enviar","arguments":{"session_id":"s1","text":"oi","extra":1}}}`); !bytes.Contains(out, []byte("inválidos")) {
		t.Fatalf("unknown args accepted: %s", out)
	}
	// The owner's Desktop spaces: listed per online computer; operations go
	// to the computer as "space" commands.
	if out := mcp(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"pessoal_spaces","arguments":{}}}`); !bytes.Contains(out, []byte("Go Live")) || !bytes.Contains(out, []byte(`"device":"mac"`)) {
		t.Fatalf("spaces: %s", out)
	}
	if out := mcp(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"pessoal_space_renomear","arguments":{"space":"s9","name":"Ao vivo"}}}`); !bytes.Contains(out, []byte("Desktop")) || !bytes.Contains(out, []byte(`"isError":true`)) {
		t.Fatalf("renomear: %s", out)
	}
	if out := mcp(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"pessoal_space_visibilidade","arguments":{"space":"s9","visibilidade":"todos"}}}`); !bytes.Contains(out, []byte("inválidos")) {
		t.Fatalf("visibilidade inválida aceita: %s", out)
	}
	site.mu.Lock()
	defer site.mu.Unlock()
	if len(site.commands) != 4 || site.commands[2]["kind"] != "spaces" || site.commands[2]["device"] != "mac" || site.commands[3]["kind"] != "space" ||
		site.commands[3]["args"].(map[string]any)["op"] != "rename" || site.commands[3]["args"].(map[string]any)["name"] != "Ao vivo" {
		t.Fatalf("space commands: %v", site.commands)
	}
	if site.commands[0]["kind"] != "read" || site.commands[1]["kind"] != "stop" {
		t.Fatalf("commands: %v", site.commands)
	}
}
