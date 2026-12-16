package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEvents is the site's personal event log.
type fakeEvents struct {
	mu      sync.Mutex
	events  []feedEvent
	pruned  int64
	changed chan struct{}
}

func (f *fakeEvents) add(kind, session string) {
	f.mu.Lock()
	seq := int64(len(f.events)) + 1 + f.pruned
	f.events = append(f.events, feedEvent{Seq: seq, Kind: kind, At: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Data: map[string]any{"session_id": session, "label": "agent \x1b[31m", "harness": "pi", "state": "idle", "device": "mac"}})
	close(f.changed)
	f.changed = make(chan struct{})
	f.mu.Unlock()
}

func (f *fakeEvents) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer site-access" {
		w.WriteHeader(401)
		return
	}
	q := r.URL.Query()
	wait, _ := strconv.Atoi(q.Get("wait"))
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	for {
		f.mu.Lock()
		head := f.pruned + int64(len(f.events))
		out := feedPage{Events: []feedEvent{}, Cursor: head}
		changed := f.changed
		if q.Get("after") != "" {
			after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
			if after < f.pruned {
				after, out.Truncated = f.pruned, true
			}
			out.Cursor = after
			for _, e := range f.events {
				if e.Seq > after {
					out.Events = append(out.Events, e)
					out.Cursor = e.Seq
				}
			}
		}
		f.mu.Unlock()
		if len(out.Events) > 0 || q.Get("after") == "" || time.Now().After(deadline) {
			json.NewEncoder(w).Encode(out)
			return
		}
		select {
		case <-changed:
		case <-time.After(time.Until(deadline)):
		case <-r.Context().Done():
			return
		}
	}
}

type eventsHarness struct {
	t       *testing.T
	base    string
	tok     tokens
	client  *http.Client
	events  *fakeEvents
	session string
	handler http.Handler
}

// newEventsHarness: a broker with only the account (personal area) linked.
func newEventsHarness(t *testing.T) *eventsHarness {
	arca := makeHub(t, "arca")
	cfgJSON, _ := json.Marshal([]company{arca.company})
	site := &fakeSite{}
	events := &fakeEvents{changed: make(chan struct{})}
	siteHandler := site.serve(t)
	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/me/personal/events" {
			events.serve(w, r)
			return
		}
		siteHandler(w, r)
	}))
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
	t.Setenv("BROKER_LOOPBACK_REDIRECTS", "1")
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
	// Claude Code registers a loopback callback.
	const loopback = "http://localhost:38765/callback"
	do(t, browser, "POST", base+"/oauth/register", "application/json", "", `{"client_name":"x","redirect_uris":["http://evil.example/callback"],"token_endpoint_auth_method":"none"}`).expect(t, 400)
	reg := jsonAs[registered](t, do(t, browser, "POST", base+"/oauth/register", "application/json", "", `{"client_name":"Claude Code","redirect_uris":["`+loopback+`"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"]}`).expect(t, 201).body)
	auth := url.Values{"client_id": {reg.ID}, "redirect_uri": {loopback}, "resource": {base + "/mcp"}, "state": {"s"}, "code_challenge": {pkce}, "code_challenge_method": {"S256"}, "response_type": {"code"}}
	page := get(getLocation(t, get(base+"/oauth/authorize?"+auth.Encode()))).expect(t, 200)
	field := func(name string) string {
		m := regexp.MustCompile(`name="` + name + `" value="([^" ]+)"`).FindSubmatch(page.body)
		if m == nil {
			t.Fatalf("missing %s", name)
		}
		return string(m[1])
	}
	action := url.Values{"flow": {field("flow")}, "csrf": {field("csrf")}, "company": {accountLinkID}}
	siteAuth := getLocation(t, post("/oauth/companies", action))
	back := getLocation(t, do(t, &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, "GET", siteAuth, "", "", "").expect(t, 303))
	get(getLocation(t, get(back)))
	action.Del("company")
	action.Set("action", "confirm")
	target, _ := url.Parse(getLocation(t, post("/oauth/companies", action)))
	code := url.Values{"grant_type": {"authorization_code"}, "code": {target.Query().Get("code")}, "client_id": {reg.ID}, "redirect_uri": {loopback}, "resource": {base + "/mcp"}, "code_verifier": {verifier}}
	tok := jsonAs[tokens](t, post("/oauth/token", code).expect(t, 200).body)
	return &eventsHarness{t: t, base: base, tok: tok, client: browser, events: events, session: "01a27f30-61e9-739e-b2aa-0f82665c296b", handler: ingress}
}

var rpcSeq int

// modern sends one 2026-07-28 request with the transport headers.
func (h *eventsHarness) modern(method string, params map[string]any, headers map[string]string) (int, map[string]any) {
	h.t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": modernProtocol, "io.modelcontextprotocol/clientInfo": map[string]string{"name": "test", "version": "1"}}
	rpcSeq++
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": rpcSeq, "method": method, "params": params})
	req, _ := http.NewRequest("POST", h.base+"/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+h.tok.Access)
	req.Header.Set("MCP-Protocol-Version", modernProtocol)
	req.Header.Set("Mcp-Method", method)
	if name, ok := params["name"].(string); ok {
		req.Header.Set("Mcp-Name", name)
	}
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func errorCode(out map[string]any) float64 {
	e, _ := out["error"].(map[string]any)
	code, _ := e["code"].(float64)
	return code
}

func TestEventsModernProtocolAndPoll(t *testing.T) {
	h := newEventsHarness(t)
	// Discover announces the extension; the legacy handshake is unchanged.
	status, out := h.modern("server/discover", nil, nil)
	result, _ := out["result"].(map[string]any)
	ext := result["capabilities"].(map[string]any)["extensions"].(map[string]any)[eventsExtension].(map[string]any)
	if status != 200 || result["resultType"] != "complete" || ext["listChanged"] != true || !strings.Contains(string(mustJSON(result["supportedVersions"])), modernProtocol) {
		t.Fatalf("%d %v", status, out)
	}
	legacy := do(t, h.client, "POST", h.base+"/mcp", "application/json", h.tok.Access, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-ai","version":"1"}}}`).expect(t, 200)
	if bytes.Contains(legacy.body, []byte(eventsExtension)) || !bytes.Contains(legacy.body, []byte(`"protocolVersion":"2025-06-18"`)) {
		t.Fatalf("legacy initialize changed: %s", legacy.body)
	}
	// Header validation.
	if status, out := h.modern("server/discover", nil, map[string]string{"Mcp-Method": "tools/list"}); status != 400 || errorCode(out) != codeHeaderMismatch {
		t.Fatalf("%d %v", status, out)
	}
	if status, out := h.modern("events/poll", map[string]any{"name": "megamind.session.turn_finished"}, map[string]string{"Mcp-Name": "x"}); status != 400 || errorCode(out) != codeHeaderMismatch {
		t.Fatalf("%d %v", status, out)
	}
	if status, out := h.modern("events/foo", nil, nil); status != 404 || errorCode(out) != -32601 {
		t.Fatalf("%d %v", status, out)
	}
	// Tools on the modern era carry resultType.
	_, tools := h.modern("tools/list", nil, nil)
	if tools["result"].(map[string]any)["resultType"] != "complete" || !strings.Contains(string(mustJSON(tools)), awaitToolName) {
		t.Fatalf("%v", tools)
	}
	_, list := h.modern("events/list", nil, nil)
	types := list["result"].(map[string]any)["events"].([]any)
	if len(types) != 1 || types[0].(map[string]any)["name"] != "megamind.session.turn_finished" {
		t.Fatalf("%v", list)
	}
	// Errors.
	for _, c := range []struct {
		params map[string]any
		code   float64
	}{
		{map[string]any{"name": "megamind.nope"}, codeNotFound},
		{map[string]any{"name": "megamind.session.turn_finished", "arguments": map[string]any{"x": 1}}, -32602},
		{map[string]any{"name": "megamind.session.turn_finished", "arguments": map[string]any{"empresa": "omni"}}, codeForbidden},
		{map[string]any{"name": "megamind.session.turn_finished", "arguments": map[string]any{"session_id": "arca:abc"}}, codeForbidden},
		{map[string]any{"name": "megamind.session.turn_finished", "cursor": "garbage"}, -32602},
	} {
		if _, out := h.modern("events/poll", c.params, nil); errorCode(out) != c.code {
			t.Fatalf("%v: %v", c.params, out)
		}
	}
	if _, out := h.modern("events/subscribe", map[string]any{"name": "megamind.session.turn_finished"}, nil); errorCode(out) != codeUnsupported {
		t.Fatalf("%v", out)
	}
	// Poll: null cursor starts from now.
	h.events.add("session.turn_finished", "old-session")
	poll := func(cursor any, args map[string]any) map[string]any {
		t.Helper()
		_, out := h.modern("events/poll", map[string]any{"name": "megamind.session.turn_finished", "cursor": cursor, "arguments": args}, nil)
		r, ok := out["result"].(map[string]any)
		if !ok {
			t.Fatalf("%v", out)
		}
		return r
	}
	first := poll(nil, map[string]any{"session_id": h.session})
	if len(first["events"].([]any)) != 0 || first["nextPollMs"].(float64) < 1000 {
		t.Fatalf("%v", first)
	}
	h.events.add("session.status", h.session)
	h.events.add("session.turn_finished", "other")
	h.events.add("session.turn_finished", h.session)
	got := poll(first["cursor"], map[string]any{"session_id": h.session})
	evs := got["events"].([]any)
	if len(evs) != 1 {
		t.Fatalf("%v", got)
	}
	ev := evs[0].(map[string]any)
	data := ev["data"].(map[string]any)
	if ev["eventId"] != "pessoal:4" || ev["name"] != "megamind.session.turn_finished" || data["session_id"] != h.session || data["origem"] != "pessoal" || strings.ContainsRune(data["label"].(string), 0x1b) {
		t.Fatalf("%v", ev)
	}
	if again := poll(got["cursor"], nil); len(again["events"].([]any)) != 0 {
		t.Fatalf("redelivered: %v", again)
	}
	// Truncated: the source pruned past the cursor.
	h.events.mu.Lock()
	h.events.pruned, h.events.events = 10, nil
	h.events.mu.Unlock()
	if tr := poll(got["cursor"], nil); tr["truncated"] != true {
		t.Fatalf("%v", tr)
	}
}

func TestEventsStreamAndAwaitTool(t *testing.T) {
	h := newEventsHarness(t)
	params := map[string]any{"name": "megamind.session.turn_finished", "arguments": map[string]any{"session_id": "pessoal:" + h.session},
		"heartbeatMs": 5000, "_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": modernProtocol}}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 77, "method": "events/stream", "params": params})
	req, _ := http.NewRequest("POST", h.base+"/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.tok.Access)
	req.Header.Set("MCP-Protocol-Version", modernProtocol)
	req.Header.Set("Mcp-Method", "events/stream")
	req.Header.Set("Mcp-Name", "megamind.session.turn_finished")
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
	frames := make(chan map[string]any, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m map[string]any
				_ = json.Unmarshal([]byte(data), &m)
				frames <- m
			}
		}
		close(frames)
	}()
	next := func(method string) map[string]any {
		t.Helper()
		for {
			select {
			case f, ok := <-frames:
				if !ok {
					t.Fatalf("stream closed waiting for %s", method)
				}
				if f["method"] == method {
					p := f["params"].(map[string]any)
					if p["_meta"].(map[string]any)["io.modelcontextprotocol/subscriptionId"].(float64) != 77 {
						t.Fatalf("subscription id: %v", f)
					}
					return p
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("no %s", method)
			}
		}
	}
	active := next("notifications/events/active")
	if active["heartbeatMs"].(float64) != 5000 {
		t.Fatalf("%v", active)
	}
	time.Sleep(200 * time.Millisecond)
	began := time.Now()
	h.events.add("session.turn_finished", "other")
	h.events.add("session.turn_finished", h.session)
	ev := next("notifications/events/event")
	if ev["data"].(map[string]any)["session_id"] != h.session || ev["cursor"] == nil || time.Since(began) > 3*time.Second {
		t.Fatalf("%v after %v", ev, time.Since(began))
	}
	if hb := next("notifications/events/heartbeat"); hb["cursor"] == nil {
		t.Fatalf("%v", hb)
	}

	// The Duet bridge: a held tool call that returns on the event.
	go func() {
		time.Sleep(500 * time.Millisecond)
		h.events.add("session.turn_finished", h.session)
	}()
	call := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"aguardar_evento","arguments":{"session_id":"` + h.session + `","timeout_s":10}}}`
	began = time.Now()
	out := do(t, h.client, "POST", h.base+"/mcp", "application/json", h.tok.Access, call).expect(t, 200)
	if !bytes.Contains(out.body, []byte(`"expirou":false`)) || !bytes.Contains(out.body, []byte(h.session)) || time.Since(began) > 5*time.Second {
		t.Fatalf("%s after %v", out.body, time.Since(began))
	}
	expired := do(t, h.client, "POST", h.base+"/mcp", "application/json", h.tok.Access, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"aguardar_evento","arguments":{"session_id":"nada","timeout_s":1}}}`).expect(t, 200)
	if !bytes.Contains(expired.body, []byte(`"expirou":true`)) {
		t.Fatalf("%s", expired.body)
	}
}

func mustJSON(v any) []byte { raw, _ := json.Marshal(v); return raw }

// TestStagingServer runs the broker with test sources for an external client
// (fast-agent): BROKER_STAGING_ADDR=127.0.0.1:8791 go test -run TestStagingServer.
// It writes the bearer token to $BROKER_STAGING_TOKEN, serves the broker over
// plain HTTP at <addr>/megamind/mcp and takes POST /emit?kind=&session= at
// <addr>/emit to append a personal event, until BROKER_STAGING_SECONDS pass.
func TestStagingServer(t *testing.T) {
	addr := os.Getenv("BROKER_STAGING_ADDR")
	if addr == "" {
		t.Skip("staging only")
	}
	h := newEventsHarness(t)
	mux := http.NewServeMux()
	mux.Handle("/megamind/", h.handler)
	mux.HandleFunc("POST /emit", func(w http.ResponseWriter, r *http.Request) {
		h.events.add(r.URL.Query().Get("kind"), r.URL.Query().Get("session"))
		w.WriteHeader(204)
	})
	srv := &http.Server{Addr: addr, Handler: mux}
	go srv.ListenAndServe()
	defer srv.Close()
	if err := os.WriteFile(os.Getenv("BROKER_STAGING_TOKEN"), []byte(h.tok.Access), 0o600); err != nil {
		t.Fatal(err)
	}
	seconds, _ := strconv.Atoi(os.Getenv("BROKER_STAGING_SECONDS"))
	time.Sleep(time.Duration(max(seconds, 30)) * time.Second)
}
