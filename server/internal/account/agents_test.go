//go:build testing

package account

import (
	"database/sql"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	claudeCallback = "https://claude.ai/api/mcp/auth_callback"
	museCallback   = "https://agents.muse.example/oauth/callback?tenant=1"
)

func formBody(v url.Values) (string, string) { return "application/x-www-form-urlencoded", v.Encode() }

func registration(name string, redirects ...string) string {
	return jsonText(map[string]any{"client_name": name, "redirect_uris": redirects, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "software_id": "ignored"})
}

func (f *fixture) registerAgent(t *testing.T, prefix, name string, redirects ...string) string {
	t.Helper()
	w := f.request(nil, "POST", prefix+"/register", "", "application/json", registration(name, redirects...))
	status(t, w, 201)
	return parse[map[string]any](t, w)["client_id"].(string)
}

func agentQuery(client, redirect string) url.Values {
	return url.Values{"client_id": {client}, "redirect_uri": {redirect}, "response_type": {"code"}, "state": {"state +/"}, "scope": {"unknown"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}}
}

var consentToken = regexp.MustCompile(`name="consent" value="([^"]+)"`)

// asks opens the consent page.
func (f *fixture) asks(t *testing.T, b *browserTest, prefix string, q url.Values) (page, consent string) {
	t.Helper()
	w := f.request(b, "GET", prefix+"/authorize?"+q.Encode(), "", "", "")
	status(t, w, 200)
	page = w.Body.String()
	m := consentToken.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no consent in %s", page)
	}
	return page, m[1]
}

func (f *fixture) decides(b *browserTest, prefix string, v url.Values) *httptest.ResponseRecorder {
	kind, body := formBody(v)
	return f.request(b, "POST", prefix+"/authorize", "", kind, body)
}

// approves presses the button with the boxes in v and returns what the agent
// needs to ask for its tokens.
func (f *fixture) approves(t *testing.T, b *browserTest, prefix, client, redirect string, v url.Values) url.Values {
	t.Helper()
	_, consent := f.asks(t, b, prefix, agentQuery(client, redirect))
	form := url.Values{"consent": {consent}, "decision": {"connect"}}
	for k, x := range v {
		form[k] = x
	}
	w := f.decides(b, prefix, form)
	status(t, w, 303)
	back, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := url.Parse(redirect)
	got := back.Query()
	if back.Scheme != want.Scheme || back.Host != want.Host || back.Path != want.Path || got.Get("state") != "state +/" || got.Get("iss") != issuer+prefix || got.Get("code") == "" {
		t.Fatalf("unexpected answer: %s", back)
	}
	for k, x := range want.Query() {
		if !slices.Equal(got[k], x) {
			t.Fatalf("the agent's own %s changed: %s", k, back)
		}
	}
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {redirect}, "code_verifier": {verifier}, "code": {got.Get("code")}}
}

func (f *fixture) agentToken(prefix string, v url.Values) *httptest.ResponseRecorder {
	kind, body := formBody(v)
	return f.request(nil, "POST", prefix+"/token", "", kind, body)
}

var everything = url.Values{"company": {"acme", "beta"}, "later": {"1"}, "personal": {"1"}}

func (f *fixture) connects(t *testing.T, b *browserTest, name, redirect string, v url.Values) (token string, tokens map[string]any) {
	t.Helper()
	client := f.registerAgent(t, "", name, redirect)
	w := f.agentToken("", f.approves(t, b, "", client, redirect, v))
	status(t, w, 200)
	tokens = parse[map[string]any](t, w)
	tokens["client_id"] = client
	return access(tokens), tokens
}

func (f *fixture) mcpRaw(path, token, method string, params any) *httptest.ResponseRecorder {
	body := map[string]any{"jsonrpc": "2.0", "id": 7, "method": method}
	if params != nil {
		body["params"] = params
	}
	return f.request(nil, "POST", path, token, "application/json", jsonText(body))
}

type rpcReply struct {
	Result json.RawMessage
	Error  *struct {
		Code    int
		Message string
		Data    any
	}
}

func (f *fixture) mcp(t *testing.T, token, method string, params any) rpcReply {
	t.Helper()
	w := f.mcpRaw("/mcp", token, method, params)
	status(t, w, 200)
	return parse[rpcReply](t, w)
}

type toolAnswer struct {
	IsError bool
	Content []struct{ Text string }
}

func (f *fixture) toolAt(t *testing.T, path, token, name string, args any) (string, bool) {
	t.Helper()
	w := f.mcpRaw(path, token, "tools/call", map[string]any{"name": name, "arguments": args})
	status(t, w, 200)
	var r toolAnswer
	reply := parse[rpcReply](t, w)
	if json.Unmarshal(reply.Result, &r) != nil || len(r.Content) != 1 {
		t.Fatalf("%s: %s", name, w.Body)
	}
	return r.Content[0].Text, r.IsError
}

func (f *fixture) tool(t *testing.T, token, name string, args any) string {
	t.Helper()
	text, failed := f.toolAt(t, "/mcp", token, name, args)
	if failed {
		t.Fatalf("%s: %s", name, text)
	}
	return text
}

func (f *fixture) refused(t *testing.T, token, name string, args any, want string) {
	t.Helper()
	text, failed := f.toolAt(t, "/mcp", token, name, args)
	if !failed || !strings.Contains(text, want) {
		t.Fatalf("%s: failed=%v, want %q in %s", name, failed, want, text)
	}
}

// computer registers a computer of b in a company; its bearer answers there.
func (f *fixture) computer(t *testing.T, b *browserTest, slug string) (bearer string) {
	t.Helper()
	bearer = secret(32)
	mm := access(f.authenticate(t, b, appClient, loopback))
	status(t, f.api("POST", "/me/companies/"+slug+"/devices", mm, jsonText(map[string]string{"credential_hash": hash(bearer), "label": "Work laptop"})), 200)
	return bearer
}

func (f *fixture) at(t *testing.T, slug, bearer, tool string, args map[string]any, session string) string {
	t.Helper()
	params := map[string]any{"name": tool, "arguments": args}
	if session != "" {
		params["_meta"] = map[string]any{"megamind/session_id": session}
	}
	w := f.mcpRaw("/api/"+slug+"/mcp", bearer, "tools/call", params)
	status(t, w, 200)
	var r toolAnswer
	if json.Unmarshal(parse[rpcReply](t, w).Result, &r) != nil || len(r.Content) == 0 || r.IsError {
		t.Fatalf("%s at %s: %s", tool, slug, w.Body)
	}
	return r.Content[0].Text
}

func (f *fixture) session(t *testing.T, slug, bearer, id string, busy bool) {
	t.Helper()
	f.at(t, slug, bearer, "hello", map[string]any{"session_id": id, "harness": "pi", "label": "Work session", "idle": !busy}, "")
}

// team is a person with two companies, and a colleague in the first.
func team(t *testing.T) (f *fixture, ana, bob *browserTest) {
	t.Helper()
	f = newFixture(t)
	ana, bob = f.signIn(t, "ana@example.com"), f.signIn(t, "bob@example.com")
	f.company(t, "acme", ana, bob)
	f.company(t, "beta", ana, nil)
	return
}

type agentList struct {
	Address string
	Agents  []agentView
}

func (f *fixture) myAgents(t *testing.T, mm string) []agentView {
	t.Helper()
	w := f.api("GET", "/me/agents", mm, "")
	status(t, w, 200)
	list := parse[agentList](t, w)
	if list.Address != issuer+"/mcp" {
		t.Fatalf("address %q", list.Address)
	}
	return list.Agents
}

// Two agents of the same person are two connections: each has its line in the
// list, and ending one leaves the other working. Nobody else sees or ends them.
func TestAgentsAreSeparateConnections(t *testing.T) {
	f, ana, bob := team(t)
	mm, bobs := access(f.authenticate(t, ana, appClient, loopback)), access(f.authenticate(t, bob, appClient, loopback))
	duet, _ := f.connects(t, ana, "Claude", claudeCallback, everything)
	muse, museTokens := f.connects(t, ana, "Muse", museCallback, url.Values{"company": {"acme"}})
	code, _ := f.connects(t, ana, "Claude Code", "http://localhost:38765/callback", url.Values{"personal": {"1"}})
	f.clock.Add(61)
	f.tool(t, muse, "empresas", nil)

	byName := func() map[string]agentView {
		out := map[string]agentView{}
		for _, v := range f.myAgents(t, mm) {
			out[v.Name] = v
		}
		return out
	}
	list := byName()
	if len(list) != 3 || list["Claude"].Domain != "claude.ai" || list["Muse"].Domain != "muse.example" || list["Claude Code"].Domain != "" {
		t.Fatalf("%+v", list)
	}
	if v := list["Muse"]; !slices.Equal(v.Companies, []string{"acme"}) || v.Personal || v.Used == "" || v.Connected == "" {
		t.Fatalf("%+v", v)
	}
	if v := list["Claude"]; !slices.Equal(v.Companies, []string{"acme", "beta"}) || !v.Personal {
		t.Fatalf("%+v", v)
	}
	if got := f.myAgents(t, bobs); len(got) != 0 {
		t.Fatalf("a colleague sees them: %+v", got)
	}
	pageContains(t, f.request(ana, "GET", "/app", "", "", ""), "Agentes pessoais", "muse.example", "claude.ai", "um programa em um computador seu", issuer+"/mcp")
	errorCode(t, f.api("DELETE", "/me/agents/"+list["Muse"].ID, bobs, ""), 404, "not_found")
	// An agent is not the person: its token opens no account route.
	for _, path := range []string{"/me", "/me/companies", "/me/agents", "/me/personal", "/me/personal/duet", "/companies/acme/members"} {
		status(t, f.api("GET", path, duet, ""), 401)
	}
	status(t, f.api("DELETE", "/me/agents/"+list["Muse"].ID, duet, ""), 401)
	status(t, f.api("PUT", "/me/personal/devices/mac-device-01", duet, report("x")), 401)
	status(t, f.mcpRaw("/api/acme/mcp", duet, "tools/list", nil), 401)

	status(t, f.api("DELETE", "/me/agents/"+list["Muse"].ID, mm, ""), 204)
	status(t, f.mcpRaw("/mcp", muse, "tools/list", nil), 401)
	errorCode(t, f.agentToken("", url.Values{"grant_type": {"refresh_token"}, "client_id": {museTokens["client_id"].(string)}, "refresh_token": {museTokens["refresh_token"].(string)}}), 400, "invalid_grant")
	f.tool(t, duet, "empresas", nil)
	f.tool(t, code, "pessoal_sessoes", nil)
	// The page, and only with a click on it.
	status(t, f.request(bob, "POST", "/app/agents/"+list["Claude Code"].ID+"/disconnect", "", "application/x-www-form-urlencoded", ""), 404)
	status(t, f.request(ana, "POST", "/app/agents/"+list["Claude Code"].ID+"/disconnect", "", "application/x-www-form-urlencoded", ""), 303)
	status(t, f.mcpRaw("/mcp", code, "ping", nil), 401)
	if list = byName(); len(list) != 1 {
		t.Fatalf("%+v", list)
	}
	// Signing out everywhere ends the rest, and the cleanup forgets them.
	f.s.signOutEverywhere(f.accountOf(ana))
	status(t, f.mcpRaw("/mcp", duet, "ping", nil), 401)
	f.s.cleanup()
	if n := count(f.s.readDB, `SELECT count(*) FROM agent_connections`); n != 0 {
		t.Fatalf("%d connections left", n)
	}
}

// `mm integrations disconnect duet`, and an older mm with its one row, mean
// Claude's agent: the one that gets its access at Claude's domain, whatever
// another calls itself.
func TestDuetIsClaudesAgent(t *testing.T) {
	f, ana, _ := team(t)
	mm := access(f.authenticate(t, ana, appClient, loopback))
	muse, _ := f.connects(t, ana, "Claude Duet", museCallback, everything)
	connected := func() bool {
		return parse[struct{ Connected bool }](t, f.api("GET", "/me/personal/duet", mm, "")).Connected
	}
	if connected() {
		t.Fatal("a name was believed")
	}
	for _, route := range []string{"/me/personal/duet", "/me/agents/duet"} {
		claude, _ := f.connects(t, ana, "Claude", claudeCallback, everything)
		if !connected() {
			t.Fatal("not connected")
		}
		status(t, f.api("DELETE", route, mm, ""), 204)
		status(t, f.mcpRaw("/mcp", claude, "ping", nil), 401)
		if connected() {
			t.Fatal("still connected")
		}
		f.tool(t, muse, "empresas", nil)
	}
}

func TestAgentRedirectAddresses(t *testing.T) {
	f := newFixture(t)
	long := "https://long.example/" + strings.Repeat("a", 2048)
	for raw, ok := range map[string]bool{
		claudeCallback: true, museCallback: true, "https://dots.example:8443/cb": true, "https://203.0.113.9/cb": true,
		"http://localhost:38765/callback": true, "http://127.0.0.1:9/x": true, "http://[::1]:9000/cb": true,
		"http://agent.example/cb": false, "http://localhost/callback": false, "http://localhost.evil.example:80/cb": false, "http://10.0.0.5:80/cb": false,
		"https://agent.example/cb#x": false, "https://claude.ai@evil.example/cb": false, "https://user:pass@agent.example/cb": false,
		`https://claude.ai\@evil.example/cb`: false, "https://сlaude.ai/cb": false, "https://claude.ai%2eevil.example/cb": false, "https://a_b.example/cb": false,
		"https:agent.example/cb": false, "//agent.example/cb": false, "/cb": false, "": false, "https://": false, "https://agent.example:99999/cb": false,
		"https://agent.example/cb\n": false, "https://agent.example/ cb": false, `https://agent.example/"cb`: false,
		"javascript:alert(1)": false, "data:text/html,x": false, "cursor://callback": false, "megamind://auth/callback": false,
		"https://agent.example/cb?code=1": false, "https://agent.example/cb?state=1": false, "https://agent.example/cb?iss=x": false, "https://agent.example/cb?error=x": false,
		issuer + "/login?next=/app": false, "https://MEGAMIND.test/x": false, "https://megamind.test.:443/x": false, long: false,
	} {
		w := f.request(nil, "POST", "/register", "", "application/json", registration("x", raw))
		if (w.Code == 201) != ok {
			t.Errorf("%q: %d, want accepted=%v", raw, w.Code, ok)
		}
		f.s.agentRate = minuteRate{}
	}
	errorCode(t, f.request(nil, "POST", "/register", "", "application/json", registration("x", claudeCallback, "http://evil.example/cb")), 400, "invalid_redirect_uri")

	// The operator may keep it to a list: exact addresses, or any port of this
	// computer. It also ends the renewals of whoever is not on it.
	ana := f.signIn(t, "ana@example.com")
	muse, tokens := f.connects(t, ana, "Muse", museCallback, url.Values{"personal": {"1"}})
	list, err := parseRedirects(claudeCallback + ", http://localhost:*")
	if err != nil {
		t.Fatal(err)
	}
	f.s.AgentRedirects = list
	for raw, ok := range map[string]bool{claudeCallback: true, claudeCallback + "/other": false, museCallback: false, "http://localhost:1234/callback": true, "http://127.0.0.1:1234/callback": false} {
		w := f.request(nil, "POST", "/register", "", "application/json", registration("x", raw))
		if (w.Code == 201) != ok {
			t.Errorf("list, %q: %d, want accepted=%v", raw, w.Code, ok)
		}
	}
	f.tool(t, muse, "empresas", nil)
	errorCode(t, f.agentToken("", url.Values{"grant_type": {"refresh_token"}, "client_id": {tokens["client_id"].(string)}, "refresh_token": {tokens["refresh_token"].(string)}}), 400, "invalid_grant")
	for _, bad := range []string{"http://agent.example/cb", "ftp://x/y", "https://agent.example:*", "nonsense"} {
		if _, err := parseRedirects(bad); err == nil {
			t.Errorf("list accepts %q", bad)
		}
	}
}

// Phishing: anybody may register any name, so the page must not lend it any
// credit, and shows who really gets the access.
func TestAgentConsentPage(t *testing.T) {
	f, ana, _ := team(t)
	name := "Claude” é “ \u202e(oficial)\u200b\x07 <b>verificado</b>\n\npor Anthropic " + strings.Repeat("x", 200)
	const redirect = "https://claude.ai.login-check.evil-agent.example/cb"
	client := f.registerAgent(t, "", name, redirect)
	page, consent := f.asks(t, ana, "", agentQuery(client, redirect))
	for _, want := range []string{"<strong class=\"domain\">evil-agent.example</strong>", redirect, "não verificado", "Ninguém verificou esse nome", "ana@example.com",
		"Se recebeu este link de alguém, cancele", `value="acme" checked`, `value="beta" checked`, `name="personal"`, `name="later"`} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q", want)
		}
	}
	text := html.UnescapeString(page)
	if strings.ContainsAny(text, "\u202e\u200b\x07") || strings.Contains(page, "<b>") || strings.Contains(text, strings.Repeat("x", 60)) || !strings.Contains(text, "“Claude' é ' (oficial) <b>verificado</b> por Anthropic") {
		t.Error("the name is shown as it came")
	}
	if strings.Contains(page, "máquinas:") {
		t.Error("offers machines nobody configured")
	}
	w := f.request(ana, "GET", "/authorize?"+agentQuery(client, redirect).Encode(), "", "", "")
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatal("the page can be framed or runs scripts")
	}
	local := f.registerAgent(t, "", "x", "http://localhost:4000/cb")
	if page, _ := f.asks(t, ana, "", agentQuery(local, "http://localhost:4000/cb")); !strings.Contains(page, "um programa neste computador") {
		t.Error("a local program is not named as one")
	}
	// Nothing exists before the click, and cancelling says so to the agent.
	if n := count(f.s.readDB, `SELECT count(*) FROM agent_connections`) + count(f.s.readDB, `SELECT count(*) FROM auth_codes`); n != 0 {
		t.Fatal("something exists before the approval")
	}
	w = f.decides(ana, "", url.Values{"consent": {consent}, "decision": {"cancel"}, "company": {"acme"}})
	status(t, w, 303)
	back, _ := url.Parse(w.Header().Get("Location"))
	if back.Hostname() != "claude.ai.login-check.evil-agent.example" || back.Query().Get("error") != "access_denied" || back.Query().Has("code") || back.Query().Get("iss") != issuer {
		t.Fatalf("%s", back)
	}
	errorCode(t, f.decides(ana, "", url.Values{"consent": {consent}, "decision": {"connect"}, "company": {"acme"}}), 400, "consent_expired")
	if n := count(f.s.readDB, `SELECT count(*) FROM agent_connections`); n != 0 {
		t.Fatal("a cancelled request connected")
	}
}

// Only the person's own click on their own page approves, and only for what
// they chose.
func TestAgentConsentCannotBeForged(t *testing.T) {
	f, ana, bob := team(t)
	client := f.registerAgent(t, "", "Muse", museCallback)
	ask := func() url.Values {
		_, consent := f.asks(t, ana, "", agentQuery(client, museCallback))
		return url.Values{"consent": {consent}, "decision": {"connect"}, "company": {"acme"}}
	}
	form := ask()
	errorCode(t, f.decides(bob, "", form), 400, "consent_expired") // another person
	other := &browserTest{session: ana.session}
	kind, body := formBody(form)
	r := httptest.NewRequest("POST", issuer+"/authorize", strings.NewReader(body)) // another site
	r.Header.Set("Content-Type", kind)
	r.Header.Set("Origin", "https://evil.example")
	r.AddCookie(other.session)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	status(t, w, 403)
	errorCode(t, f.decides(nil, "", form), 401, "login_required")
	// No decision is no approval.
	none := ask()
	none.Del("decision")
	w = f.decides(ana, "", none)
	if status(t, w, 303); strings.Contains(w.Header().Get("Location"), "code=") {
		t.Fatal("a form without a decision approved")
	}
	// Nothing chosen keeps the request open; a company of others is refused.
	empty := ask()
	empty.Del("company")
	errorCode(t, f.decides(ana, "", empty), 400, "nothing_chosen")
	empty["company"] = []string{"beta", "gamma"}
	errorCode(t, f.decides(ana, "", empty), 400, "invalid_request")
	empty["company"] = []string{"beta"}
	status(t, f.decides(ana, "", empty), 303)
	// It expires.
	late := ask()
	f.clock.Add(consentAge + 1)
	errorCode(t, f.decides(ana, "", late), 400, "consent_expired")
}

// This server sends a browser to an agent's address only after a click, so
// registering an address does not make it an open redirect.
func TestAgentAuthorizeIsNoOpenRedirect(t *testing.T) {
	f, ana, _ := team(t)
	client := f.registerAgent(t, "", "x", "https://evil.example/cb")
	other := f.registerAgent(t, "", "y", claudeCallback)
	with := func(k, v string) url.Values {
		q := agentQuery(client, "https://evil.example/cb")
		if q.Set(k, v); v == "" {
			q.Del(k)
		}
		return q
	}
	for name, q := range map[string]url.Values{
		"unknown client": with("client_id", secret(32)), "no client": with("client_id", ""), "response type": with("response_type", "token"), "no pkce": with("code_challenge", ""),
		"plain pkce": with("code_challenge_method", "plain"), "short pkce": with("code_challenge", "abc"), "address of nobody": with("redirect_uri", "https://other.example/cb"),
		"address of another client": with("redirect_uri", claudeCallback), "longer path": with("redirect_uri", "https://evil.example/cb/../x"), "case": with("redirect_uri", "https://EVIL.example/cb"),
		"another resource": with("resource", "https://other.example/mcp"), "client of another address": func() url.Values { q := with("client_id", other); return q }(),
		"repeated": {"client_id": {client, client}},
	} {
		for _, b := range []*browserTest{nil, ana} {
			w := f.request(b, "GET", "/authorize?"+q.Encode(), "", "", "")
			if w.Code != 400 || w.Header().Get("Location") != "" {
				t.Errorf("%s: %d to %q", name, w.Code, w.Header().Get("Location"))
			}
		}
	}
	// A valid request of somebody signed out goes to our own sign-in, and back.
	q := agentQuery(client, "https://evil.example/cb")
	q.Set("resource", issuer+"/mcp")
	w := f.request(nil, "GET", "/authorize?"+q.Encode(), "", "", "")
	status(t, w, 303)
	next, _ := url.Parse(w.Header().Get("Location"))
	if next.IsAbs() || next.Path != "/login" || localNext(next.Query().Get("next")) != "/authorize?"+q.Encode() {
		t.Fatalf("%s", next)
	}
	// The person reads why, on a page.
	r := httptest.NewRequest("GET", issuer+"/authorize?"+with("client_id", secret(32)).Encode(), nil)
	r.Header.Set("Accept", "text/html")
	page := httptest.NewRecorder()
	f.handler.ServeHTTP(page, r)
	if page.Code != 400 || !strings.Contains(page.Body.String(), "Adicione o conector de novo") {
		t.Fatalf("%d %s", page.Code, page.Body)
	}
}

// Impersonation and mix-up: what one agent was given is useless to another.
func TestAgentCodesAndTokensBelongToOneClient(t *testing.T) {
	f, ana, _ := team(t)
	claude, muse := f.registerAgent(t, "", "Claude", claudeCallback), f.registerAgent(t, "", "Claude", museCallback)
	grant := f.approves(t, ana, "", claude, claudeCallback, everything)
	with := func(v url.Values, pairs ...string) url.Values {
		out := url.Values{}
		for k, x := range v {
			out[k] = slices.Clone(x)
		}
		for i := 0; i < len(pairs); i += 2 {
			out.Set(pairs[i], pairs[i+1])
		}
		return out
	}
	for name, v := range map[string]url.Values{
		"another client": with(grant, "client_id", muse), "another client and its address": with(grant, "client_id", muse, "redirect_uri", museCallback),
		"another address": with(grant, "redirect_uri", museCallback), "another proof": with(grant, "code_verifier", strings.Repeat("x", 43)), "mm": with(grant, "client_id", appClient),
	} {
		if w := f.agentToken("", v); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_grant") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	errorCode(t, f.agentToken("", with(grant, "resource", "https://other.example/mcp")), 400, "invalid_target")
	errorCode(t, f.agentToken("", with(grant, "client_secret", "x")), 400, "invalid_request")
	w := f.agentToken("", with(grant, "resource", issuer+"/mcp"))
	status(t, w, 200)
	tokens := parse[map[string]any](t, w)
	if tokens["scope"] != "megamind" || tokens["token_type"] != "Bearer" || tokens["expires_in"] != float64(3600) || tokens["id_token"] != nil {
		t.Fatalf("%v", tokens)
	}
	errorCode(t, f.agentToken("", grant), 400, "invalid_grant") // once
	f.tool(t, access(tokens), "empresas", nil)
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {claude}, "refresh_token": {tokens["refresh_token"].(string)}}
	errorCode(t, f.agentToken("", with(refresh, "client_id", muse)), 400, "invalid_grant")
	f.tool(t, access(tokens), "empresas", nil) // somebody else's try ends nothing

	// Nothing usable is on disk.
	for _, table := range []string{"access_tokens", "refresh_tokens"} {
		if count(f.s.readDB, `SELECT count(*) FROM `+table+` WHERE hash IN (?,?)`, tokens["access_token"], tokens["refresh_token"]) != 0 {
			t.Fatal("a token is stored as it is")
		}
	}
	// Renewal: new tokens, one every 10 seconds, 90 days from the last use.
	f.clock.Add(24 * 3600)
	next := parse[map[string]any](t, f.agentToken("", refresh))
	if next["refresh_token"] == nil || next["refresh_token"] == tokens["refresh_token"] || access(next) == access(tokens) {
		t.Fatalf("%v", next)
	}
	if left := count(f.s.readDB, `SELECT expires_at FROM agent_connections`) - int(f.clock.Load()); left != 90*24*3600 {
		t.Fatalf("the connection lasts %d s", left)
	}
	renewed := with(refresh, "refresh_token", next["refresh_token"].(string))
	if w := f.agentToken("", renewed); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("%d", w.Code)
	}
	f.tool(t, access(next), "empresas", nil)
	// A spent one means a copy: the connection ends, for whoever holds it.
	errorCode(t, f.agentToken("", refresh), 400, "invalid_grant")
	status(t, f.mcpRaw("/mcp", access(next), "ping", nil), 401)
	f.clock.Add(11)
	errorCode(t, f.agentToken("", renewed), 400, "invalid_grant")

	// A client that asked for no renewal lives an hour.
	w = f.request(nil, "POST", "/register", "", "application/json", `{"redirect_uris":["`+claudeCallback+`"]}`)
	status(t, w, 201)
	short := parse[map[string]any](t, f.agentToken("", f.approves(t, ana, "", parse[map[string]any](t, w)["client_id"].(string), claudeCallback, everything)))
	if short["refresh_token"] != nil {
		t.Fatal("a refresh token nobody asked for")
	}
	f.tool(t, access(short), "empresas", nil)
	f.clock.Add(3601)
	status(t, f.mcpRaw("/mcp", access(short), "ping", nil), 401)
}

func TestAgentRegistrationLimits(t *testing.T) {
	f, ana, _ := team(t)
	f.s.Close()
	c := f.s.Config
	c.Machines = macOf(t, "ana@example.com")
	f.open(t, c)
	for _, bad := range []string{`{}`, `{"redirect_uris":[]}`, `[]`, `{"redirect_uris":["` + claudeCallback + `"],"token_endpoint_auth_method":"client_secret_post"}`,
		`{"redirect_uris":["` + claudeCallback + `"],"response_types":["token"]}`, `{"redirect_uris":["` + claudeCallback + `"],"grant_types":["client_credentials"]}`,
		registration("x", slices.Repeat([]string{claudeCallback}, 9)...), registration("x", claudeCallback) + "{}"} {
		status(t, f.request(nil, "POST", "/register", "", "application/json", bad), 400)
	}
	f.s.agentRate = minuteRate{}
	register := func(prefix, ip string) *httptest.ResponseRecorder {
		return f.request(&browserTest{ip: ip}, "POST", prefix+"/register", "", "application/json", registration("x", claudeCallback))
	}
	id := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		status(t, w, 201)
		return parse[map[string]any](t, w)["client_id"].(string)
	}
	exists := func(client string) bool {
		return count(f.s.readDB, `SELECT count(*) FROM agent_clients WHERE id=?`, client) == 1
	}
	kept := id(register("", "192.0.2.1"))
	status(t, f.agentToken("", f.approves(t, ana, "", kept, claudeCallback, everything)), 200)
	opened := id(register("", "192.0.2.1"))
	f.asks(t, ana, "", agentQuery(opened, claudeCallback))
	oldest, personal := id(register("", "192.0.2.1")), id(register("/pessoal", "192.0.2.1"))
	// 200 wait at most: the oldest leaves, never one in use or on somebody's
	// screen, nor one of the other address.
	for i := range 200 {
		id(register("", "192.0.2."+strconv.Itoa(10+i/10)))
	}
	if !exists(kept) || !exists(opened) || exists(oldest) || !exists(personal) {
		t.Fatal("the wrong registration left")
	}
	if n := count(f.s.readDB, `SELECT count(*) FROM agent_clients WHERE connector='agents'`); n != 201 {
		t.Fatalf("%d registrations", n)
	}
	for range 20 {
		id(register("/pessoal", "192.0.2.2"))
	}
	if n := count(f.s.readDB, `SELECT count(*) FROM agent_clients WHERE connector='personal'`); n != 20 || exists(personal) {
		t.Fatalf("%d registrations of the other address", n)
	}
	// 20 a minute from one address, counted for each connector.
	if w := register("/pessoal", "192.0.2.2"); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("%d", w.Code)
	}
	id(register("", "192.0.2.2"))
	// An unused one is forgotten after an hour; one in use is not.
	unused := id(register("", "192.0.2.3"))
	f.clock.Add(clientAge + 1)
	status(t, f.request(ana, "GET", "/authorize?"+agentQuery(unused, claudeCallback).Encode(), "", "", ""), 400)
	f.asks(t, ana, "", agentQuery(kept, claudeCallback))
	f.s.cleanup()
	if exists(unused) || !exists(kept) {
		t.Fatal("cleanup of registrations")
	}
	// Open pages: 20 for each client, 30 for each browser.
	for range 19 {
		f.asks(t, ana, "", agentQuery(kept, claudeCallback))
	}
	errorCode(t, f.request(ana, "GET", "/authorize?"+agentQuery(kept, claudeCallback).Encode(), "", "", ""), 429, "temporarily_unavailable")
	second := id(register("", "192.0.2.4"))
	for range 10 {
		f.asks(t, ana, "", agentQuery(second, claudeCallback))
	}
	errorCode(t, f.request(ana, "GET", "/authorize?"+agentQuery(second, claudeCallback).Encode(), "", "", ""), 429, "temporarily_unavailable")
	again := f.signIn(t, "ana@example.com")
	f.asks(t, again, "", agentQuery(second, claudeCallback))
	// 900 in all, and 124 of the other address, which one does not take from
	// the other.
	fill := func(client string, n int) {
		f.s.write(func(tx *sql.Tx) {
			exec(tx, `DELETE FROM authorize_consents`)
			for i := range n {
				k := client + strconv.Itoa(i)
				exec(tx, `INSERT INTO agent_clients SELECT ?,connector,name,redirects,refresh,created_at FROM agent_clients WHERE id=? ON CONFLICT DO NOTHING`, k, client)
				exec(tx, `INSERT INTO authorize_consents SELECT ?,hash,account,?,'','','','',? FROM browser_sessions WHERE hash<>? LIMIT 1`, hash(k), k, f.s.unix()+900, hash(again.session.Value))
			}
		})
	}
	own := id(register("/pessoal", "192.0.2.5"))
	fill(second, 900)
	errorCode(t, f.request(again, "GET", "/authorize?"+agentQuery(second, claudeCallback).Encode(), "", "", ""), 429, "temporarily_unavailable")
	f.asks(t, again, "/pessoal", agentQuery(own, claudeCallback))
	fill(own, 124)
	errorCode(t, f.request(again, "GET", "/pessoal/authorize?"+agentQuery(own, claudeCallback).Encode(), "", "", ""), 429, "temporarily_unavailable")
	f.asks(t, again, "", agentQuery(second, claudeCallback))
}

func TestAgentDiscovery(t *testing.T) {
	f := newFixture(t)
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", issuer+path, nil)
		r.Host = "other.example"
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	check := func(path string, want map[string]any) {
		t.Helper()
		w := get(path)
		status(t, w, 200)
		got := parse[map[string]any](t, w)
		for k, v := range want {
			if jsonText(got[k]) != jsonText(v) {
				t.Errorf("%s %s = %v, want %v", path, k, got[k], v)
			}
		}
	}
	server := map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "registration_endpoint": issuer + "/register",
		"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}, "authorization_response_iss_parameter_supported": true}
	check("/.well-known/oauth-authorization-server", server)
	check("/.well-known/openid-configuration", server)
	check("/.well-known/oauth-protected-resource/mcp", map[string]any{"resource": issuer + "/mcp", "authorization_servers": []string{issuer}})
	w := get("/mcp")
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != `Bearer resource_metadata="`+issuer+`/.well-known/oauth-protected-resource/mcp"` {
		t.Fatalf("%d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	// No Mac and no WhatsApp: the other address does not exist.
	for _, path := range []string{"/pessoal/mcp", "/pessoal/authorize", "/.well-known/oauth-protected-resource/pessoal/mcp", "/.well-known/oauth-authorization-server/pessoal"} {
		status(t, get(path), 404)
	}
	// Addresses kept from before (the pilots), on another host and path.
	f.s.Close()
	c := f.s.Config
	c.MCPURL, c.PersonalMCPURL, c.Machines = "https://old.example/megamind/mcp", "https://old.example/pessoal/mcp", macOf(t, "ana@example.com")
	f.open(t, c)
	check("/.well-known/oauth-protected-resource/megamind/mcp", map[string]any{"resource": "https://old.example/megamind/mcp", "authorization_servers": []string{issuer}})
	check("/.well-known/oauth-protected-resource/pessoal/mcp", map[string]any{"resource": "https://old.example/pessoal/mcp", "authorization_servers": []string{issuer + "/pessoal"}})
	check("/.well-known/oauth-authorization-server/pessoal", map[string]any{"issuer": issuer + "/pessoal", "token_endpoint": issuer + "/pessoal/token"})
	check("/.well-known/openid-configuration/pessoal", map[string]any{"issuer": issuer + "/pessoal"})
	for _, path := range []string{"/megamind/mcp", "/pessoal/mcp"} {
		if w := get(path); w.Code != 401 || w.Header().Get("WWW-Authenticate") != `Bearer resource_metadata="https://old.example/.well-known/oauth-protected-resource`+path+`"` {
			t.Fatalf("%s: %d %q", path, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	status(t, get("/mcp"), 404)
	status(t, get("/megamind/pessoal/mcp"), 404)
	for _, bad := range []string{"http://a.example/mcp", "https://a.example/mcp?", "https://a.example/mcp?q=x", "https://a.example/mcp#", "https://a.example/../mcp", "https://a.example/a%2fb/mcp", "https://a.example/other", "https://a.example/api/acme/mcp"} {
		t.Run(bad, func(t *testing.T) {
			t.Setenv("MEGAMIND_URL", issuer)
			t.Setenv("MEGAMIND_MCP_URL", bad)
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "MEGAMIND_MCP_URL") {
				t.Fatalf("%v", err)
			}
		})
	}
}

// The endpoint: who may call it, and the shapes it refuses.
func TestAgentEndpoint(t *testing.T) {
	f, ana, _ := team(t)
	token, _ := f.connects(t, ana, "Muse", museCallback, everything)
	raw := func(change func(*http.Request), body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", issuer+"/mcp", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		change(r)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	const ping = `{"jsonrpc":"2.0","id":"a","method":"ping"}`
	same := func(*http.Request) {}
	if w := raw(same, ping); w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"a"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	status(t, raw(func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, ping), 403)
	status(t, raw(func(r *http.Request) { r.Header.Set("Origin", issuer) }, ping), 200)
	status(t, raw(func(r *http.Request) { r.Header.Add("Authorization", "Bearer x") }, ping), 401)
	status(t, raw(func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, ping), 415)
	status(t, raw(func(r *http.Request) { r.Header.Set("MCP-Protocol-Version", "1999-01-01") }, ping), 400)
	status(t, raw(func(r *http.Request) { r.Method = "GET" }, ""), 405)
	status(t, raw(same, `{"jsonrpc":"2.0","method":"notifications/initialized"}`), 202)
	status(t, raw(same, `{"jsonrpc":"2.0","id":1,"method":"ping","params":"`+strings.Repeat("x", 512<<10)+`"}`), 400)
	for body, code := range map[string]int{"{": -32700, "[]": -32600, `{"jsonrpc":"1.0","id":1,"method":"ping"}`: -32600, `{"jsonrpc":"2.0","id":{},"method":"ping"}`: -32600, `{"jsonrpc":"2.0","id":1,"method":"nope"}`: -32601,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`: -32602, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`: -32602} {
		w := raw(same, body)
		status(t, w, 200)
		if e := parse[rpcReply](t, w).Error; e == nil || e.Code != code {
			t.Errorf("%s: %s", body, w.Body)
		}
	}
	for _, v := range []string{"2025-03-26", "2025-06-18"} {
		var init struct {
			ProtocolVersion, Instructions string
			Capabilities                  struct {
				Resources    map[string]any
				Extensions   map[string]any
				Experimental struct {
					Megamind struct {
						Empresas map[string]struct {
							Label    string
							Features []string
						}
					}
				}
			}
		}
		if err := json.Unmarshal(f.mcp(t, token, "initialize", map[string]any{"protocolVersion": v}).Result, &init); err != nil || init.ProtocolVersion != v {
			t.Fatalf("%+v %v", init, err)
		}
		if e := init.Capabilities.Experimental.Megamind.Empresas; len(e) != 2 || len(e["acme"].Features) == 0 || init.Capabilities.Extensions[skillsExtension] == nil || init.Capabilities.Resources == nil {
			t.Fatalf("%+v", init.Capabilities)
		}
		if !strings.Contains(init.Instructions, "get_status") || len(init.Instructions) >= 700 || strings.Contains(init.Instructions, "Duet") {
			t.Fatalf("%q", init.Instructions)
		}
	}
	// Four calls at once for a connection, and 32 in all.
	var release []func()
	for range agentCallsEach {
		done, _ := f.s.agentCalls.take(count1(f, `SELECT family FROM agent_connections`))
		release = append(release, done)
	}
	f.refused(t, token, "list_projects", nil, "Limite de chamadas simultâneas")
	other, _ := f.connects(t, ana, "Other", claudeCallback, everything)
	f.tool(t, other, "empresas", nil)
	for i := range agentCallsAll - agentCallsEach {
		done, _ := f.s.agentCalls.take("x" + strconv.Itoa(i/4))
		release = append(release, done)
	}
	f.refused(t, other, "list_projects", nil, "Limite global")
	for _, done := range release {
		done()
	}
	f.tool(t, token, "empresas", nil)
}

func count1(f *fixture, q string) (v string) { scan(f.s.readDB.QueryRow(q), &v); return }
