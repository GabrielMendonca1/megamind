package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const mine = "15774caf-5917-46b3-b080-ded2f0ea15fc"
const other = "e80c050a-9a7d-4f68-8138-10de344eaf33"

func TestHTTPTools(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer api" {
			t.Error("local API bearer missing")
			w.WriteHeader(401)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/sessions/" + mine:
			fmt.Fprintf(w, `{"session_id":%q,"company":"blue"}`, mine)
		case "GET /v1/sessions/" + other:
			fmt.Fprintf(w, `{"session_id":%q}`, other)
		case "GET /v1/sessions/" + mine + "/context/static":
			io.WriteString(w, `{"hash":"one","text":"static context"}`)
		case "POST /v1/onboard/apply":
			var args map[string]any
			if json.NewDecoder(r.Body).Decode(&args) != nil || args["plan_id"] != "plan" || args["approved_by_user"] != nil {
				t.Errorf("apply forwarded %v", args)
			}
			io.WriteString(w, `{"applied":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer local.Close()
	hubs := map[string]*httptest.Server{}
	for _, company := range []string{"red", "blue"} {
		hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "Bearer device-"+company || (r.Header.Get("MCP-Protocol-Version") == "2025-06-18" && r.Header.Get("X-Megamind-Surface") != "v8") {
				t.Error("wrong hub path, bearer or surface")
			}
			var req struct {
				Method string
				Params struct {
					Name      string
					Arguments map[string]any
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if req.Method == "tools/list" {
				names := []string{"delegate", "fetch"}
				if company == "blue" {
					names = []string{"status", "task"}
				}
				var tools []object
				for _, name := range names {
					tools = append(tools, tool(name, name, object{}))
				}
				io.WriteString(w, string(success(object{"tools": tools}).wire(raw(1))))
				return
			}
			if req.Method != "tools/call" || req.Params.Arguments["session_id"] != mine || req.Params.Arguments["company"] != nil {
				t.Errorf("unexpected hub RPC: %+v", req)
			}
			text := "from " + company
			switch req.Params.Name {
			case "board":
				io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"data":{"code":"unknown_tool"}}}`)
				return
			case "task":
				if req.Params.Arguments["op"] != "board" {
					t.Errorf("unexpected task: %+v", req.Params)
				}
				text = "board from " + company
			case "fetch":
				text = "fetch from " + company
			case "status":
			case "delegate":
				if req.Params.Arguments["cross_company"] != nil {
					t.Error("cross_company reached the hub")
				}
			default:
				t.Errorf("unexpected hub tool: %q", req.Params.Name)
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":%q}]}}`, text)
		}))
		defer hub.Close()
		hubs[company] = hub
	}
	stateDir := t.TempDir()
	s := &Server{Local: Endpoint{URL: local.URL, Token: "api"}, Companies: func() []string { return []string{"red", "blue"} }, Hub: func(ctx context.Context, company, method string, params any) (Reply, error) {
		h := hubs[company]
		return CallHub(ctx, h.Client(), h.URL+"/mcp", "device-"+company, method, params)
	}, VerifyApproval: func(id, tok string) error {
		return ConsumeApproval(stateDir, id, tok)
	}, RecordApproval: func(id string) error {
		if id != "plan" {
			t.Errorf("approval for %q", id)
		}
		return nil
	}}
	rpc := func(method, params string) string {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("POST", "/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":"a","method":%q,"params":%s}`, method, params))))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"a"`) || strings.Contains(w.Body.String(), "device-") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	for _, v := range []string{"2025-06-18", "2025-03-26"} {
		if got := rpc("initialize", fmt.Sprintf(`{"protocolVersion":%q}`, v)); !strings.Contains(got, v) {
			t.Fatal(got)
		}
	}
	listed := rpc("tools/list", `{}`)
	for _, tool := range []string{"status", "delegate", "board", "fetch", "onboard_plan", "onboard_apply", "onboard_undo", "context_static", "context_delta", "local_list", "local_send", "local_read", "local_transcript"} {
		if !strings.Contains(listed, `"name":"`+tool+`"`) {
			t.Fatalf("missing %s in %s", tool, listed)
		}
	}
	if !strings.Contains(listed, `"company":{"description":`) {
		t.Fatal("no company property in tool list")
	}
	for _, tc := range []struct{ args, want string }{
		{`{"session_id":"` + mine + `"}`, "from blue"},
		{`{"session_id":"` + mine + `","company":"red"}`, "from red"},
		{`{"session_id":"` + other + `"}`, "ambiguous_company"},
		{`{"session_id":"a50ffaca-67a1-4896-80da-80cb1ef46d82","company":"red"}`, "session_closed"},
	} {
		got := rpc("tools/call", `{"name":"status","arguments":`+tc.args+`}`)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("want %q: %s", tc.want, got)
		}
		if tc.want == "ambiguous_company" && (!strings.Contains(got, "blue") || !strings.Contains(got, "red")) {
			t.Fatal(got)
		}
	}
	audited := 0
	s.Audit = func(event string, f map[string]any) { audited++ }
	if got := rpc("tools/call", `{"name":"delegate","arguments":{"session_id":"`+mine+`","company":"red"}}`); !strings.Contains(got, "cross_company_unconfirmed") {
		t.Fatalf("crossing companies without confirmation: %s", got)
	}
	if got := rpc("tools/call", `{"name":"delegate","arguments":{"session_id":"`+mine+`","company":"red","cross_company":"red"}}`); !strings.Contains(got, "from red") || audited != 1 {
		t.Fatalf("confirmed crossing: %s (audited %d)", got, audited)
	}

	for name, want := range map[string]string{"board": "board from blue", "fetch": "fetch from red"} {
		args := object{"session_id": mine}
		if name == "fetch" {
			args["company"] = "red"
		}
		if got := rpc("tools/call", string(raw(object{"name": name, "arguments": args}))); !strings.Contains(got, want) {
			t.Fatal(got)
		}
	}
	if got := rpc("tools/call", `{"name":"context_static","arguments":{"session_id":"`+mine+`"}}`); !strings.Contains(got, "static context") {
		t.Fatal(got)
	}
	tok, err := IssueApproval(stateDir, "plan")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ fields, want string }{
		{"", "approval_required"},
		{`,"approved_by_user":false`, "approval_required"},
		{`,"approved_by_user":true`, "approval_required"},
		{`,"approval_token":"forged-token-0000000000"`, "approval_required"},
		{`,"approval_token":"` + tok + `"`, "applied"},
		{`,"approval_token":"` + tok + `"`, "approval_required"}, // single-use
	} {
		if got := rpc("tools/call", `{"name":"onboard_apply","arguments":{"plan_id":"plan"`+tc.fields+`}}`); !strings.Contains(got, tc.want) {
			t.Fatalf("fields=%s want %q got %s", tc.fields, tc.want, got)
		}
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
			if req.Method == "initialize" {
				io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`)
				return
			}
			if req.Method != "tools/call" || req.Params.Arguments["session_id"] != id {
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
		done <- RunStdio(ctx, Endpoint{URL: daemon.URL, Token: "api-secret"}, Session{Harness: "codex", CWD: "/my/cwd", PID: 123}, in, out)
	}()
	defer in.Close()
	reader := bufio.NewReader(clientOut)
	for _, wire := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"context_static"}}`} {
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
