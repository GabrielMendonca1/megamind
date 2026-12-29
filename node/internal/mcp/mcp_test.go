package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	mine      = "15774caf-5917-46b3-b080-ded2f0ea15fc"
	sourceRef = "ref_0123456789abcdef0123456789abcdef"
)

// The embedded catalog is an exact copy of the contract's (run
// contract/sync.sh after editing contract/mcp-tools.json).
func TestCatalogMatchesContract(t *testing.T) {
	contract, err := os.ReadFile(filepath.Join("..", "..", "..", "contract", "mcp-tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contract, catalogJSON) {
		t.Fatal("node/internal/mcp/catalog.json differs from contract/mcp-tools.json: run contract/sync.sh")
	}
}

// The size budget of what a model reads: at most 25 tools and 6k tokens
// (bytes/4) for the default list, every description under 250 characters,
// every tool fully annotated, flat strict schemas.
func TestCatalogBudget(t *testing.T) {
	listed := map[string]bool{}
	for _, tool := range CompanyTools() {
		listed[tool["name"].(string)] = true
	}
	all := toolView(caller{channels: &ChannelSession{}}, []string{"a", "b"}, listed)
	b, _ := json.Marshal(all.tools)
	if len(all.tools) > 25 || len(b)/4 > 6000 {
		t.Fatalf("tools/list: %d tools, %d tokens (bytes/4)", len(all.tools), len(b)/4)
	}
	t.Logf("full list: %d tools, %d bytes, %d tokens (bytes/4)", len(all.tools), len(b), len(b)/4)
	destructive := 0
	for _, d := range catalog {
		if len(d.Description) >= 250 {
			t.Errorf("%s: description has %d characters", d.Name, len(d.Description))
		}
		for _, k := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if _, ok := d.Annotations[k].(bool); !ok {
				t.Errorf("%s: no %s", d.Name, k)
			}
		}
		if (d.Group == "read") != (d.Annotations["readOnlyHint"] == true) {
			t.Errorf("%s: group %s with readOnlyHint %v", d.Name, d.Group, d.Annotations["readOnlyHint"])
		}
		if d.Annotations["destructiveHint"] == true {
			destructive++
		}
		if d.InputSchema["type"] != "object" || d.InputSchema["additionalProperties"] != false || d.InputSchema["anyOf"] != nil || d.InputSchema["oneOf"] != nil {
			t.Errorf("%s: schema is not a flat strict object", d.Name)
		}
		for name, p := range d.InputSchema["properties"].(map[string]any) {
			if p.(map[string]any)["type"] == nil {
				t.Errorf("%s.%s has no type", d.Name, name)
			}
			if strings.Contains(name, "session_id") || strings.Contains(name, "token") || strings.Contains(name, "secret") {
				t.Errorf("%s takes %s", d.Name, name)
			}
		}
	}
	if destructive != 1 || definition("stop_session").Annotations["destructiveHint"] != true {
		t.Fatalf("destructiveHint must mark stop_session alone (%d tools)", destructive)
	}
}

// fixture is a local API and hub pair that count their calls.
type fixture struct {
	local, hub atomic.Int64
	srv        *httptest.Server
	s          *Server
	payload    any
}

func newFixture(t *testing.T, companies []string, hubTools []string) *fixture {
	f := &fixture{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.local.Add(1)
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/sessions/" + mine:
			fmt.Fprintf(w, `{"session_id":%q,"company":"blue","hub":{"state":"mirrored"}}`, mine)
		case "GET /v1/sessions/" + mine + "/inbox":
			io.WriteString(w, `{"items":[],"cursor":""}`)
		case "GET /v1/local/sessions":
			io.WriteString(w, `{"items":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	f.s = &Server{Local: Endpoint{URL: f.srv.URL, Token: "api"}, Companies: func() []string { return companies },
		Hub: func(ctx context.Context, slug, method string, params any) (Reply, error) {
			if method == "tools/list" {
				tools := []object{}
				for _, name := range hubTools {
					tools = append(tools, object{"name": name})
				}
				return success(object{"tools": tools}), nil
			}
			f.hub.Add(1)
			p := params.(CallParams)
			var meta map[string]any
			_ = json.Unmarshal(p.Meta, &meta)
			if meta[SessionMeta] != mine || p.Arguments["session_id"] != nil || p.Arguments["company"] != nil {
				t.Errorf("hub call %s: meta %v args %v", p.Name, meta, p.Arguments)
			}
			return success(object{"content": []object{{"type": "text", "text": string(raw(f.payload))}}}), nil
		}}
	return f
}

func (f *fixture) call(t *testing.T, c caller, name string, args map[string]any) (string, bool) {
	t.Helper()
	params := CallParams{Name: name, Arguments: map[string]json.RawMessage{}}
	for k, v := range args {
		params.Arguments[k] = raw(v)
	}
	reply := f.s.dispatch(context.Background(), c, request{JSONRPC: "2.0", ID: raw(1), Method: "tools/call", Params: raw(params)})
	var r struct {
		IsError bool
		Content []struct{ Text string }
	}
	if json.Unmarshal(reply.Result, &r) != nil || len(r.Content) != 1 {
		t.Fatalf("%s: %s %s", name, reply.Result, reply.Error)
	}
	return r.Content[0].Text, r.IsError
}

// Unknown keys and wrong types fail naming the key before the local API or a
// hub sees anything.
func TestValidationBeforeAnyBackend(t *testing.T) {
	f := newFixture(t, []string{"blue"}, []string{"get_status", "search_workspace", "send_message", "start_workers"})
	c := caller{session: mine}
	f.s.view(context.Background(), c) // the list itself asks the hubs once
	f.local.Store(0)
	for _, tc := range []struct {
		name  string
		args  map[string]any
		field string
	}{
		{"search_workspace", map[string]any{"query": "x", "bogus": true}, "bogus"},
		{"search_workspace", map[string]any{}, "query"},
		{"send_message", map[string]any{"to": "@a", "body": 5}, "body"},
		{"send_message", map[string]any{"to": "@a", "body": "x", "session_id": mine}, "session_id"},
		{"get_status", map[string]any{"scope": "everything"}, "scope"},
		{"read_inbox", map[string]any{"wait_s": 51}, "wait_s"},
		{"start_workers", map[string]any{"budget_usd": "1"}, "budget_usd"},
		{"start_workers", map[string]any{"budget_usd": 1001}, "budget_usd"},
		{"start_workers", map[string]any{"sources": []any{map[string]any{"channel": "whatsapp", "ref": "5511987654321"}}}, "sources"},
		{"start_workers", map[string]any{"sources": []any{map[string]any{"channel": "telegram", "ref": sourceRef}}}, "sources"},
		{"start_workers", map[string]any{"sources": []any{map[string]any{"channel": "gmail", "ref": sourceRef, "name": "Ana"}}}, "sources"},
	} {
		text, isError := f.call(t, c, tc.name, tc.args)
		if !isError || !strings.Contains(text, `"field":"`+tc.field+`"`) {
			t.Errorf("%s %v: %s", tc.name, tc.args, text)
		}
	}
	if f.local.Load() != 0 || f.hub.Load() != 0 {
		t.Fatalf("invalid calls reached the local API %d times and hubs %d times", f.local.Load(), f.hub.Load())
	}
	// The same call, valid, reaches both.
	if text, isError := f.call(t, c, "search_workspace", map[string]any{"query": "login"}); isError || f.hub.Load() != 1 || f.local.Load() == 0 {
		t.Fatalf("valid call: %s (hub %d, local %d)", text, f.hub.Load(), f.local.Load())
	}
}

func TestUnboundConnection(t *testing.T) {
	f := newFixture(t, nil, nil)
	text, isError := f.call(t, caller{}, "list_sessions", nil)
	if !isError || !strings.Contains(text, "session_unbound") || !strings.Contains(text, "?session=") {
		t.Fatalf("unbound: %s", text)
	}
}

// The sessions the Desktop shows come apart from the others, under both the
// current and the old tool name.
func TestSessionsSplitByDesktop(t *testing.T) {
	items := `{"session_id":"a","visibility":"desktop"},{"session_id":"b","visibility":"other","opened_by":"session"},{"session_id":"c","visibility":"background"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/local/sessions" {
			io.WriteString(w, `{"items":[`+items+`]}`)
			return
		}
		fmt.Fprintf(w, `{"session_id":%q}`, mine)
	}))
	defer srv.Close()
	f := &fixture{s: &Server{Local: Endpoint{URL: srv.URL, Token: "api"}, Companies: func() []string { return nil }}}
	for _, name := range []string{"list_sessions", "local_list"} {
		text, isError := f.call(t, caller{session: mine}, name, nil)
		var out map[string][]struct {
			ID string `json:"session_id"`
		}
		if isError || json.Unmarshal([]byte(text), &out) != nil || len(out) != 2 {
			t.Fatalf("%s: %s", name, text)
		}
		if d, o := out["local_desktop"], out["local_outside_desktop"]; len(d) != 1 || d[0].ID != "a" || len(o) != 2 || o[0].ID != "b" || o[1].ID != "c" {
			t.Fatalf("%s: %s", name, text)
		}
	}
}

// Answers are stripped of empties and internal fields and capped with a note.
func TestAnswersAreStrippedAndCapped(t *testing.T) {
	f := newFixture(t, []string{"blue"}, []string{"search_workspace", "read_board"})
	items := []any{}
	for i := range 200 {
		items = append(items, object{"id": fmt.Sprint(i), "text": strings.Repeat("x", 300), "none": nil, "empty": "", "list": []any{}, "collectionId": "pb"})
	}
	f.payload = object{"hits": items, "cursor": "next"}
	text, isError := f.call(t, caller{session: mine}, "search_workspace", map[string]any{"query": "x"})
	if isError || len(text) > outputCap || !strings.Contains(text, `"truncated":"showing `) || strings.Contains(text, "null") || strings.Contains(text, `""`) || strings.Contains(text, "collectionId") {
		t.Fatalf("answer (%d chars): %.300s", len(text), text)
	}
	f.payload = object{"body": strings.Repeat("y", 40000)}
	text, _ = f.call(t, caller{session: mine}, "read_board", map[string]any{})
	if len(text) > outputCap || !strings.Contains(text, "…[+") {
		t.Fatalf("long text not cut: %d", len(text))
	}
}

// Filters: no company lists the local tools only; read_only and toolsets
// narrow; company tools need a hub that lists them; the company argument
// appears with two companies and names them.
func TestToolViews(t *testing.T) {
	local := toolView(caller{}, nil, nil)
	if len(local.tools) != 10 {
		t.Fatalf("no company: %d tools", len(local.tools))
	}
	for _, tool := range local.tools {
		props := tool["inputSchema"].(object)["properties"].(map[string]any)
		for _, p := range []string{"company", "project", "scope", "with", "where"} {
			if props[p] != nil && tool["name"] != "list_sessions" {
				t.Errorf("%s lists %s without a company", tool["name"], p)
			}
		}
	}
	hub := map[string]bool{"send_message": true, "delegate_task": true, "read_board": true}
	two := toolView(caller{}, []string{"blue", "red"}, hub)
	if !two.listed("delegate_task") || two.listed("claim_area") || two.schemas["send_message"]["properties"].(map[string]any)["company"] == nil {
		t.Fatalf("two companies: %v", two.schemas)
	}
	one := toolView(caller{}, []string{"blue"}, hub)
	if one.schemas["send_message"]["properties"].(map[string]any)["company"] != nil {
		t.Fatal("one company lists the company argument")
	}
	ro := toolView(caller{readOnly: true}, []string{"blue"}, hub)
	if ro.listed("send_message") || !ro.listed("read_board") {
		t.Fatal("read_only")
	}
	sets := toolView(caller{toolsets: map[string]bool{"board": true}}, []string{"blue"}, hub)
	if len(sets.tools) != 1 || !sets.listed("read_board") {
		t.Fatalf("toolsets=board: %d", len(sets.tools))
	}
	if strings.Contains(ro.instructions(), "send_message") || len(two.instructions()) >= 600 {
		t.Fatalf("instructions: %q", ro.instructions())
	}
}

func TestStdioSessionLifecycle(t *testing.T) {
	var id string
	closed := make(chan string, 1)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer api-secret" {
			t.Error("missing API token")
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/sessions":
			var req struct {
				SessionID    string `json:"session_id"`
				Harness, Cwd string
				PID          int
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" || req.Harness != "codex" || req.Cwd != "/my/cwd" || req.PID != 123 {
				t.Errorf("open = %+v (%v)", req, err)
			}
			id = req.SessionID
			fmt.Fprintf(w, `{"session_id":%q,"context":{"static":{"text":"hello"}}}`, id)
		case r.Method == "POST" && r.URL.Path == "/mcp":
			var req struct {
				Method string
				Params struct{ Arguments map[string]any }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if q := r.URL.Query(); q.Get("session") != id || q.Get("read_only") != "true" || q.Get("toolsets") != "read,board" {
				t.Errorf("binding = %v", q)
			}
			if req.Method == "initialize" {
				io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`)
				return
			}
			if req.Method != "tools/call" || req.Params.Arguments["session_id"] != nil {
				t.Errorf("forwarded RPC = %+v", req)
			}
			io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"hello"}]}}`)
		case r.Method == "DELETE" && r.URL.Path == "/v1/sessions/"+id:
			closed <- id
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	defer daemon.Close()
	in, clientIn := io.Pipe()
	defer clientIn.Close()
	clientOut, out := io.Pipe()
	defer clientOut.Close()
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		defer out.Close()
		done <- RunStdio(ctx, Endpoint{URL: daemon.URL, Token: "api-secret"}, Session{Harness: "codex", CWD: "/my/cwd", PID: 123, ReadOnly: true, Toolsets: "read,board"}, in, out)
	}()
	defer in.Close()
	reader := bufio.NewReader(clientOut)
	for _, wire := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_status"}}`} {
		if _, err := fmt.Fprintln(clientIn, wire); err != nil {
			t.Fatal(err)
		}
		line, err := reader.ReadString('\n')
		if err != nil || !json.Valid([]byte(line)) || strings.Contains(line, "api-secret") || !strings.Contains(line, `"result"`) {
			t.Fatalf("reply %q (%v)", line, err)
		}
	}
	clientIn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("stdio did not stop at EOF")
	}
	select {
	case <-closed:
	default:
		t.Fatal("session not closed")
	}
}

// A self-update restarts the daemon on a new port with a new token: the
// stdio connection finds it again, attaches its session under the same id,
// and the call that failed is answered.
func TestStdioFollowsRestartedDaemon(t *testing.T) {
	type daemon struct {
		srv      *httptest.Server
		attaches atomic.Int32
		token    string
	}
	start := func(token, answer string) *daemon {
		d := &daemon{token: token}
		d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				w.WriteHeader(401)
				return
			}
			switch {
			case r.URL.Path == "/v1/sessions/attach":
				d.attaches.Add(1)
				_, _ = w.Write([]byte(`{"session_id":"01000000-0000-4000-8000-0000000000aa","hub":{"state":"mirrored"}}`))
			case r.URL.Path == "/mcp":
				if r.URL.Query().Get("session") != "01000000-0000-4000-8000-0000000000aa" {
					t.Errorf("unbound call after restart: %s", r.URL)
				}
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"daemon":"` + answer + `"}}`))
			default:
				w.WriteHeader(204)
			}
		}))
		return d
	}
	first, second := start("token-a", "first"), start("token-b", "second")
	defer second.srv.Close()
	stdin, writeStdin := io.Pipe()
	stdout, writeStdout := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		defer writeStdout.Close()
		done <- RunStdio(ctx, Endpoint{URL: first.srv.URL, Token: "token-a"}, Session{Harness: "codex", CWD: "/tmp", PID: 1,
			Redial: func(context.Context) (Endpoint, bool) { return Endpoint{URL: second.srv.URL, Token: "token-b"}, true }}, stdin, writeStdout)
	}()
	out := bufio.NewScanner(stdout)
	ask := func() string {
		t.Helper()
		if _, err := writeStdin.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")); err != nil {
			t.Fatal(err)
		}
		if !out.Scan() {
			t.Fatalf("stdio: %v", out.Err())
		}
		return out.Text()
	}
	if got := ask(); !strings.Contains(got, `"first"`) {
		t.Fatalf("before the restart: %s", got)
	}
	first.srv.Close() // the daemon restarts elsewhere
	if got := ask(); !strings.Contains(got, `"second"`) {
		t.Fatalf("after the restart: %s", got)
	}
	if second.attaches.Load() != 1 {
		t.Fatalf("the session was attached %d times to the new daemon", second.attaches.Load())
	}
	writeStdin.Close()
	<-done
}
