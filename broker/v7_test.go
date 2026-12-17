package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// v7Hub mimics the hub's MCP surface: v6 schemas in tools/list, tenant flags
// in initialize and the {v7:{...}} envelope on who/read/send/reply.
type v7Hub struct {
	owner bool
	company
	mu       sync.Mutex
	features []string
	calls    []callParams
}

func newV7Hub(t *testing.T, id string, features ...string) *v7Hub {
	h := &v7Hub{company: company{ID: id, Label: strings.ToUpper(id), Prefix: "/api/" + id}, features: features}
	s := httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(s.Close)
	h.Issuer, h.MCP = s.URL, s.URL+h.Prefix+"/mcp"
	return h
}

func (h *v7Hub) last() callParams {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[len(h.calls)-1]
}

func (h *v7Hub) serve(w http.ResponseWriter, r *http.Request) {
	var rpc struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params callParams      `json:"params"`
	}
	if r.Header.Get("Authorization") != "Bearer fixture-token" || json.NewDecoder(r.Body).Decode(&rpc) != nil {
		w.WriteHeader(401)
		return
	}
	text := func(v any) any {
		raw, _ := json.Marshal(v)
		return map[string]any{"content": []map[string]string{{"type": "text", "text": string(raw)}}}
	}
	var result any
	switch rpc.Method {
	case "initialize":
		result = map[string]any{"capabilities": map[string]any{"tools": map[string]any{}, h.ID: map[string]any{"core": 6, "features": h.features}}}
	case "tools/list":
		obj := func(name string, required []string, props ...string) map[string]any {
			p := map[string]any{}
			for _, k := range props {
				p[k] = map[string]string{"type": "string"}
			}
			return map[string]any{"name": name, "inputSchema": map[string]any{"type": "object", "properties": p, "required": required, "additionalProperties": false}}
		}
		tools := []any{
			obj("read", []string{"session_id"}, "session_id", "with", "cursor", "since"),
			obj("who", []string{}, "project_id"),
			obj("space_work", []string{"session_id"}, "session_id", "goal"),
			obj("space_leave", []string{"space_id"}, "session_id", "space_id"),
			obj("space_join", []string{"space_id"}, "session_id", "space_id"),
			obj("send", []string{"session_id", "to", "body", "request_id"}, "session_id", "to", "body", "request_id", "reply_to"),
			obj("hello", []string{"session_id"}, "session_id", "project_id", "harness", "label"),
			obj("bye", []string{"session_id"}, "session_id", "summary"),
			obj("time_report", []string{"days"}, "days"),
			obj("request_create", []string{"from_session", "to", "title", "body", "request_id"}, "from_session", "to", "title", "body", "request_id"),
		}
		if h.owner {
			tools = append(tools, obj("session_open", []string{"harness", "cwd"}, "harness", "cwd"), obj("session_transcript", []string{"session_id"}, "session_id"), obj("operator_command_status", []string{"command_id"}, "command_id"))
		}
		result = map[string]any{"tools": tools}
	case "tools/call":
		h.mu.Lock()
		h.calls = append(h.calls, rpc.Params)
		h.mu.Unlock()
		args := rpc.Params.Arguments
		v7, _ := args["v7"].(map[string]any)
		switch {
		case rpc.Params.Name == "hello":
			out := map[string]any{"you": map[string]string{"handle": "@gabriel"}, "session": map[string]string{"owner_id": h.ID + "-owner"}}
			if args["follow"] != nil {
				out["follow"] = args["follow"]
			}
			result = text(out)
		case rpc.Params.Name == "space_work":
			result = map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": `{"error":{"code":"space_required","message":"Use space_join first."}}`}}}
		case rpc.Params.Name == "session_open":
			result = text(map[string]any{"command_id": "command1"})
		case rpc.Params.Name == "operator_command_status":
			result = text(map[string]any{"status": "done", "result": map[string]any{"session_id": "s1"}})
		case v7 != nil && rpc.Params.Name == "send" && !h.owner:
			result = map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": `{"error":{"code":"forbidden","message":"Acesso negado."}}`}}}
		case v7 != nil:
			out := map[string]any{"items": []any{map[string]any{"id": "abc123", "room": "megamind", "thread": "chat:root1", "to": "actor:pb:user1", "revision": 2}}}
			if v7["next"] == nil {
				out["next"] = "page2.sig"
			}
			result = text(out)
		case rpc.Params.Name == "send":
			result = text(map[string]any{"id": "msg1", "delivery": map[string]any{"session_id": args["to"]}})
		default:
			result = text(map[string]any{"items": []any{}})
		}
	default:
		w.WriteHeader(400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
}

func seedGrant(t *testing.T, b *broker, hubs ...company) string {
	t.Helper()
	conn := b.megamind()
	ctx := context.WithValue(t.Context(), connectorKey{}, conn)
	client := randomSecret()
	if _, err := b.db.Exec(`INSERT INTO clients(id,name,redirects,refresh,audience) VALUES(?,?,?,?,?)`, client, "v7 fixture", `["`+claude+`"]`, false, conn.resource()); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`INSERT INTO client_pending(client,created) VALUES(?,?)`, client, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	links := map[string]hubLink{}
	for _, c := range hubs {
		links[c.ID] = hubLink{Access: "fixture-token", Identity: b.identify(t.Context(), c, "fixture-token")}
	}
	req := httptest.NewRequestWithContext(ctx, "GET", "/oauth/hub-callback", nil)
	code, err := b.saveFlow(req, &flow{client: client, redirect: claude, challenge: pkce, links: links})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := b.redeem(ctx, client, code, claude, verifier)
	if err != nil {
		t.Fatal(err)
	}
	return tok.Access
}

func TestV7Relay(t *testing.T) {
	arca := newV7Hub(t, "arca", "collab_v7", "inbox_eligible_only")
	omni := newV7Hub(t, "omni", "collab_v7", "inbox_eligible_only")
	omni.owner = true
	b := reviewBroker(t, arca.company, omni.company)
	handler := b.handler()
	token := seedGrant(t, b, arca.company, omni.company)
	rpc := func(method string, params any) json.RawMessage {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		got := jsonAs[struct{ Result json.RawMessage }](t, w.Body.Bytes())
		if w.Code != 200 || got.Result == nil {
			t.Fatalf("MCP %s: %d %s", method, w.Code, w.Body)
		}
		return got.Result
	}
	call := func(name string, args map[string]any) (map[string]any, string, bool) {
		t.Helper()
		out := jsonAs[struct {
			Error   bool `json:"isError"`
			Content []struct{ Text string }
		}](t, rpc("tools/call", callParams{name, args}))
		var payload map[string]any
		_ = json.Unmarshal([]byte(out.Content[0].Text), &payload)
		return payload, out.Content[0].Text, out.Error
	}

	init := jsonAs[struct {
		Capabilities struct {
			Experimental struct {
				Megamind struct {
					Empresas map[string]struct{ Features []string }
				}
			}
		}
	}](t, rpc("initialize", map[string]any{"protocolVersion": newProtocol}))
	if f := init.Capabilities.Experimental.Megamind.Empresas["omni"].Features; len(f) != 2 || f[0] != "collab_v7" {
		t.Fatalf("flags do tenant não anunciadas: %+v", init)
	}

	catalog := jsonAs[struct {
		Tools []struct {
			Name        string
			InputSchema struct {
				Properties map[string]any
				Required   []string
			}
		}
	}](t, rpc("tools/list", nil))
	props := map[string]map[string]any{}
	for _, tool := range catalog.Tools {
		props[tool.Name] = tool.InputSchema.Properties
		if tool.Name == "send" && strings.Contains(strings.Join(tool.InputSchema.Required, ","), "to") {
			t.Fatalf("send v7 não exige to: %v", tool.InputSchema.Required)
		}
		if (tool.Name == "space_join" || tool.Name == "space_work") && !strings.Contains(strings.Join(tool.InputSchema.Required, ","), "session_id") {
			t.Errorf("%s deve exigir uma sessão real", tool.Name)
		}
	}
	for _, name := range []string{"space_join", "space_work"} {
		if _, text, failed := call(name, map[string]any{"empresa": "omni"}); !failed || !strings.Contains(text, "session_id") {
			t.Errorf("%s sem sessão: %s", name, text)
		}
	}
	if _, text, failed := call("space_work", map[string]any{"session_id": "omni:s1"}); !failed || !strings.Contains(text, "space_join") {
		t.Errorf("erro do space: %s", text)
	}
	for tool, keys := range map[string][]string{"read": {"view", "id", "next", "limit", "empresas"}, "who": {"session_id", "room", "next", "empresa"}, "send": {"thread", "reply_to", "parts", "refs", "repo", "empresa"}, "task": {"op", "revision", "bound_repo"}, "session_open": {"cwd"}, "session_transcript": {"session_id"}, "operator_command_status": {"command_id"}, "follow": {"kind", "on"}} {
		for _, key := range keys {
			if props[tool][key] == nil {
				t.Fatalf("%s sem %s no catálogo v7", tool, key)
			}
		}
	}

	// One tool per thing: no presence tools, no legacy read/send arguments.
	for _, name := range []string{"hello", "bye", "time_report", "chat_members"} {
		if props[name] != nil {
			t.Fatalf("%s não deveria estar no catálogo", name)
		}
	}
	for tool, keys := range map[string][]string{"read": {"with", "cursor", "since"}, "send": {"v7"}} {
		for _, key := range keys {
			if props[tool][key] != nil {
				t.Fatalf("%s ainda publica o argumento legado %s", tool, key)
			}
		}
	}
	if _, text, failed := call("hello", map[string]any{"session_id": "s1"}); !failed || !strings.Contains(text, "própria sessão") {
		t.Fatalf("hello oculto: %s", text)
	}
	t.Run("leave without a session is a person action", func(t *testing.T) {
		if _, text, failed := call("space_leave", map[string]any{"space_id": "omni:space1"}); failed || omni.last().Arguments["session_id"] != nil {
			t.Errorf("implicit session: %s %+v", text, omni.last())
		}
		if _, text, failed := call("space_leave", map[string]any{"space_id": "omni:space1", "session_id": "omni:s1"}); failed || omni.last().Arguments["session_id"] != "s1" {
			t.Errorf("selected session: %s %+v", text, omni.last())
		}
	})
	for _, name := range []string{"request_create", "send", "task"} {
		t.Run(name+" nested company", func(t *testing.T) {
			const sid = "11111111-1111-4111-8111-111111111111"
			args := map[string]any{"to": "session:omni:" + sid, "body": "review"}
			if name != "send" {
				args["title"] = "review"
			}
			if name == "task" {
				args["op"] = "open"
				args["room"] = "mainframe"
			}
			args["empresa"] = "arca"
			if _, text, failed := call(name, args); !failed || !strings.Contains(text, "empresas diferentes") {
				t.Errorf("conflict: %s", text)
			}
			delete(args, "empresa")
			if _, text, failed := call(name, args); failed {
				t.Fatalf("address: %s", text)
			}
			sent := omni.last().Arguments
			want := sid
			if name != "request_create" {
				sent = sent["v7"].(map[string]any)
				want = "session:" + sid
			}
			if sent["to"] != want {
				t.Errorf("to=%v, want %s", sent["to"], want)
			}
		})
	}
	// request_create: from_session takes empresa:id, or defaults to the broker's session.
	if _, text, failed := call("request_create", map[string]any{"from_session": "omni:c14039a7-0000-4000-8000-000000000000", "to": "@enzo", "title": "t", "body": "b"}); failed ||
		omni.last().Arguments["from_session"] != "c14039a7-0000-4000-8000-000000000000" || omni.last().Arguments["request_id"] == nil {
		t.Fatalf("request_create prefixado: %s %+v", text, omni.last())
	}
	if _, text, failed := call("request_create", map[string]any{"empresa": "omni", "to": "@enzo", "title": "t", "body": "b"}); failed ||
		omni.last().Arguments["from_session"] != brokerSession(grantOf(t, b, token)+"\x00omni") {
		t.Fatalf("request_create sem sessão: %s %+v", text, omni.last())
	}
	// who without a company asks every company, in one format.
	if out, text, failed := call("who", map[string]any{}); failed || len(out["items"].([]any)) != 2 || out["next_por_empresa"].(map[string]any)["arca"] != "arca:page2.sig" {
		t.Fatalf("who em todas as empresas: %s", text)
	}

	for _, args := range []map[string]any{{"empresa": "todas"}, {"empresa": []any{"arca", "omni"}}, {"empresas": []any{"omni", "arca"}}} {
		if out, text, failed := call("who", args); failed || len(out["items"].([]any)) != 2 || out["next_por_empresa"].(map[string]any)["arca"] != "arca:page2.sig" {
			t.Errorf("who %v: %s", args, text)
		}
	}
	for _, args := range []map[string]any{{"empresa": []any{}}, {"empresa": []any{"omni", "unknown"}}, {"empresa": "todas", "next": "arca:page"}, {"empresa": "omni", "empresas": []any{"arca"}}} {
		if _, _, failed := call("who", args); !failed {
			t.Errorf("who aceitou filtro inválido: %v", args)
		}
	}
	if _, text, failed := call("request_create", map[string]any{"to": "omni:session:11111111-1111-4111-8111-111111111111", "title": "t", "body": "b"}); failed || omni.last().Arguments["to"] != "11111111-1111-4111-8111-111111111111" {
		t.Errorf("request_create session:<id>: %s", text)
	}
	// read view=board with a company-prefixed room, on the broker's session.
	out, text, failed := call("read", map[string]any{"view": "board", "id": "omni:megamind"})
	if failed || out["next"] != "omni:page2.sig" {
		t.Fatalf("read v7: %s", text)
	}
	got := omni.last().Arguments["v7"].(map[string]any)
	if got["view"] != "board" || got["id"] != "megamind" || got["session_id"] != brokerSession(grantOf(t, b, token)+"\x00omni") {
		t.Fatalf("envelope read v7: %+v", got)
	}
	item := out["items"].([]any)[0].(map[string]any)
	if item["id"] != "omni:abc123" || item["room"] != "omni:megamind" || item["thread"] != "omni:chat:root1" || item["to"] != "omni:actor:pb:user1" {
		t.Fatalf("IDs v7 sem empresa: %+v", item)
	}
	// board without a room lists every room's Tasks.
	if _, text, failed := call("read", map[string]any{"view": "board", "empresa": "omni"}); failed {
		t.Fatalf("read board sem room: %s", text)
	}
	if got := omni.last().Arguments["v7"].(map[string]any); got["view"] != "board" || got["id"] != nil {
		t.Fatalf("envelope board sem room: %+v", got)
	}
	// who: next routes to its company and reaches the hub unprefixed.
	_, text, failed = call("who", map[string]any{"session_id": "11111111-1111-4111-8111-111111111111", "next": "omni:page2.sig"})
	if got := omni.last().Arguments["v7"].(map[string]any); failed || got["next"] != "page2.sig" || got["session_id"] != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("who next: %s %+v", text, got)
	}
	// Typed IDs are not companies: thread chat:<id> needs an explicit company.
	if _, text, failed = call("read", map[string]any{"view": "thread", "id": "chat:root1"}); !failed || !strings.Contains(text, "informe 'empresa'") {
		t.Fatalf("chat: tratado como empresa: %s", text)
	}
	if _, text, failed = call("read", map[string]any{"view": "thread", "id": "chat:root1", "empresas": []string{"arca"}}); failed || arca.last().Arguments["v7"].(map[string]any)["id"] != "chat:root1" {
		t.Fatalf("thread arca: %s", text)
	}
	// Legacy send to session:<id>: routed by the company prefix to that session.
	target := "22222222-2222-4222-8222-222222222222"
	if _, text, failed = call("send", map[string]any{"session_id": "s1", "to": "session:" + target, "body": "oi"}); !failed || !strings.Contains(text, "informe 'empresa'") {
		t.Fatalf("session: tratado como empresa: %s", text)
	}
	// With v7 in the company, plain to+body takes the one v7 contract.
	_, text, failed = call("send", map[string]any{"session_id": "omni:s1", "to": "omni:session:" + target, "body": "oi"})
	sent := omni.last()
	if v, _ := sent.Arguments["v7"].(map[string]any); failed || sent.Name != "send" || v["to"] != "session:"+target || v["session_id"] != "s1" || v["request_id"] == nil {
		t.Fatalf("send session: %s %+v", text, sent)
	}
	// Attachments go on the hub's send to one of the owner's sessions.
	_, text, failed = call("send", map[string]any{"to": "omni:session:" + target, "body": "segue", "attachment_ids": []any{"att1"}})
	sent = omni.last()
	if failed || sent.Arguments["v7"] != nil || sent.Arguments["to"] != target || sent.Arguments["attachment_ids"] == nil || sent.Arguments["session_id"] != brokerSession(grantOf(t, b, token)+"\x00omni") {
		t.Fatalf("send anexos: %s %+v", text, sent)
	}
	if _, text, failed = call("send", map[string]any{"to": "omni:#geral", "body": "x", "attachment_ids": []any{"att1"}}); !failed || !strings.Contains(text, "session:<id>") {
		t.Fatalf("anexo fora de sessão: %s", text)
	}
	// steer reaches a session in any state through the hub's v8 session_steer.
	_, text, failed = call("send", map[string]any{"to": "omni:session:" + target, "body": "pare e revise", "steer": "interrupt"})
	sent = omni.last()
	if failed || sent.Name != "session_steer" || sent.Arguments["session"] != target || sent.Arguments["mode"] != "interrupt" || sent.Arguments["input"] != "pare e revise" {
		t.Fatalf("send steer: %s %+v", text, sent)
	}
	// Typed reply_to uses v7 send; a hub refusing OAuth reports the grant requirement.
	_, text, failed = call("send", map[string]any{"session_id": "s1", "reply_to": "arca:direct:abc", "body": "oi"})
	got = arca.last().Arguments["v7"].(map[string]any)
	if !failed || !strings.Contains(text, "conectado como dono") || got["reply_to"] != "direct:abc" || got["request_id"] == nil {
		t.Fatalf("send v7 recusado: %s %+v", text, got)
	}
	out, text, failed = call("session_open", map[string]any{"empresa": "omni", "harness": "pi", "cwd": "/repo"})
	if failed || out["command_id"] != "omni:command1" {
		t.Fatalf("session_open: %s", text)
	}
	out, text, failed = call("operator_command_status", map[string]any{"command_id": out["command_id"]})
	if failed || out["result"].(map[string]any)["session_id"] != "omni:s1" || omni.last().Arguments["command_id"] != "command1" {
		t.Fatalf("command status: %s", text)
	}
	_, text, failed = call("send", map[string]any{"v7": true, "to": "omni:session:" + target, "body": "oi"})
	got, _ = omni.last().Arguments["v7"].(map[string]any)
	if failed || got["session_id"] != brokerSession(grantOf(t, b, token)+"\x00omni") || got["v7"] != nil {
		t.Fatalf("owner v7 send: %s %+v", text, got)
	}
	_, text, failed = call("task", map[string]any{"op": "claim", "id": "omni:abc123", "revision": 1, "bound_repo": "github.com/org/repo"})
	got, _ = omni.last().Arguments["v7"].(map[string]any)
	if failed || got["bound_repo"] != "github.com/org/repo" || got["session_id"] != brokerSession(grantOf(t, b, token)+"\x00omni") {
		t.Fatalf("owner claim: %s %+v", text, got)
	}
	// Follow is a hello field on the broker's own session.
	out, text, failed = call("follow", map[string]any{"kind": "thread", "id": "omni:chat:root1", "on": true})
	hello := omni.last()
	if failed || hello.Name != "hello" || hello.Arguments["follow"].(map[string]any)["id"] != "chat:root1" || out["follow"].(map[string]any)["id"] != "omni:chat:root1" {
		t.Fatalf("follow: %s %+v", text, hello)
	}
	if _, text, failed = call("task", map[string]any{"op": "claim", "session_id": "omni:s1", "id": "abc", "revision": 1}); !failed || !strings.Contains(text, "bound_repo") {
		t.Fatalf("claim: %s", text)
	}
	if _, text, failed = call("task", map[string]any{"op": "done", "session_id": "omni:s1", "id": "omni:abc123", "revision": 2, "result": "ok"}); failed {
		t.Fatalf("task done: %s", text)
	}
	if got := omni.last(); got.Name != "reply" || got.Arguments["v7"].(map[string]any)["id"] != "abc123" {
		t.Fatalf("task envelope: %+v", got)
	}
}

func TestV7DisabledHub(t *testing.T) {
	hub := newV7Hub(t, "arca")
	b := reviewBroker(t, hub.company)
	token := seedGrant(t, b, hub.company)
	grant := grantOf(t, b, token)
	ctx := context.WithValue(t.Context(), connectorKey{}, b.megamind())
	companies, _ := b.linkedCompanies(ctx, grant)
	w := httptest.NewRecorder()
	b.listTools(ctx, w, json.RawMessage("1"), grant, companies)
	if strings.Contains(w.Body.String(), `"task"`) || strings.Contains(w.Body.String(), `"view"`) {
		t.Fatalf("v7 anunciado sem collab_v7: %s", w.Body)
	}
	w = httptest.NewRecorder()
	b.callTool(ctx, w, rpcRequest{ID: json.RawMessage("1"), Params: json.RawMessage(`{"name":"read","arguments":{"view":"rooms"}}`)}, grant, companies)
	if !strings.Contains(w.Body.String(), "collab_v7") {
		t.Fatalf("erro sem clareza: %s", w.Body)
	}
}

func TestTypedIDsAreNotCompanies(t *testing.T) {
	for _, raw := range []string{"session:abc", "direct:abc", "request:abc", "chat:abc", "actor:pb:abc", "device:abc"} {
		if prefix, value := splitID(raw, false); prefix != "" || value != raw {
			t.Fatalf("%s: %q %q", raw, prefix, value)
		}
		if prefix, value := splitID("omni:"+raw, false); prefix != "omni" || value != raw {
			t.Fatalf("omni:%s: %q %q", raw, prefix, value)
		}
	}
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	t.Setenv("BROKER_COMPANIES_JSON", `[{"id":"session","label":"S","issuer":"https://s.example","prefix":"/api/s","mcp_url":"https://s.example/api/s/mcp"}]`)
	if _, err := loadConfig(); err == nil {
		t.Fatal("empresa com nome de tipo aceita")
	}
}

func grantOf(t *testing.T, b *broker, token string) string {
	t.Helper()
	var grant string
	if err := b.db.QueryRow(`SELECT grant_id FROM tokens WHERE hash=?`, digest(token)).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	return grant
}
