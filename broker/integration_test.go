package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const claude = "https://claude.ai/api/mcp/auth_callback"
const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
const pkce = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"

type fakeHub struct {
	company
	callback, ownerOverride                         string
	tokenUnavailable                                bool
	mu                                              sync.Mutex
	client, code, access, refresh, challenge        string
	scope                                           string
	rotations, toolCalls, catalogs, refreshAttempts int
	expired, revoked                                bool
	offline, oversized                              bool
	readBarrier                                     chan<- struct{}
	readReady                                       <-chan struct{}
	toolErrorText                                   string
}

func makeHub(t *testing.T, id string) *fakeHub {
	t.Helper()
	h := &fakeHub{company: company{ID: id, Label: id, Prefix: "/api/" + id}, client: id + "-client", code: id + "-code"}
	s := httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(s.Close)
	h.Issuer = s.URL
	h.MCP = s.URL + h.Prefix + "/mcp"
	return h
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	jsonResponse := func(status int, value any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(value)
	}
	bad := func() { jsonResponse(400, map[string]string{"error": "invalid_grant"}) }
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource" + h.Prefix + "/mcp":
		if r.Method != "GET" {
			bad()
			return
		}
		jsonResponse(200, map[string]any{"resource": h.MCP, "authorization_servers": []string{h.Issuer + "/discovered-issuer"}})
	case "/.well-known/oauth-authorization-server/discovered-issuer":
		if r.Method != "GET" {
			bad()
			return
		}
		jsonResponse(200, map[string]string{"issuer": h.Issuer + "/discovered-issuer", "authorization_endpoint": h.Issuer + "/discovered/authorize", "token_endpoint": h.Issuer + "/discovered/token", "registration_endpoint": h.Issuer + "/discovered/register"})
	case "/discovered/register":
		var in struct {
			Redirects []string `json:"redirect_uris"`
			Auth      string   `json:"token_endpoint_auth_method"`
			Grants    []string `json:"grant_types"`
		}
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&in) != nil || !slices.Equal(in.Redirects, []string{h.callback}) || in.Auth != "none" || !slices.Contains(in.Grants, "refresh_token") {
			bad()
			return
		}
		jsonResponse(201, map[string]string{"client_id": h.client})
	case "/discovered/authorize":
		q := r.URL.Query()
		if r.Method != "GET" || q.Get("client_id") != h.client || q.Get("redirect_uri") != h.callback || q.Get("resource") != h.MCP || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 || q.Get("state") == "" || (q.Get("scope") != "megamind owner" && q.Get("scope") != "megamind") {
			bad()
			return
		}
		h.challenge = q.Get("code_challenge")
		h.scope = q.Get("scope")
		http.Redirect(w, r, h.callback+"?"+url.Values{"code": {h.code}, "state": {q.Get("state")}}.Encode(), 303)
	case "/discovered/token":
		if h.tokenUnavailable {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = r.ParseForm()
		q := r.PostForm
		if q.Get("grant_type") == "refresh_token" {
			h.refreshAttempts++
		}
		if r.Method != "POST" || q.Get("client_id") != h.client || q.Get("resource") != h.MCP || r.Header.Get("Authorization") != "" || h.revoked {
			bad()
			return
		}
		switch q.Get("grant_type") {
		case "authorization_code":
			hash := sha256.Sum256([]byte(q.Get("code_verifier")))
			if q.Get("code") != h.code || q.Get("redirect_uri") != h.callback || h.challenge != base64.RawURLEncoding.EncodeToString(hash[:]) {
				bad()
				return
			}
			h.challenge = ""
		case "refresh_token":
			if h.refresh == "" || q.Get("refresh_token") != h.refresh {
				bad()
				return
			}
			h.rotations++
		default:
			bad()
			return
		}
		h.expired = false
		h.access = fmt.Sprintf("fake-%s-hub-access-%d", h.ID, h.rotations)
		h.refresh = fmt.Sprintf("fake-%s-hub-refresh-%d", h.ID, h.rotations)
		jsonResponse(200, map[string]any{"access_token": h.access, "refresh_token": h.refresh, "token_type": "Bearer", "expires_in": 3600})
	case h.Prefix + "/mcp":
		if h.offline {
			w.WriteHeader(503)
			return
		}
		if h.access == "" || r.Header.Get("Authorization") != "Bearer "+h.access || h.expired || h.revoked {
			w.WriteHeader(401)
			return
		}
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params callParams      `json:"params"`
		}
		if r.Method != "POST" || r.Header.Get("MCP-Protocol-Version") != "2025-03-26" || json.NewDecoder(r.Body).Decode(&rpc) != nil {
			w.WriteHeader(400)
			return
		}
		var result any
		switch rpc.Method {
		case "ping":
			result = map[string]any{}
		case "tools/list":
			h.catalogs++
			all := []any{}
			for _, name := range []string{"projects_list", "reply", "read", "time_report", "who"} {
				all = append(all, map[string]any{"name": name, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"cursor": map[string]string{"type": "string"}}, "additionalProperties": false}})
			}
			result = map[string]any{"tools": all}
		case "tools/call":
			args := rpc.Params.Arguments
			if _, exists := args["empresa"]; exists {
				w.WriteHeader(400)
				return
			}
			if _, exists := args["empresas"]; exists {
				w.WriteHeader(400)
				return
			}
			if h.toolErrorText != "" {
				result = map[string]any{"isError": true, "content": []map[string]string{
					{"type": "text", "text": h.toolErrorText},
					{"type": "text", "text": "não encaminhar"},
				}}
				break
			}
			var payload any
			switch rpc.Params.Name {
			case "hello":
				owner := h.ID + "-owner"
				if h.ownerOverride != "" {
					owner = h.ownerOverride
				}
				payload = map[string]any{"you": map[string]string{"handle": h.ID + "-user", "name": "Sócio"}, "session": map[string]string{"owner_id": owner}}
			case "projects_list", "read":
				if h.oversized {
					payload = map[string]any{"items": []map[string]string{{"body": strings.Repeat("z", 2100000)}}}
					break
				}
				if h.readBarrier != nil {
					h.readBarrier <- struct{}{}
					h.readBarrier = nil
					select {
					case <-h.readReady:
					case <-r.Context().Done():
						return
					}
				}
				h.toolCalls++
				id := "first"
				var next any = h.ID + "-cursor"
				if args["cursor"] != nil && args["cursor"] != "" {
					if args["cursor"] != h.ID+"-cursor" {
						w.WriteHeader(400)
						return
					}
					id = "second"
					next = nil
				}
				cursorKey := "next_cursor"
				if rpc.Params.Name == "read" {
					cursorKey = "cursor"
				}
				payload = map[string]any{"items": []any{map[string]any{"id": id, "ids": []string{"other"}, "session_id": "session", "body": "id: keep"}}, cursorKey: next}
			case "who":
				payload = map[string]any{"status": "ok", "count": 1}
			case "reply":
				if args["id"] != "first" || args["session_id"] != "session" {
					w.WriteHeader(400)
					return
				}
				payload = map[string]any{"id": "first", "body": args["result"], "hub": h.ID}
			default:
				w.WriteHeader(400)
				return
			}
			raw, _ := json.Marshal(payload)
			result = map[string]any{"content": []map[string]string{{"type": "text", "text": string(raw)}}, "upstream_extra": true}
		default:
			w.WriteHeader(400)
			return
		}
		jsonResponse(200, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	default:
		http.NotFound(w, r)
	}
}

type httpExchange struct {
	status int
	header http.Header
	body   []byte
}

func do(t *testing.T, c *http.Client, method, target, media, access, body string) httpExchange {
	t.Helper()
	return doWithOrigin(t, c, method, target, media, access, body, "")
}
func doWithOrigin(t *testing.T, c *http.Client, method, target, media, access, body, origin string) httpExchange {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if media != "" {
		req.Header.Set("Content-Type", media)
	}
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return httpExchange{res.StatusCode, res.Header, data}
}
func (x httpExchange) expect(t *testing.T, status int) httpExchange {
	t.Helper()
	if x.status != status {
		t.Fatalf("status %d, want %d: %s (Location=%s)", x.status, status, x.body, x.header.Get("Location"))
	}
	return x
}
func jsonAs[T any](t *testing.T, data []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s: %v", data, err)
	}
	return out
}
func getLocation(t *testing.T, x httpExchange) string {
	t.Helper()
	return x.expect(t, 303).header.Get("Location")
}
func form(t *testing.T, c *http.Client, target string, q url.Values, origin string) httpExchange {
	t.Helper()
	return doWithOrigin(t, c, "POST", target, "application/x-www-form-urlencoded", "", q.Encode(), origin)
}

func TestBrokerOAuthAndMCP(t *testing.T) {
	arca, omni, jp := makeHub(t, "arca"), makeHub(t, "omni"), makeHub(t, "jp")
	cfgJSON, _ := json.Marshal([]company{arca.company, omni.company, jp.company})
	const mount = "/megamind"
	var ingress http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ingress.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	host := "https://" + srv.Listener.Addr().String()
	base := host + mount
	for _, h := range []*fakeHub{arca, omni, jp} {
		h.callback = base + "/oauth/hub-callback"
	}
	t.Setenv("BROKER_PUBLIC_URL", base)
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)))
	t.Setenv("BROKER_COMPANIES_JSON", string(cfgJSON))
	dbPath := t.TempDir() + "/broker.sqlite"
	t.Setenv("BROKER_DB", dbPath)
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
	anonymous := *browser
	anonymous.Jar = nil
	get := func(target string) httpExchange { return do(t, browser, "GET", target, "", "", "") }
	post := func(target string, q url.Values) httpExchange {
		return form(t, browser, base+target, q, host)
	}
	register := func(body string) httpExchange {
		return do(t, browser, "POST", base+"/oauth/register", "application/json", "", body)
	}
	register(`{"redirect_uris":["https://claude.ai/api/mcp/auth_callback/other"]}`).expect(t, 400)
	reg := jsonAs[registered](t, register(`{"client_name":"Claude Duet","redirect_uris":["`+claude+`"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"]}`).expect(t, 201).body)
	if reg.ID == "" {
		t.Fatal("DCR returned no client_id")
	}
	auth := url.Values{"client_id": {reg.ID}, "redirect_uri": {claude}, "resource": {base + "/mcp"}, "state": {"duet-state"}, "scope": {"unknown"}, "code_challenge": {pkce}, "code_challenge_method": {"plain"}, "response_type": {"code"}}
	get(base+"/oauth/authorize?"+auth.Encode()).expect(t, 400)
	auth.Set("code_challenge_method", "S256")
	plant := randomSecret()
	cookieOrigin, _ := url.Parse(base)
	browser.Jar.SetCookies(cookieOrigin, []*http.Cookie{{Name: browserCookie, Value: plant, Path: "/", Secure: true}})
	start := get(base + "/oauth/authorize?" + auth.Encode())
	location := getLocation(t, start)
	cookie := (&http.Response{Header: start.header}).Cookies()
	if len(cookie) != 1 || cookie[0].Path != "/" || cookie[0].Name != browserCookie || cookie[0].Domain != "" || cookie[0].Value == plant || !cookie[0].Secure || !cookie[0].HttpOnly || cookie[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie inválido: %v", cookie)
	}
	for _, value := range []string{plant, cookie[0].Value + "; " + browserCookie + "=" + cookie[0].Value, `"` + cookie[0].Value + `"`} {
		req, err := http.NewRequest("GET", location, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", browserCookie+"="+value)
		res, err := anonymous.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Fatalf("cookie plantado/ambíguo aceito: %d", res.StatusCode)
		}
	}
	page := get(location).expect(t, 200)
	if !bytes.Contains(page.body, []byte(`action="/megamind/oauth/companies"`)) {
		t.Fatal("formulário sem o caminho público")
	}
	if page.header.Get("X-Frame-Options") != "DENY" || !strings.Contains(page.header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatal("consent page permits framing")
	}
	field := func(name string) string {
		m := regexp.MustCompile(`name="` + name + `" value="([^" ]+)"`).FindSubmatch(page.body)
		if m == nil {
			t.Fatalf("missing %s in %s", name, page.body)
		}
		return string(m[1])
	}
	action := url.Values{"flow": {field("flow")}, "csrf": {"invalid"}, "company": {"arca"}}
	post("/oauth/companies", action).expect(t, 400)
	action.Set("csrf", field("csrf"))
	action.Set("action", "confirm")
	post("/oauth/companies", action).expect(t, 400)
	action.Del("action")
	for _, hub := range []*fakeHub{arca, omni} {
		action.Set("company", hub.ID)
		authHub := getLocation(t, post("/oauth/companies", action))
		if !strings.HasPrefix(authHub, hub.Issuer+"/discovered/authorize?") {
			t.Fatalf("unexpected hub: %s", authHub)
		}
		back := getLocation(t, get(authHub))
		do(t, &anonymous, "GET", back, "", "", "").expect(t, 400)
		if hub == omni {
			hub.mu.Lock()
			hub.tokenUnavailable = true
			hub.mu.Unlock()
			retry := getLocation(t, get(back))
			if !strings.HasPrefix(retry, base+"/oauth/companies?") || !strings.Contains(retry, "failed=1") {
				t.Fatalf("falha transitória encerrou o vínculo: %s", retry)
			}
			retryPage := get(retry).expect(t, 200)
			if !strings.Contains(string(retryPage.body), "arca-user") || !strings.Contains(string(retryPage.body), "Tente novamente") {
				t.Fatal("página não preservou o vínculo e a opção de tentar novamente")
			}
			get(back).expect(t, 400)
			hub.mu.Lock()
			hub.tokenUnavailable = false
			hub.mu.Unlock()
			authHub = getLocation(t, post("/oauth/companies", action))
			back = getLocation(t, get(authHub))
		}
		location = getLocation(t, get(back))
		get(back).expect(t, 400)
		if !strings.Contains(string(get(location).expect(t, 200).body), hub.ID+"-user") {
			t.Fatal("missing linked hub identity")
		}
	}
	action.Del("company")
	action.Set("action", "confirm")
	back := getLocation(t, post("/oauth/companies", action))
	target, err := url.Parse(back)
	if err != nil || !strings.HasPrefix(back, claude+"?") || target.Query().Get("state") != "duet-state" || target.Query().Get("code") == "" {
		t.Fatalf("invalid callback: %s", back)
	}
	code := url.Values{"grant_type": {"authorization_code"}, "code": {target.Query().Get("code")}, "client_id": {reg.ID}, "redirect_uri": {claude}, "resource": {base + "/mcp"}, "code_verifier": {strings.Repeat("x", 43)}}
	post("/oauth/token", code).expect(t, 400)
	code.Set("code_verifier", verifier)
	tok := jsonAs[tokens](t, post("/oauth/token", code).expect(t, 200).body)
	if tok.Access == "" || tok.Refresh == "" || tok.Scope != "megamind" || tok.Type != "Bearer" {
		t.Fatalf("invalid token response: %+v", tok)
	}
	post("/oauth/token", code).expect(t, 400)
	// The Megamind connector asks each hub for owner: linking is the consent.
	for _, h := range []*fakeHub{arca, omni} {
		if h.scope != "megamind owner" {
			t.Fatalf("%s hub scope = %q", h.ID, h.scope)
		}
	}
	checkMCP(t, b, browser, base, tok, arca, omni)
	// SQLite contains the two links, but neither current nor previous hub credentials in plaintext.
	var count int
	if err := b.db.QueryRow(`SELECT count(*) FROM links`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("links = %d, %v", count, err)
	}
	disk, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"fake-arca-hub-access-", "fake-arca-hub-refresh-", "fake-omni-hub-access-", "fake-omni-hub-refresh-"} {
		if bytes.Contains(disk, []byte(prefix)) {
			t.Fatalf("plaintext in SQLite: %s", prefix)
		}
	}
	if _, err := b.db.Exec(`UPDATE grants SET expires=? WHERE client=?`, time.Now().Add(24*time.Hour).Unix(), reg.ID); err != nil {
		t.Fatal(err)
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {reg.ID}, "refresh_token": {tok.Refresh}}
	rotated := jsonAs[tokens](t, post("/oauth/token", refresh).expect(t, 200).body)
	if rotated.Refresh == "" || rotated.Refresh == tok.Refresh || rotated.Access == tok.Access {
		t.Fatal("tokens did not rotate")
	}
	// Each refresh extends the grant: the connection lasts while it is used.
	var grantExpires int64
	if err := b.db.QueryRow(`SELECT g.expires FROM grants g JOIN clients c ON c.id=g.client WHERE c.id=?`, reg.ID).Scan(&grantExpires); err != nil || grantExpires < time.Now().Add(refreshTTL-time.Minute).Unix() {
		t.Fatalf("grant expiry after refresh = %d, %v", grantExpires, err)
	}
	do(t, browser, "POST", base+"/mcp", "application/json", rotated.Access, `{"jsonrpc":"2.0","id":1,"method":"ping"}`).expect(t, 200)
	nextRefresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {reg.ID}, "refresh_token": {rotated.Refresh}}
	post("/oauth/token", nextRefresh).expect(t, 429)
	post("/oauth/token", refresh).expect(t, 400)
	for _, access := range []string{rotated.Access, tok.Access} {
		do(t, browser, "POST", base+"/mcp", "application/json", access, `{}`).expect(t, 401)
	}
	refresh.Set("refresh_token", rotated.Refresh)
	post("/oauth/token", refresh).expect(t, 400)

	// Start a new flow with just Arca and write without empresa or a prefixed ID.
	page = get(getLocation(t, get(base+"/oauth/authorize?"+auth.Encode()))).expect(t, 200)
	action = url.Values{"flow": {field("flow")}, "csrf": {field("csrf")}, "company": {"arca"}}
	authHub := getLocation(t, post("/oauth/companies", action))
	get(getLocation(t, get(getLocation(t, get(authHub))))).expect(t, 200)
	action.Del("company")
	action.Set("action", "confirm")
	singleTarget, err := url.Parse(getLocation(t, post("/oauth/companies", action)))
	if err != nil {
		t.Fatal(err)
	}
	code.Set("code", singleTarget.Query().Get("code"))
	single := jsonAs[tokens](t, post("/oauth/token", code).expect(t, 200).body)
	defaultReply := do(t, browser, "POST", base+"/mcp", "application/json", single.Access, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"reply","arguments":{"session_id":"session","id":"first"}}}`).expect(t, 200)
	if !bytes.Contains(defaultReply.body, []byte("arca:first")) {
		t.Fatalf("escrita não usou a única empresa: %s", defaultReply.body)
	}
}

func checkMCP(t *testing.T, b *broker, browser *http.Client, base string, tok tokens, arca, omni *fakeHub) {
	t.Helper()
	mcp := func(method, params string) httpExchange {
		fields := ""
		if params != "" {
			fields = `,"params":` + params
		}
		return do(t, browser, "POST", base+"/mcp", "application/json", tok.Access, `{"jsonrpc":"2.0","id":"caller-id","method":"`+method+`"`+fields+`}`).expect(t, 200)
	}
	type envelope struct {
		ID     string          `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	result := func(x httpExchange) json.RawMessage {
		e := jsonAs[envelope](t, x.body)
		if e.ID != "caller-id" || len(e.Result) == 0 {
			t.Fatalf("unexpected MCP envelope: %s", x.body)
		}
		return e.Result
	}
	unauthorized := do(t, browser, "POST", base+"/mcp", "application/json", "", `{}`).expect(t, 401)
	if unauthorized.header.Get("WWW-Authenticate") != `Bearer resource_metadata="`+strings.TrimSuffix(base, "/megamind")+`/.well-known/oauth-protected-resource/megamind/mcp"` {
		t.Fatal("missing MCP discovery challenge")
	}
	for _, v := range []string{"2025-03-26", "2025-06-18"} {
		r := result(mcp("initialize", `{"protocolVersion":"`+v+`"}`))
		if !bytes.Contains(r, []byte(`"protocolVersion":"`+v+`"`)) {
			t.Fatalf("unexpected negotiation: %s", r)
		}
	}
	do(t, browser, "POST", base+"/mcp", "application/json", tok.Access, `{"jsonrpc":"2.0","method":"notifications/initialized"}`).expect(t, 202)
	type tool struct {
		Name   string `json:"name"`
		Schema struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
			Required []string `json:"required"`
		} `json:"inputSchema"`
	}
	catalog := jsonAs[struct {
		Tools []tool `json:"tools"`
	}](t, result(mcp("tools/list", "")))
	readFilter := catalog.Tools[1].Schema.Properties
	if _, exists := readFilter["empresa"]; exists {
		t.Fatal("leitura não pode expor o seletor de escrita")
	}
	if _, exists := readFilter["empresas"]; !exists {
		t.Fatal("filtro de leitura ausente")
	}
	for _, listed := range catalog.Tools {
		if _, hidden := hiddenTools[listed.Name]; hidden {
			t.Fatalf("%s não faz parte do conector", listed.Name)
		}
	}
	if len(catalog.Tools) != 7 || catalog.Tools[6].Name != awaitToolName || catalog.Tools[0].Name != "empresas" || catalog.Tools[1].Name != "projects_list" || !slices.Equal(catalog.Tools[2].Schema.Properties["empresa"].Enum, []string{"arca", "omni"}) || slices.Contains(catalog.Tools[2].Schema.Required, "empresa") {
		t.Fatalf("unexpected tools/list: %+v", catalog)
	}
	_ = mcp("tools/list", "")
	arca.mu.Lock()
	catalogs := arca.catalogs
	arca.mu.Unlock()
	if catalogs != 1 {
		t.Fatalf("expected catalog cache, got %d upstream requests", catalogs)
	}
	type toolResult struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Extra bool `json:"upstream_extra"`
	}
	list := jsonAs[toolResult](t, result(mcp("tools/call", `{"name":"empresas"}`)))
	for _, id := range []string{"arca-user", "omni-user"} {
		if len(list.Content) != 1 || !strings.Contains(list.Content[0].Text, id) {
			t.Fatalf("missing %s in empresas: %+v", id, list)
		}
	}
	call := func(name, args string) toolResult {
		return jsonAs[toolResult](t, result(mcp("tools/call", `{"name":`+fmt.Sprintf("%q", name)+`,"arguments":`+args+`}`)))
	}
	type item struct {
		ID, Body string
		IDs      []string
		Empresa  struct{ ID, Label string }
	}
	type aggregate struct {
		Items  []item
		Cursor string
		Next   string `json:"next_cursor"`
		Blocos []struct {
			Empresa struct{ ID string }
			Dados   map[string]any
		}
		Avisos []struct {
			Empresa struct{ ID, Label string }
			Motivo  string
		}
	}
	read := func(name, args string) aggregate {
		t.Helper()
		out := call(name, args)
		if out.IsError || len(out.Content) != 1 {
			t.Fatalf("resultado agregado inválido: %+v", out)
		}
		return jsonAs[aggregate](t, []byte(out.Content[0].Text))
	}
	const fallback = "A ferramenta falhou no hub. Confira os argumentos e a sessão ativa desta empresa."
	const message = "@offline não tem sessão aberta; use request_create para deixar na inbox."
	longMessage := strings.Repeat("ã", 320)
	for _, tc := range []struct{ upstream, warning, single string }{
		{`{"error":{"code":"no_active_session","message":"` + message + `","detail":"não encaminhar"},"other":"não encaminhar"}`,
			"omni: no_active_session — " + message, `{"error":{"code":"no_active_session","message":"` + message + `"}}`},
		{"texto inválido do hub", fallback, fallback},
		{`{"error":{"code":"unexpected_code","message":"não encaminhar"}}`, fallback, fallback},
		{`{"error":{"code":"no_active_session","message":"  Sessão\n\r\t\u001b[31minativa\u001b[0m\u202e\u200b\u0007\u0085\u009b1m\u001b]0;oculto\u0007  agora  "}}`,
			"omni: no_active_session — Sessão inativa agora", `{"error":{"code":"no_active_session","message":"Sessão inativa agora"}}`},
		{`{"error":{"code":"forbidden","message":"\n\u001b[31m\u202e"}}`,
			"omni: forbidden — Acesso negado.", `{"error":{"code":"forbidden","message":"Acesso negado."}}`},
		{`{"error":{"code":"no_active_session","message":"` + longMessage + `"}}`,
			"omni: no_active_session — " + strings.Repeat("ã", 273) + "…",
			`{"error":{"code":"no_active_session","message":"` + strings.Repeat("ã", 279) + `…"}}`},
	} {
		omni.mu.Lock()
		omni.toolErrorText = tc.upstream
		omni.mu.Unlock()
		out := read("who", `{}`)
		if len(out.Blocos) != 1 || len(out.Avisos) != 1 || out.Avisos[0].Empresa.ID != "omni" || out.Avisos[0].Motivo != tc.warning {
			t.Fatalf("erro agregado inesperado: %+v", out)
		}
		sent := call("send", `{"empresa":"omni"}`)
		if !sent.IsError || len(sent.Content) != 1 || sent.Content[0].Text != tc.single {
			t.Fatalf("erro de hub único inesperado: %+v", sent)
		}
	}
	omni.mu.Lock()
	omni.toolErrorText = ""
	omni.mu.Unlock()
	barrier := make(chan struct{}, 2)
	ready := make(chan struct{})
	for _, hub := range []*fakeHub{arca, omni} {
		hub.mu.Lock()
		hub.readBarrier, hub.readReady = barrier, ready
		hub.mu.Unlock()
	}
	go func() { <-barrier; <-barrier; close(ready) }()
	first := read("projects_list", `{}`)
	if len(first.Items) != 2 || first.Items[0].ID != "arca:first" || first.Items[1].ID != "omni:first" || first.Items[0].Empresa.ID != "arca" || first.Items[1].Empresa.Label != "omni" || !slices.Equal(first.Items[0].IDs, []string{"arca:other"}) || first.Items[0].Body != "id: keep" || len(first.Avisos) != 0 {
		t.Fatalf("agregação inválida: %+v", first)
	}
	blocks := read("who", `{}`)
	if len(blocks.Blocos) != 2 || blocks.Blocos[0].Empresa.ID != "arca" || blocks.Blocos[1].Dados["status"] != "ok" {
		t.Fatalf("resposta sem lista perdida: %+v", blocks)
	}
	raw, err := base64.RawURLEncoding.DecodeString(first.Next)
	if err != nil || !strings.Contains(string(raw), `"omni":"omni-cursor"`) {
		t.Fatalf("cursor inválido: %s", first.Next)
	}
	second := read("projects_list", fmt.Sprintf(`{"cursor":%q}`, first.Next))
	if len(second.Items) != 2 || second.Items[1].ID != "omni:second" || second.Next != "" {
		t.Fatalf("segunda página inválida: %+v", second)
	}
	inbox := read("read", `{"session_id":{"arca":"arca:session","omni":"omni:session"},"cursor":""}`)
	if inbox.Cursor == "" {
		t.Fatal("read não retornou cursor composto")
	}
	inbox = read("read", fmt.Sprintf(`{"session_id":"session","cursor":%q}`, inbox.Cursor))
	if len(inbox.Items) != 2 || inbox.Items[0].ID != "arca:second" {
		t.Fatalf("segunda página do inbox inválida: %+v", inbox)
	}
	if out := call("projects_list", `{"empresas":["jp"]}`); !out.IsError || !strings.Contains(out.Content[0].Text, "não vinculada") {
		t.Fatalf("filtro inválido aceito: %+v", out)
	}
	arca.mu.Lock()
	arca.offline = true
	arca.mu.Unlock()
	partial := read("projects_list", `{}`)
	if len(partial.Items) != 1 || partial.Items[0].ID != "omni:first" || len(partial.Avisos) != 1 || partial.Avisos[0].Empresa.ID != "arca" {
		t.Fatalf("falha parcial invisível: %+v", partial)
	}
	arca.mu.Lock()
	arca.offline = false
	arca.mu.Unlock()
	arca.mu.Lock()
	arca.oversized = true
	arca.mu.Unlock()
	bounded := read("projects_list", `{}`)
	if len(bounded.Items) != 1 || bounded.Items[0].ID != "omni:first" || len(bounded.Avisos) != 1 || !strings.Contains(bounded.Avisos[0].Motivo, "Limite de bytes") {
		t.Fatalf("orçamento de bytes: %+v", bounded)
	}
	arca.mu.Lock()
	arca.oversized = false
	arca.mu.Unlock()
	for range 32 {
		b.hubCalls <- struct{}{}
	}
	capped := read("projects_list", `{}`)
	for range 32 {
		<-b.hubCalls
	}
	if len(capped.Items) != 0 || len(capped.Avisos) != 2 || !strings.Contains(capped.Avisos[0].Motivo, "Limite global") {
		t.Fatalf("orçamento global: %+v", capped)
	}
	var grantID string
	if err := b.db.QueryRow(`SELECT grant_id FROM tokens WHERE hash=?`, digest(tok.Access)).Scan(&grantID); err != nil {
		t.Fatal(err)
	}
	n, release := b.grantCalls.take(grantID, 30)
	blockedWrite := call("reply", `{"empresa":"arca","id":"first","session_id":"session"}`)
	if !blockedWrite.IsError || !strings.Contains(blockedWrite.Content[0].Text, "Limite de chamadas") {
		t.Fatalf("escrita escapou da cota: %+v", blockedWrite)
	}
	overlap := read("projects_list", `{}`)
	release()
	if n != 4 || len(overlap.Items) != 0 || len(overlap.Avisos) != 2 || !strings.Contains(overlap.Avisos[0].Motivo, "simultâneas desta conexão") {
		t.Fatalf("orçamento por grant: %d %+v", n, overlap)
	}

	omni.mu.Lock()
	omni.expired = true
	omni.mu.Unlock()
	if out := read("projects_list", `{"empresas":["omni"]}`); len(out.Items) != 1 || len(out.Avisos) != 0 {
		t.Fatalf("refresh não recuperou resultado: %+v", out)
	}
	out := call("reply", `{"session_id":"session","id":"omni:first","result":"arca: não é ID"}`)
	if out.IsError || !out.Extra || !strings.Contains(out.Content[0].Text, `"hub":"omni"`) || !strings.Contains(out.Content[0].Text, `"id":"omni:first"`) || !strings.Contains(out.Content[0].Text, "arca: não é ID") {
		t.Fatalf("reply não foi roteado: %+v", out)
	}
	for _, tc := range []struct{ args, want string }{
		{`{"session_id":"arca:session","id":"omni:first"}`, "empresas diferentes"},
		{`{"session_id":"session","id":"first"}`, "arca, omni"},
		{`{"empresa":"arca","session_id":"session","id":"omni:first"}`, "empresas diferentes"},
	} {
		if out := call("reply", tc.args); !out.IsError || !strings.Contains(out.Content[0].Text, tc.want) {
			t.Fatalf("roteamento inválido aceito: %+v", out)
		}
	}
	omni.mu.Lock()
	rotations := omni.rotations
	omni.revoked = true
	omni.mu.Unlock()
	if rotations != 1 {
		t.Fatalf("refresh do Omni: %d", rotations)
	}
	omni.mu.Lock()
	before := omni.refreshAttempts
	omni.mu.Unlock()

	revoked := read("projects_list", `{}`)
	if len(revoked.Items) != 1 || revoked.Items[0].ID != "arca:first" || len(revoked.Avisos) != 1 || revoked.Avisos[0].Empresa.ID != "omni" || !strings.Contains(revoked.Avisos[0].Motivo, "Reconecte") {
		t.Fatalf("revogação não sinalizada: %+v", revoked)
	}
	_ = read("projects_list", `{}`)
	omni.mu.Lock()
	attempts := omni.refreshAttempts
	omni.mu.Unlock()
	if attempts != before+1 {
		t.Fatalf("cooldown de refresh não aplicado: %d → %d", before, attempts)
	}

}
