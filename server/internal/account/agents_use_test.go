//go:build testing

package account

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/henrygd/beszel/internal/remote"
)

const sessionC = "01a27f30-61e9-439e-b2aa-0f82665c2aaa"
const sessionD = "01a27f30-61e9-439e-b2aa-0f82665c2bbb"

// --- company tools ---

// Every tool an agent is offered works, with the companies' own schema plus
// empresa and a Portuguese description; the ones that need a folder are not
// offered.
func TestAgentCatalog(t *testing.T) {
	t.Setenv("ACME_SPACE_SESSIONS", "1")
	f, ana, _ := team(t)
	token, _ := f.connects(t, ana, "Muse", museCallback, everything)
	type tool struct {
		Name, Description string
		Annotations       map[string]any
		InputSchema       struct {
			Type       string
			Properties map[string]map[string]any
			Required   []string
		}
	}
	list := func(token string) (out map[string]tool, names []string) {
		var page struct{ Tools []tool }
		if err := json.Unmarshal(f.mcp(t, token, "tools/list", nil).Result, &page); err != nil {
			t.Fatal(err)
		}
		out = map[string]tool{}
		for _, v := range page.Tools {
			out[v.Name] = v
			names = append(names, v.Name)
		}
		return
	}
	tools, names := list(token)
	own := []string{"empresas", skillsTool, awaitToolName}
	for name, v := range tools {
		if len([]rune(v.Description)) >= 250 && !strings.HasPrefix(name, "pessoal_") {
			t.Errorf("%s: description of %d characters", name, len([]rune(v.Description)))
		}
		for _, k := range []string{"readOnlyHint", "destructiveHint", "openWorldHint"} {
			if _, ok := v.Annotations[k].(bool); !ok {
				t.Errorf("%s: no %s", name, k)
			}
		}
		if strings.HasPrefix(name, "pessoal_") || slices.Contains(own, name) {
			continue
		}
		if ptDescriptions[name] == "" || v.Description != ptDescriptions[name] {
			t.Errorf("%s has no Portuguese description", name)
		}
		p := v.InputSchema.Properties
		if e := p["empresa"]; e["type"] != "string" || jsonText(e["enum"]) != `["acme","beta"]` || slices.Contains(v.InputSchema.Required, "empresa") || p["session_id"] != nil || p["claim"] != nil {
			t.Errorf("%s: %+v", name, v.InputSchema)
		}
	}
	for name := range ptDescriptions {
		if tools[name].Name == "" {
			t.Errorf("%s is not offered", name)
		}
	}
	for name := range agentSkips {
		if tools[name].Name != "" {
			t.Errorf("%s is offered", name)
		}
	}
	if names[0] != "empresas" || names[len(names)-1] != awaitToolName {
		t.Errorf("order: %v", names)
	}
	// An unknown argument is refused by name, whatever the tool.
	for _, name := range names {
		if text, failed := f.toolAt(t, "/mcp", token, name, map[string]any{"bogus": 1}); !failed || !strings.Contains(text, "rgument") {
			t.Errorf("%s accepted an unknown argument: %s", name, text)
		}
	}
	// Only the personal sessions, or only a company: only those tools.
	personal, _ := f.connects(t, ana, "Dots", claudeCallback, url.Values{"personal": {"1"}})
	_, names = list(personal)
	if slices.Contains(names, "send_message") || !slices.Contains(names, "pessoal_sessoes") {
		t.Errorf("%v", names)
	}
	company, _ := f.connects(t, ana, "Dots", claudeCallback, url.Values{"company": {"beta"}})
	tools, names = list(company)
	if slices.Contains(names, "pessoal_sessoes") || !slices.Contains(names, "send_message") || tools["send_message"].InputSchema.Properties["empresa"] != nil {
		t.Errorf("%v", names)
	}
	f.refused(t, company, "pessoal_sessoes", nil, "sessões pessoais")
	f.refused(t, personal, "send_message", map[string]any{"to": "@bob", "body": "x"}, "desconhecida")
	f.refused(t, token, "claim_area", nil, "desconhecida")
	f.refused(t, token, "mac_exec", map[string]any{"comando": "id"}, "desconhecida")
	f.refused(t, token, "vm_exec", map[string]any{"vm": "acme:app", "comando": "id"}, "Nenhuma VM")
}

type byCompany struct {
	Empresas map[string]json.RawMessage
	Cursor   string
}

func (f *fixture) all(t *testing.T, token, name string, args any) byCompany {
	t.Helper()
	var out byCompany
	if text := f.tool(t, token, name, args); json.Unmarshal([]byte(text), &out) != nil || out.Empresas == nil {
		t.Fatalf("%s: %s", name, text)
	}
	return out
}

// An agent speaks as its owner in each company, reads all of them at once, and
// one that fails does not hold the others.
func TestAgentCompanyCalls(t *testing.T) {
	f, ana, bob := team(t)
	anas, bobs, betas := f.computer(t, ana, "acme"), f.computer(t, bob, "acme"), f.computer(t, ana, "beta")
	f.session(t, "acme", anas, sessionA, true)
	f.session(t, "acme", bobs, sessionC, true)
	f.session(t, "beta", betas, sessionB, true)
	token, _ := f.connects(t, ana, "Muse", museCallback, everything)

	var who struct {
		Empresas []struct {
			ID, Label string
			Identity  struct{ User_id, Handle string }
			Features  []string
			Error     string
		}
	}
	_ = json.Unmarshal([]byte(f.tool(t, token, "empresas", nil)), &who)
	if len(who.Empresas) != 2 || who.Empresas[0].ID != "acme" || who.Empresas[0].Identity.Handle != "ana" || who.Empresas[0].Identity.User_id == "" || len(who.Empresas[0].Features) == 0 || who.Empresas[1].Error != "" {
		t.Fatalf("%+v", who)
	}
	both := f.all(t, token, "list_sessions", nil)
	if !strings.Contains(string(both.Empresas["acme"]), sessionA) || !strings.Contains(string(both.Empresas["beta"]), sessionB) || strings.Contains(string(both.Empresas["beta"]), sessionA) {
		t.Fatalf("%s", both.Empresas)
	}
	if one := f.tool(t, token, "list_sessions", map[string]any{"empresa": "beta"}); !strings.Contains(one, sessionB) || strings.Contains(one, sessionA) {
		t.Fatal(one)
	}

	// A write needs to know the company; with only one there is no question.
	f.refused(t, token, "send_message", map[string]any{"to": sessionA, "body": "x"}, "acme, beta")
	f.refused(t, token, "send_message", map[string]any{"to": sessionA, "body": "x", "empresa": "gamma"}, "não alcança")
	f.refused(t, token, "send_message", map[string]any{"to": sessionA, "empresa": "acme"}, "body")
	f.refused(t, token, "send_message", map[string]any{"to": sessionA, "body": 5, "empresa": "acme"}, "espera texto")
	f.tool(t, token, "send_message", map[string]any{"to": sessionA, "body": "from the owner", "empresa": "acme"})
	single, _ := f.connects(t, ana, "Dots", claudeCallback, url.Values{"company": {"acme"}})
	f.tool(t, single, "send_message", map[string]any{"to": sessionC, "body": "to a colleague"})
	inbox := f.at(t, "acme", anas, "read_inbox", map[string]any{}, sessionA)
	if !strings.Contains(inbox, "from the owner") || !strings.Contains(inbox, `"author_kind":"person"`) {
		t.Fatalf("it did not arrive as the owner: %s", inbox)
	}
	theirs := f.at(t, "acme", bobs, "read_inbox", map[string]any{}, sessionC)
	if !strings.Contains(theirs, "to a colleague") || !strings.Contains(theirs, `"kind":"agent","label":"Dots (personal agent)"`) {
		t.Fatalf("a colleague is not told that an agent wrote it: %s", theirs)
	}
	// The owner's sessions, never a colleague's.
	for name, args := range map[string]map[string]any{"stop_session": {"session": sessionC}, "steer_session": {"session": sessionC, "input": "x"}} {
		args["empresa"] = "acme"
		f.refused(t, token, name, args, "not_your_session")
	}
	f.refused(t, token, "stop_session", map[string]any{"session": sessionA, "empresa": "beta"}, "unknown_session")

	// The merged inbox: one cursor for every company.
	var asked struct{ ID string }
	_ = json.Unmarshal([]byte(f.tool(t, token, "send_message", map[string]any{"to": sessionC, "body": "a question", "ask": true, "empresa": "acme"})), &asked)
	f.at(t, "acme", bobs, "reply_request", map[string]any{"id": asked.ID, "status": "done", "result": "for ana"}, sessionC)
	first := f.all(t, token, "read_inbox", nil)
	if !strings.Contains(string(first.Empresas["acme"]), "for ana") || strings.Contains(string(first.Empresas["acme"]), `"cursor"`) || first.Cursor == "" {
		t.Fatalf("%s %q", first.Empresas, first.Cursor)
	}
	second := f.all(t, token, "read_inbox", map[string]any{"cursor": first.Cursor})
	if strings.Contains(string(second.Empresas["acme"]), "for ana") {
		t.Fatalf("the same page twice: %s", second.Empresas)
	}
	f.refused(t, token, "read_inbox", map[string]any{"cursor": "garbage"}, "Cursor inválido")

	// Calls past the limit of a company say so, and never that a tool is gone.
	for range 130 {
		if text, failed := f.toolAt(t, "/mcp", token, "list_projects", map[string]any{"empresa": "acme"}); failed {
			if !strings.Contains(text, "limitou as chamadas") {
				t.Fatal(text)
			}
			break
		}
	}
	f.refused(t, token, "list_projects", map[string]any{"empresa": "acme"}, "limitou as chamadas")
	f.tool(t, single, "list_projects", nil) // each agent has its own

	// One company does not answer.
	_, err := f.s.db.Exec(`UPDATE companies SET state='active' WHERE slug='beta'`)
	must(err)
	c := f.s.company("beta")
	must(c.Close())
	token, _ = f.connects(t, ana, "Muse", museCallback, everything)
	partial := f.all(t, token, "list_sessions", nil)
	if !strings.Contains(string(partial.Empresas["acme"]), sessionA) || !strings.Contains(string(partial.Empresas["beta"]), "erro") {
		t.Fatalf("%s", partial.Empresas)
	}
}

// Leaving a company, or ending the agent there, ends its access at once; what
// it was given does not grow by itself.
func TestAgentFollowsTheMembership(t *testing.T) {
	f, ana, bob := team(t)
	f.company(t, "gamma", ana, nil)
	some, _ := f.connects(t, bob, "Muse", museCallback, url.Values{"company": {"acme"}})
	later, _ := f.connects(t, bob, "Dots", claudeCallback, url.Values{"company": {"acme"}, "later": {"1"}})
	reaches := func(token string) (out []string) {
		var v struct{ Empresas []struct{ ID, Error string } }
		_ = json.Unmarshal([]byte(f.tool(t, token, "empresas", nil)), &v)
		for _, e := range v.Empresas {
			if e.Error == "" {
				out = append(out, e.ID)
			}
		}
		return
	}
	f.clock.Add(5)
	bobID := f.accountOf(bob).ID
	c := f.s.company("gamma")
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT INTO memberships(company,account,role,joined,state) VALUES('gamma',?,'creator',?,'active')`, bobID, f.s.unix())
		f.s.tell(tx, c, "gamma", bobID)
	})
	if a, b := reaches(some), reaches(later); !slices.Equal(a, []string{"acme"}) || !slices.Equal(b, []string{"acme", "gamma"}) {
		t.Fatalf("%v %v", a, b)
	}
	// On the company's own page, one of the two.
	bobs := f.computer(t, bob, "acme")
	_ = bobs
	mm := access(f.authenticate(t, bob, appClient, loopback))
	var muse string
	for _, v := range f.myAgents(t, mm) {
		if v.Name == "Muse" {
			muse = v.ID
		}
	}
	g, _ := f.s.liveAgent(muse)
	must(f.s.company("acme").Disconnect(g.in()))
	f.refused(t, some, "send_message", map[string]any{"to": "@ana", "body": "x"}, "desconhecida")
	if got := reaches(some); got != nil {
		t.Fatalf("%v", got)
	}
	f.tool(t, later, "send_message", map[string]any{"to": "@ana", "project": "home", "body": "still here", "empresa": "acme"})
	for _, v := range f.myAgents(t, mm) {
		if v.Name == "Muse" && len(v.Companies) != 0 {
			t.Fatalf("the list still says acme: %+v", v)
		}
	}
	// Removed from the company: gone from the next call on.
	f.s.changeMember("acme", f.accountOf(ana).ID, bobID, "")
	if got := reaches(later); !slices.Equal(got, []string{"gamma"}) {
		t.Fatalf("%v", got)
	}
	f.refused(t, later, "send_message", map[string]any{"to": "@ana", "body": "x", "empresa": "acme"}, "não alcança")
	if out := f.tool(t, later, "list_sessions", nil); strings.Contains(out, "acme") {
		t.Fatal(out)
	}
}

// --- the personal area ---

func (f *fixture) mac(t *testing.T, mm string, sessions ...map[string]any) {
	t.Helper()
	status(t, f.api("PUT", "/me/personal/devices/mac-device-01", mm, report("Mac da Ana", sessions...)), 200)
}

func personalAt(id string, busy bool) map[string]any {
	return map[string]any{"session_id": id, "harness": "pi", "label": "agent", "cwd": "/Users/ana/Projects/agent", "state": "idle", "busy": busy}
}

func TestAgentPersonalTools(t *testing.T) {
	f, ana, bob := team(t)
	mm := access(f.authenticate(t, ana, appClient, loopback))
	f.mac(t, mm, personalAt(sessionA, false))
	token, _ := f.connects(t, ana, "Muse", museCallback, url.Values{"company": {"acme"}, "personal": {"1"}})
	bobs, _ := f.connects(t, bob, "Muse", museCallback, url.Values{"personal": {"1"}})
	if out := f.tool(t, token, "pessoal_sessoes", nil); !strings.Contains(out, "Projects/agent") || !strings.Contains(out, "Mac da Ana") {
		t.Fatal(out)
	}
	if out := f.tool(t, bobs, "pessoal_sessoes", nil); strings.Contains(out, sessionA) || strings.Contains(out, "Mac da Ana") {
		t.Fatalf("another person's sessions: %s", out)
	}
	f.refused(t, bobs, "pessoal_ler", map[string]any{"session_id": sessionA}, "não encontrada")

	// The computer answers each command.
	var mu sync.Mutex
	var commands []personalCommand
	ctx, stop := context.WithCancel(t.Context())
	var computer sync.WaitGroup
	defer computer.Wait()
	defer stop()
	computer.Go(func() {
		for ctx.Err() == nil {
			w := f.api("GET", "/me/personal/devices/mac-device-01/commands?wait=1", mm, "")
			for _, c := range parse[struct{ Commands []personalCommand }](t, w).Commands {
				answer := map[string]string{
					"read": `{"ok":true,"result":{"transcript":[{"role":"user","text":"conversa"}]}}`, "send": `{"ok":true,"result":{}}`, "start": `{"ok":true,"result":{"session_id":"new"}}`,
					"stop": `{"ok":false,"error":"not_closable"}`, "spaces": `{"ok":true,"result":{"spaces":[{"id":"s9","name":"Go Live"}]}}`, "space": `{"ok":false,"error":"no_desktop"}`}[c.Kind]
				mu.Lock()
				commands = append(commands, c)
				mu.Unlock()
				status(t, f.api("POST", "/me/personal/commands/"+c.ID+"/result", mm, answer), 204)
			}
		}
	})
	last := func(kind string) map[string]any {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		c := commands[len(commands)-1]
		if c.Kind != kind || c.Device != "mac-device-01" {
			t.Fatalf("%+v", c)
		}
		var args map[string]any
		_ = json.Unmarshal(c.Args, &args)
		return args
	}
	if out := f.tool(t, token, "pessoal_ler", map[string]any{"session_id": sessionA, "max_chars": 500}); !strings.Contains(out, "conversa") || last("read")["max_chars"] != float64(500) {
		t.Fatal(out)
	}
	f.tool(t, token, "pessoal_enviar", map[string]any{"session_id": sessionA, "text": "oi", "interrupt": true})
	if a := last("send"); a["text"] != "oi" || a["interrupt"] != true {
		t.Fatalf("%v", a)
	}
	f.tool(t, token, "pessoal_abrir", map[string]any{"cwd": "/tmp", "prompt": "comece"})
	if a := last("start"); a["cwd"] != "/tmp" || a["prompt"] != "comece" {
		t.Fatalf("%v", a)
	}
	f.refused(t, token, "pessoal_fechar", map[string]any{"session_id": sessionA}, "encerrou")
	last("stop")
	if out := f.tool(t, token, "pessoal_spaces", nil); !strings.Contains(out, "Go Live") || !strings.Contains(out, "mac-device-01") {
		t.Fatal(out)
	}
	f.refused(t, token, "pessoal_space_renomear", map[string]any{"space": "s9", "name": "Ao vivo"}, "Desktop")
	if a := last("space"); a["op"] != "rename" || a["name"] != "Ao vivo" || a["space"] != "s9" {
		t.Fatalf("%v", a)
	}
	f.refused(t, token, "pessoal_space_criar", map[string]any{"name": "Novo", "visibilidade": "empresa", "empresa": "acme", "projeto": "site"}, "Desktop")
	if a := last("space"); a["op"] != "create" || a["visibility"] != "company" || a["company"] != "acme" || a["project"] != "site" {
		t.Fatalf("%v", a)
	}
	// Not in a company it was not given.
	f.refused(t, token, "pessoal_space_visibilidade", map[string]any{"space": "s9", "visibilidade": "empresa", "empresa": "beta", "projeto": "site"}, "não alcança")
	f.refused(t, token, "pessoal_space_apagar", map[string]any{"space": "s9"}, "Desktop")
	if a := last("space"); a["op"] != "delete" {
		t.Fatalf("%v", a)
	}
	mu.Lock()
	n := len(commands)
	mu.Unlock()
	f.refused(t, token, "pessoal_space_visibilidade", map[string]any{"space": "s9", "visibilidade": "todos"}, "inválidos")
	f.refused(t, token, "pessoal_enviar", map[string]any{"session_id": sessionA, "text": "oi", "extra": 1}, "inválidos")
	f.refused(t, token, "pessoal_ler", map[string]any{"session_id": "x"}, "inválidos")
	f.refused(t, token, "pessoal_spaces", map[string]any{"device": "other-device"}, "Computador não encontrado")
	mu.Lock()
	defer mu.Unlock()
	if len(commands) != n {
		t.Fatal("a refused call reached the computer")
	}
}

// --- MCP Events ---

var modernSeq int

// modernRequest is one request of the 2026-07-28 protocol.
func modernRequest(at, token, method string, params map[string]any, headers map[string]string) *http.Request {
	if params == nil {
		params = map[string]any{}
	}
	meta, _ := params["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["io.modelcontextprotocol/protocolVersion"] = mcpModern
	params["_meta"] = meta
	modernSeq++
	r, _ := http.NewRequest("POST", at+"/mcp", strings.NewReader(jsonText(map[string]any{"jsonrpc": "2.0", "id": modernSeq, "method": method, "params": params})))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("MCP-Protocol-Version", mcpModern)
	r.Header.Set("Mcp-Method", method)
	for _, k := range []string{"name", "uri"} {
		if v, ok := params[k].(string); ok {
			r.Header.Set("Mcp-Name", v)
		}
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

func (f *fixture) modern(t *testing.T, token, method string, params map[string]any, headers map[string]string) (int, map[string]any) {
	t.Helper()
	r := modernRequest(issuer, token, method, params, headers)
	r.TLS = httptest.NewRequest("GET", issuer, nil).TLS
	w := f.do(r)
	return w.Code, parse[map[string]any](t, w)
}

func codeOf(out map[string]any) int {
	e, _ := out["error"].(map[string]any)
	code, _ := e["code"].(float64)
	return int(code)
}

const turn = "megamind.session.turn_finished"

func TestAgentEventsPoll(t *testing.T) {
	f, ana, _ := team(t)
	mm := access(f.authenticate(t, ana, appClient, loopback))
	token, _ := f.connects(t, ana, "Muse", museCallback, url.Values{"company": {"acme"}, "personal": {"1"}})

	code, out := f.modern(t, token, "server/discover", nil, nil)
	result, _ := out["result"].(map[string]any)
	extensions, _ := result["capabilities"].(map[string]any)["extensions"].(map[string]any)
	if code != 200 || result["resultType"] != "complete" || jsonText(extensions[eventsExtension]) != `{"listChanged":true}` || extensions[skillsExtension] == nil || !strings.Contains(jsonText(result["supportedVersions"]), mcpModern) {
		t.Fatalf("%d %v", code, out)
	}
	if legacy := f.mcp(t, token, "initialize", map[string]any{"protocolVersion": "2025-06-18"}); strings.Contains(string(legacy.Result), eventsExtension) {
		t.Fatalf("an older client is told about events: %s", legacy.Result)
	}
	for _, c := range []struct {
		method  string
		params  map[string]any
		headers map[string]string
		status  int
		code    int
	}{
		{"server/discover", nil, map[string]string{"Mcp-Method": "tools/list"}, 400, codeHeaderMismatch},
		{"events/poll", map[string]any{"name": turn}, map[string]string{"Mcp-Name": "x"}, 400, codeHeaderMismatch},
		{"ping", nil, map[string]string{"MCP-Protocol-Version": "2025-06-18"}, 400, codeHeaderMismatch},
		{"events/foo", nil, nil, 404, -32601},
		{"events/poll", map[string]any{"name": "megamind.nope"}, nil, 200, codeNotFound},
		{"events/poll", map[string]any{"name": turn, "arguments": map[string]any{"x": 1}}, nil, 200, -32602},
		{"events/poll", map[string]any{"name": turn, "arguments": map[string]any{"empresa": "beta"}}, nil, 200, codeForbidden},
		{"events/poll", map[string]any{"name": turn, "arguments": map[string]any{"session_id": "beta:abc"}}, nil, 200, codeForbidden},
		{"events/poll", map[string]any{"name": turn, "cursor": "garbage"}, nil, 200, -32602},
	} {
		if status, out := f.modern(t, token, c.method, c.params, c.headers); status != c.status || codeOf(out) != c.code {
			t.Errorf("%s %v: %d %v", c.method, c.params, status, out)
		}
	}
	if _, out := f.modern(t, token, "tools/list", nil, nil); out["result"].(map[string]any)["resultType"] != "complete" || !strings.Contains(jsonText(out), awaitToolName) {
		t.Fatalf("%v", out)
	}
	_, list := f.modern(t, token, "events/list", nil, nil)
	if types := list["result"].(map[string]any)["events"].([]any); len(types) != 6 || types[0].(map[string]any)["name"] != turn {
		t.Fatalf("%v", list)
	}

	finish := func(id string) { f.mac(t, mm, personalAt(id, true)); f.mac(t, mm, personalAt(id, false)) }
	poll := func(cursor any, args map[string]any) map[string]any {
		t.Helper()
		_, out := f.modern(t, token, "events/poll", map[string]any{"name": turn, "cursor": cursor, "arguments": args}, nil)
		r, ok := out["result"].(map[string]any)
		if !ok {
			t.Fatalf("%v", out)
		}
		return r
	}
	finish(sessionB)
	only := map[string]any{"session_id": sessionA}
	first := poll(nil, only) // no cursor: from now on
	if len(first["events"].([]any)) != 0 || first["nextPollMs"].(float64) < 1000 {
		t.Fatalf("%v", first)
	}
	finish(sessionB)
	finish(sessionA)
	acme := f.computer(t, ana, "acme")
	f.session(t, "acme", acme, sessionC, true)
	f.session(t, "acme", acme, sessionC, false)
	got := poll(first["cursor"], only)
	events := got["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("%v", got)
	}
	ev := events[0].(map[string]any)
	data := ev["data"].(map[string]any)
	if !strings.HasPrefix(ev["eventId"].(string), "pessoal:") || ev["name"] != turn || data["session_id"] != sessionA || data["origem"] != "pessoal" || data["cwd"] != nil || ev["_meta"].(map[string]any)["megamind/untrusted"] != true {
		t.Fatalf("%v", ev)
	}
	if again := poll(got["cursor"], only); len(again["events"].([]any)) != 0 {
		t.Fatalf("delivered twice: %v", again)
	}
	company := poll(first["cursor"], map[string]any{"empresa": "acme"})["events"].([]any)
	if len(company) != 1 || company[0].(map[string]any)["data"].(map[string]any)["session_id"] != "acme:"+sessionC {
		t.Fatalf("%v", company)
	}
	// One at a time, without losing any.
	cursor, seen := first["cursor"], 0
	for range 10 {
		_, out := f.modern(t, token, "events/poll", map[string]any{"name": turn, "cursor": cursor, "maxEvents": 1}, nil)
		page := out["result"].(map[string]any)
		seen += len(page["events"].([]any))
		cursor = page["cursor"]
	}
	if seen != 3 {
		t.Fatalf("%d events, want 3", seen)
	}
	// Older than what is kept.
	exec(f.s.db, `UPDATE personal_events_meta SET pruned_through=1000000`)
	if late := poll(first["cursor"], nil); late["truncated"] != true {
		t.Fatalf("%v", late)
	}
}

// The filters of a subscription: what each argument lets through, and which
// ones are refused before anything is read.
func TestAgentEventFilters(t *testing.T) {
	f, ana, bob := team(t)
	anas, bobs := f.computer(t, ana, "acme"), f.computer(t, bob, "acme")
	f.session(t, "acme", anas, sessionA, true)
	f.session(t, "acme", bobs, sessionC, true)
	mm := access(f.authenticate(t, ana, appClient, loopback))
	token, _ := f.connects(t, ana, "Muse", museCallback, url.Values{"company": {"acme"}, "personal": {"1"}})
	personal, _ := f.connects(t, ana, "Dots", claudeCallback, url.Values{"personal": {"1"}})
	const inbox, status, request = "megamind.inbox.message", "megamind.session.status", "megamind.request.updated"
	poll := func(token, name string, cursor any, args map[string]any) (map[string]any, int) {
		t.Helper()
		_, out := f.modern(t, token, "events/poll", map[string]any{"name": name, "cursor": cursor, "arguments": args}, nil)
		result, _ := out["result"].(map[string]any)
		return result, codeOf(out)
	}
	for _, c := range []struct {
		name string
		args map[string]any
		code int
	}{
		{inbox, map[string]any{"empresa": 1}, -32602}, {inbox, map[string]any{"empresa": []any{1}}, -32602}, {inbox, map[string]any{"empresa": []any{"acme", "beta"}}, codeForbidden},
		{inbox, map[string]any{"kinds": "direct"}, -32602}, {inbox, map[string]any{"kinds": []any{"other"}}, -32602}, {inbox, map[string]any{"session_id": "x"}, -32602},
		{status, map[string]any{"session_id": ""}, -32602}, {status, map[string]any{"session_id": strings.Repeat("x", 301)}, -32602}, {status, map[string]any{"room": "beta:site"}, codeForbidden},
		{status, map[string]any{"room": "site", "empresa": "pessoal"}, codeForbidden}, {status, map[string]any{"session_id": "pessoal:x", "empresa": "acme"}, codeForbidden},
		{inbox, map[string]any{"empresa": "pessoal"}, codeForbidden}, {request, map[string]any{"request_id": "beta:x"}, codeForbidden}, {request, map[string]any{"request_id": 5}, -32602},
		{status, map[string]any{"empresa": []any{}, "session_id": nil}, 0}, {status, map[string]any{"session_id": "unknown:x"}, codeForbidden}, {status, map[string]any{"session_id": "X:y"}, 0}, {status, map[string]any{"session_id": "acme:"}, 0},
	} {
		if _, code := poll(token, c.name, nil, c.args); code != c.code {
			t.Errorf("%s %v: %d, want %d", c.name, c.args, code, c.code)
		}
	}
	for _, args := range []map[string]any{{"room": "site"}, {"empresa": "acme"}} {
		if _, code := poll(personal, status, nil, args); code != codeForbidden {
			t.Errorf("an agent without companies: %v: %d", args, code)
		}
	}

	from := map[string]any{}
	for _, name := range []string{inbox, status, request} {
		page, _ := poll(token, name, nil, nil)
		from[name] = page["cursor"]
	}
	ask := func(body string) string {
		var asked struct{ ID string }
		_ = json.Unmarshal([]byte(f.at(t, "acme", bobs, "send_message", map[string]any{"to": "@ana", "project": "home", "body": body, "ask": true}, sessionC)), &asked)
		if asked.ID == "" {
			t.Fatal("no request")
		}
		return asked.ID
	}
	first, second := ask("one"), ask("two")
	for _, id := range []string{first, second} {
		f.at(t, "acme", anas, "reply_request", map[string]any{"id": id, "status": "done", "result": "ok"}, sessionA)
	}
	f.session(t, "acme", anas, sessionD, true)
	f.mac(t, mm, personalAt(sessionB, false))
	for _, c := range []struct {
		name string
		args map[string]any
		want int
	}{
		{inbox, nil, 2}, {inbox, map[string]any{"kinds": []any{"request", "mention"}}, 2}, {inbox, map[string]any{"kinds": []any{"direct"}}, 0},
		{request, nil, 2}, {request, map[string]any{"request_id": "acme:" + first}, 1}, {request, map[string]any{"request_id": second}, 1}, {request, map[string]any{"request_id": "x"}, 0},
		{status, nil, 2}, {status, map[string]any{"empresa": "pessoal"}, 1}, {status, map[string]any{"empresa": []any{"pessoal", "acme"}}, 2}, {status, map[string]any{"session_id": "acme:"}, 1},
		{status, map[string]any{"session_id": "acme:" + sessionD}, 1}, {status, map[string]any{"session_id": sessionB}, 1}, {status, map[string]any{"session_id": "acme:" + sessionB}, 0},
		{status, map[string]any{"room": "nowhere"}, 0},
	} {
		page, code := poll(token, c.name, from[c.name], c.args)
		if events, _ := page["events"].([]any); code != 0 || len(events) != c.want {
			t.Errorf("%s %v: %d events, want %d: %v", c.name, c.args, len(events), c.want, page)
		}
	}
}

// serve puts the server on a real connection, for streams.
func (f *fixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(f.handler)
	s.Config.ReadTimeout = 2 * time.Second // a held answer must outlive it
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func TestAgentEventsStreamAndWait(t *testing.T) {
	f, ana, _ := team(t)
	mm := access(f.authenticate(t, ana, appClient, loopback))
	token, _ := f.connects(t, ana, "Muse", museCallback, url.Values{"company": {"acme"}, "personal": {"1"}})
	web := f.serve(t)
	finish := func(id string) { f.mac(t, mm, personalAt(id, true)); f.mac(t, mm, personalAt(id, false)) }
	open := func(params map[string]any) (chan map[string]any, *http.Response) {
		t.Helper()
		resp, err := web.Client().Do(modernRequest(web.URL, token, "events/stream", params, nil))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		if resp.Header.Get("Content-Type") != "text/event-stream" {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s", raw)
		}
		frames := make(chan map[string]any, 16)
		go func() {
			defer close(frames)
			for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
				if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
					var m map[string]any
					_ = json.Unmarshal([]byte(data), &m)
					frames <- m
				}
			}
		}()
		return frames, resp
	}
	next := func(frames chan map[string]any, method string) map[string]any {
		t.Helper()
		for {
			select {
			case m, ok := <-frames:
				if !ok {
					t.Fatalf("the stream closed before %s", method)
				}
				if m["method"] == method {
					return m["params"].(map[string]any)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("no %s", method)
			}
		}
	}
	frames, _ := open(map[string]any{"name": turn, "arguments": map[string]any{"session_id": "pessoal:" + sessionA}, "heartbeatMs": 5000})
	if active := next(frames, "notifications/events/active"); active["heartbeatMs"] != float64(5000) || active["_meta"].(map[string]any)["io.modelcontextprotocol/subscriptionId"] != float64(modernSeq) {
		t.Fatalf("%v", active)
	}
	began := time.Now()
	finish(sessionB)
	finish(sessionA)
	// lint:testclock far from both: the fault it looks for takes much longer
	if ev := next(frames, "notifications/events/event"); ev["data"].(map[string]any)["session_id"] != sessionA || ev["cursor"] == nil || time.Since(began) > 3*time.Second {
		t.Fatalf("%v after %v", ev, time.Since(began))
	}
	if beat := next(frames, "notifications/events/heartbeat"); beat["cursor"] == nil {
		t.Fatalf("%v", beat)
	}

	// The same wait as a tool, for agents without the extension.
	// lint:testclock the call is waiting by now; one that is not yet still gets its answer
	go func() { time.Sleep(300 * time.Millisecond); finish(sessionA) }()
	began = time.Now()
	// lint:testclock far from both: the fault it looks for takes much longer
	if out := f.tool(t, token, awaitToolName, map[string]any{"session": sessionA, "timeout_s": 10}); !strings.Contains(out, `"expirou":false`) || !strings.Contains(out, sessionA) || time.Since(began) > 5*time.Second {
		t.Fatalf("%s after %v", out, time.Since(began))
	}
	if out := f.tool(t, token, awaitToolName, map[string]any{"session": "nothing", "timeout_s": 1}); !strings.Contains(out, `"expirou":true`) {
		t.Fatal(out)
	}
	f.refused(t, token, awaitToolName, map[string]any{"timeout_s": 301}, "entre 1 e 300")

	// Eight streams for each connection; one more is refused.
	for range streamsEach - 1 {
		open(map[string]any{"name": turn})
	}
	resp, err := web.Client().Do(modernRequest(web.URL, token, "events/stream", map[string]any{"name": turn}, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var refused map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&refused)
	if codeOf(refused) != codeExhausted {
		t.Fatalf("%v", refused)
	}
	// Disconnecting ends a stream and a wait at once, and nothing comes after.
	waited := make(chan string, 1)
	go func() {
		w := f.mcpRaw("/mcp", token, "tools/call", map[string]any{"name": awaitToolName, "arguments": map[string]any{"timeout_s": 60}})
		waited <- w.Body.String()
	}()
	// lint:testclock the call is waiting by now; one that is not yet still gets its answer
	time.Sleep(200 * time.Millisecond)
	began = time.Now()
	last := count(f.s.readDB, `SELECT max(seq) FROM personal_events`)
	status(t, f.api("DELETE", "/me/agents/"+f.myAgents(t, mm)[0].ID, mm, ""), 204)
	finish(sessionA)
	select {
	case out := <-waited:
		if strings.Contains(out, sessionA) || !strings.Contains(out, `"isError":true`) {
			t.Fatalf("a wait outlived its connection: %s", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the wait goes on")
	}
	for m := range frames {
		if m["method"] != "notifications/events/event" {
			continue
		}
		var seq int
		_, _ = fmt.Sscanf(m["params"].(map[string]any)["eventId"].(string), "pessoal:%d", &seq)
		if seq > last {
			t.Fatalf("an event after the end: %v", m)
		}
	}
}

// Who leaves a company hears nothing more from it.
func TestAgentEventsEndWithTheMembership(t *testing.T) {
	f, ana, bob := team(t)
	acme := f.computer(t, ana, "acme")
	token, _ := f.connects(t, bob, "Muse", museCallback, url.Values{"company": {"acme"}, "personal": {"1"}})
	waited := make(chan string, 1)
	go func() {
		w := f.mcpRaw("/mcp", token, "tools/call", map[string]any{"name": awaitToolName, "arguments": map[string]any{"empresa": "acme", "tipo": "megamind.session.status", "timeout_s": 30}})
		waited <- w.Body.String()
	}()
	// lint:testclock the call is waiting by now; one that is not yet still gets its answer
	time.Sleep(300 * time.Millisecond)
	f.s.changeMember("acme", f.accountOf(ana).ID, f.accountOf(bob).ID, "")
	f.session(t, "acme", acme, sessionC, true)
	select {
	case out := <-waited:
		if strings.Contains(out, sessionC) || !strings.Contains(out, "Reconecte") {
			t.Fatalf("%s", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait goes on")
	}
	if _, out := f.modern(t, token, "events/poll", map[string]any{"name": turn, "arguments": map[string]any{"empresa": "acme"}}, nil); codeOf(out) != codeForbidden {
		t.Fatalf("%v", out)
	}
}

// --- webhooks ---

type receiver struct {
	mu     sync.Mutex
	key    []byte
	silent bool
	bad    int
	got    chan map[string]any
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	mac := hmac.New(sha256.New, rc.key)
	fmt.Fprintf(mac, "%s.%s.", r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp"))
	mac.Write(raw)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if !strings.Contains(" "+r.Header.Get("webhook-signature")+" ", " v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil))+" ") {
		rc.bad++
		w.WriteHeader(401)
		return
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	if body["type"] == "verification" {
		if !rc.silent {
			_ = json.NewEncoder(w).Encode(map[string]any{"challenge": body["challenge"]})
		}
		return
	}
	body["webhook-id"], body["subscription"] = r.Header.Get("webhook-id"), r.Header.Get("X-MCP-Subscription-Id")
	rc.got <- body
}

func TestAgentWebhook(t *testing.T) {
	f, ana, _ := team(t)
	mm := access(f.authenticate(t, ana, appClient, loopback))
	token, _ := f.connects(t, ana, "Muse", museCallback, url.Values{"personal": {"1"}})
	key, key2 := []byte(strings.Repeat("k", 32)), []byte(strings.Repeat("n", 32))
	secretOf := func(key []byte) string { return "whsec_" + base64.StdEncoding.EncodeToString(key) }
	rc := &receiver{key: key, got: make(chan map[string]any, 8)}
	endpoint := httptest.NewTLSServer(rc)
	t.Cleanup(endpoint.Close)
	// The name resolves to a public address, and the test takes the call.
	client := publicClient(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	},
		func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "8.8.8.8:443" {
				t.Errorf("dialed %s, not the address that was checked", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, endpoint.Listener.Addr().String())
		})
	tls := endpoint.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	client.Transport.(*http.Transport).TLSClientConfig = tls
	f.s.webhooks.client = client
	f.start(t)
	eventually(t, func() bool { f.s.webhooks.mu.Lock(); defer f.s.webhooks.mu.Unlock(); return f.s.webhooks.ctx != nil })
	const at = "https://example.com"
	args := map[string]any{"session_id": sessionA}
	subscribe := func(url, secret string) map[string]any {
		t.Helper()
		_, out := f.modern(t, token, "events/subscribe", map[string]any{"name": turn, "arguments": args, "delivery": map[string]any{"mode": "webhook", "url": url, "secret": secret}, "ttlMs": 60000}, nil)
		return out
	}
	finish := func(id string) { f.mac(t, mm, personalAt(id, true)); f.mac(t, mm, personalAt(id, false)) }
	for _, c := range [][2]string{{"http://example.com/hook", secretOf(key)}, {at + "/hook", "whsec_short"}, {at + "/hook", "secret"}, {"https://u:p@example.com/hook", secretOf(key)}} {
		if out := subscribe(c[0], c[1]); codeOf(out) != -32602 {
			t.Fatalf("%v: %v", c, out)
		}
	}
	rc.silent = true
	if out := subscribe(at+"/noecho", secretOf(key)); codeOf(out) != codeCallback || !strings.Contains(jsonText(out), "challenge_failed") {
		t.Fatalf("%v", out)
	}
	rc.silent = false
	res, ok := subscribe(at+"/hook", secretOf(key))["result"].(map[string]any)
	if !ok || !strings.HasPrefix(res["id"].(string), "sub_") || res["refreshBefore"] == nil || res["cursor"] == nil {
		t.Fatalf("%v", res)
	}
	var stored []byte
	scan(f.s.readDB.QueryRow(`SELECT secret FROM webhook_subs`), &stored)
	if strings.Contains(string(stored), string(key)) {
		t.Fatal("the secret is stored as it is")
	}
	delivery := func() map[string]any {
		t.Helper()
		select {
		case body := <-rc.got:
			return body
		case <-time.After(10 * time.Second):
			t.Fatal("no delivery")
		}
		return nil
	}
	finish(sessionB)
	finish(sessionA)
	if body := delivery(); body["subscription"] != res["id"] || !strings.HasPrefix(body["webhook-id"].(string), "msg_") || body["name"] != turn || body["data"].(map[string]any)["session_id"] != sessionA || body["cursor"] == nil {
		t.Fatalf("%v", body)
	}
	// Refresh: same subscription, its state, no second delivery.
	eventually(t, func() bool { return count(f.s.readDB, `SELECT count(*) FROM webhook_subs WHERE last_delivery>0`) == 1 })
	again := subscribe(at+"/hook", secretOf(key))["result"].(map[string]any)
	if state := again["deliveryStatus"].(map[string]any); again["id"] != res["id"] || state["active"] != true || state["lastDeliveryAt"] == nil {
		t.Fatalf("%v", again)
	}
	// A new secret: both sign for a while.
	subscribe(at+"/hook", secretOf(key2))
	finish(sessionA)
	delivery()
	rc.mu.Lock()
	rc.key = key2
	rc.mu.Unlock()
	finish(sessionA)
	delivery()
	unsubscribe := map[string]any{"name": turn, "arguments": args, "delivery": map[string]any{"url": at + "/hook"}}
	if _, out := f.modern(t, token, "events/unsubscribe", unsubscribe, nil); out["result"] == nil {
		t.Fatalf("%v", out)
	}
	if _, out := f.modern(t, token, "events/unsubscribe", unsubscribe, nil); codeOf(out) != codeNotFound {
		t.Fatalf("%v", out)
	}
	finish(sessionA)
	select {
	case body := <-rc.got:
		t.Fatalf("delivered after unsubscribing: %v", body)
	case <-time.After(300 * time.Millisecond):
	}
	// The connection ends: the address is told, and gets nothing after.
	subscribe(at+"/hook", secretOf(key2))
	status(t, f.api("DELETE", "/me/agents/"+f.myAgents(t, mm)[0].ID, mm, ""), 204)
	finish(sessionA)
	if body := delivery(); body["type"] != "terminated" {
		t.Fatalf("%v", body)
	}
	eventually(t, func() bool { return count(f.s.readDB, `SELECT count(*) FROM webhook_subs`) == 0 })
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.bad != 0 {
		t.Fatalf("%d deliveries with a wrong signature", rc.bad)
	}
}

func TestPublicAddresses(t *testing.T) {
	for addr, ok := range map[string]bool{"8.8.8.8": true, "2606:4700::1111": true, "127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false, "fd00::1": false, "fe80::1": false, "fec0::1": false, "::ffff:127.0.0.1": false, "198.18.0.1": false} {
		if publicIP(netip.MustParseAddr(addr)) != ok {
			t.Errorf("%s: want %v", addr, ok)
		}
	}
	if _, err := publicClient(nil, nil).Get("https://127.0.0.1/"); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("%v", err)
	}
}

// --- skills ---

// The skills of every company of the person, through the one address: with the
// extension or with the plain tool, and to nobody outside the company.
func TestAgentSkills(t *testing.T) {
	f, ana, bob := team(t)
	publish := func(slug, name, file, text string) {
		t.Helper()
		path := filepath.Join(f.s.companyDir(slug), "skills", name, file)
		must(os.MkdirAll(filepath.Dir(path), 0o755))
		must(os.WriteFile(path, []byte(text), 0o600))
	}
	front := func(name string) string {
		return "---\nname: " + name + "\ndescription: Como operar.\n---\nCorpo de " + name + "\n"
	}
	publish("acme", "acme-ops", "SKILL.md", front("acme-ops"))
	publish("acme", "acme-ops", "references/note one.md", strings.Repeat("é", skillPage+5))
	publish("acme", "acme-ops", "references/logins.md", "never served")
	publish("beta", "beta-ops", "SKILL.md", front("beta-ops"))
	anas, _ := f.connects(t, ana, "Muse", museCallback, everything)
	bobs, _ := f.connects(t, bob, "Dots", claudeCallback, url.Values{"company": {"acme"}, "personal": {"1"}})
	personal, _ := f.connects(t, ana, "Claude", claudeCallback, url.Values{"personal": {"1"}})
	const acme, beta, note = "skill://acme/acme-ops/SKILL.md", "skill://beta/beta-ops/SKILL.md", "skill://acme/acme-ops/references/note%20one.md"

	type entry struct {
		Company, URI string
		Resources    []struct {
			URI, Digest string
			Size        int
		}
	}
	list := func(token string) (uris []string) {
		var page struct{ Skills []entry }
		if err := json.Unmarshal(f.mcp(t, token, "skills/list", map[string]any{}).Result, &page); err != nil {
			t.Fatal(err)
		}
		for _, e := range page.Skills {
			uris = append(uris, e.URI)
			if !strings.HasPrefix(e.URI, "skill://"+e.Company+"/") {
				t.Fatalf("%+v", e)
			}
			for _, r := range e.Resources {
				var c struct{ Contents []struct{ URI, Text string } }
				if json.Unmarshal(f.mcp(t, token, "resources/read", map[string]any{"uri": r.URI}).Result, &c) != nil || len(c.Contents) != 1 || c.Contents[0].URI != r.URI ||
					len(c.Contents[0].Text) != r.Size || r.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(c.Contents[0].Text))) {
					t.Fatalf("%+v", r)
				}
			}
			var one struct{ Skill entry }
			if json.Unmarshal(f.mcp(t, token, "skills/get", map[string]any{"uri": e.URI}).Result, &one) != nil || jsonText(one.Skill) != jsonText(e) {
				t.Fatalf("%+v", one)
			}
		}
		return
	}
	if got := list(anas); !slices.Equal(got, []string{acme, beta}) {
		t.Fatalf("%v", got)
	}
	if got := list(bobs); !slices.Equal(got, []string{acme}) {
		t.Fatalf("%v", got)
	}
	if got := list(personal); got != nil {
		t.Fatalf("%v", got)
	}
	if r := f.mcp(t, bobs, "resources/list", nil); !strings.Contains(string(r.Result), acme) || strings.Contains(string(r.Result), "beta") {
		t.Fatalf("%s", r.Result)
	}
	// The same answer for a company of others, one that does not exist, and
	// what is not there or not served.
	for _, uri := range []string{beta, "skill://gamma/x/SKILL.md", "skill://acme/nothing/SKILL.md", "skill://acme/acme-ops/references/logins.md", "skill://acme/../beta/beta-ops/SKILL.md", "skill://acme/acme-ops/%2e%2e/x",
		"skill://acme-ops/SKILL.md", "https://acme/acme-ops/SKILL.md", "acme/acme-ops/SKILL.md", "skill://ACME/acme-ops/SKILL.md", ""} {
		for _, method := range []string{"skills/get", "resources/read"} {
			if e := f.mcp(t, bobs, method, map[string]any{"uri": uri}).Error; e == nil || e.Code != -32602 || e.Message != "Invalid params" || e.Data != nil {
				t.Errorf("%s %q: %+v", method, uri, e)
			}
		}
		if uri != "" {
			if text, failed := f.toolAt(t, "/mcp", bobs, skillsTool, map[string]any{"uri": uri}); !failed || text != noSkill {
				t.Errorf("%q: %s", uri, text)
			}
		}
	}

	// The plain tool: the list, and a file in pieces.
	if out := f.tool(t, anas, skillsTool, nil); !strings.Contains(out, acme) || !strings.Contains(out, beta) || !strings.Contains(out, "Como operar.") || strings.Contains(out, "logins") {
		t.Fatal(out)
	}
	if out := f.tool(t, bobs, skillsTool, map[string]any{"uri": acme}); !strings.Contains(out, "Corpo de acme-ops") {
		t.Fatal(out)
	}
	var piece struct {
		Texto          string
		Proximo_offset int
	}
	_ = json.Unmarshal([]byte(f.tool(t, bobs, skillsTool, map[string]any{"uri": note})), &piece)
	if len([]rune(piece.Texto)) != skillPage || piece.Proximo_offset != skillPage {
		t.Fatalf("%d %d", len(piece.Texto), piece.Proximo_offset)
	}
	_ = json.Unmarshal([]byte(f.tool(t, bobs, skillsTool, map[string]any{"uri": note, "offset": skillPage})), &piece)
	if piece.Texto != "ééééé" {
		t.Fatalf("%q", piece.Texto)
	}
	// A client that says it has the extension does not get the tool too.
	knows := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{skillsExtension: map[string]any{}}}}}
	if _, out := f.modern(t, bobs, "tools/list", knows, nil); strings.Contains(jsonText(out), `"name":"`+skillsTool+`"`) {
		t.Fatal("the tool is offered next to the extension")
	}
	if _, out := f.modern(t, bobs, "resources/read", map[string]any{"uri": acme}, nil); !strings.Contains(jsonText(out), "Corpo de acme-ops") || out["result"].(map[string]any)["resultType"] != "complete" {
		t.Fatalf("%v", out)
	}

	// The person's mm asks for the companies it is registered in.
	mm := access(f.authenticate(t, ana, appClient, loopback))
	mine := func(method, uri string, companies ...string) string {
		w := f.api("POST", "/me/skills", mm, jsonText(map[string]any{"method": method, "uri": uri, "companies": companies}))
		status(t, w, 200)
		return w.Body.String()
	}
	if out := mine("skills/list", "", "acme", "gamma"); !strings.Contains(out, acme) || strings.Contains(out, "beta") {
		t.Fatal(out)
	}
	if out := mine("resources/read", beta, "acme"); !strings.Contains(out, "-32602") {
		t.Fatal(out)
	}
	if out := mine("resources/read", beta, "beta"); !strings.Contains(out, "Corpo de beta-ops") {
		t.Fatal(out)
	}
	status(t, f.api("POST", "/me/skills", bobs, `{"method":"skills/list","companies":["acme"]}`), 401)

	// Out of the company: not a trace of it.
	f.s.changeMember("acme", f.accountOf(ana).ID, f.accountOf(bob).ID, "")
	if got := list(bobs); got != nil {
		t.Fatalf("%v", got)
	}
	if e := f.mcp(t, bobs, "resources/read", map[string]any{"uri": acme}).Error; e == nil || e.Code != -32602 {
		t.Fatalf("%+v", e)
	}
	f.refused(t, bobs, skillsTool, map[string]any{"uri": acme}, noSkill)
}

// An owner publishes a skill with mm. It comes whole or not at all, and only
// the owner of that company may.
func TestPublishSkill(t *testing.T) {
	f, ana, bob := team(t)
	anas, bobs := access(f.authenticate(t, ana, appClient, loopback)), access(f.authenticate(t, bob, appClient, loopback))
	muse, _ := f.connects(t, ana, "Muse", museCallback, everything)
	dots, _ := f.connects(t, bob, "Dots", claudeCallback, url.Values{"company": {"acme"}})
	front := func(name, text string) string {
		return "---\nname: " + name + "\ndescription: Como operar.\n---\n" + text
	}
	put := func(token, at string, files map[string]string) *httptest.ResponseRecorder {
		raw := map[string][]byte{}
		for name, text := range files {
			raw[name] = []byte(text)
		}
		return f.api("PUT", "/me/skills/"+at, token, jsonText(map[string]any{"files": raw}))
	}
	refused := func(w *httptest.ResponseRecorder, code int, name string) {
		t.Helper()
		status(t, w, code)
		if got := parse[map[string]string](t, w)["error"]; got != name {
			t.Fatalf("%s, want %s", got, name)
		}
	}
	read := func(uri string) string {
		out, _ := f.toolAt(t, "/mcp", dots, skillsTool, map[string]any{"uri": uri})
		return out
	}
	const ops = "skill://acme/ops/SKILL.md"

	status(t, put(anas, "acme/ops", map[string]string{"SKILL.md": front("ops", "um"), "references/mapa.md": "aqui", "scripts/x.sh": "echo"}), 204)
	if !strings.Contains(read(ops), "um") || !strings.Contains(read("skill://acme/ops/references/mapa.md"), "aqui") {
		t.Fatal("the member's agent does not read it")
	}
	// Whole: what the new version does not have is gone.
	status(t, put(anas, "acme/ops", map[string]string{"SKILL.md": front("ops", "dois")}), 204)
	if !strings.Contains(read(ops), "dois") || read("skill://acme/ops/references/mapa.md") != noSkill {
		t.Fatal("not replaced")
	}

	refused(put(bobs, "acme/ops", map[string]string{"SKILL.md": front("ops", "bob")}), 403, "forbidden")
	refused(f.api("DELETE", "/me/skills/acme/ops", bobs, ""), 403, "forbidden")
	refused(put(bobs, "beta/ops", map[string]string{"SKILL.md": front("ops", "bob")}), 403, "forbidden")
	refused(put(anas, "gamma/ops", map[string]string{"SKILL.md": front("ops", "x")}), 403, "forbidden")
	for _, token := range []string{muse, dots, ""} { // an agent is not its owner's mm
		status(t, put(token, "acme/ops", map[string]string{"SKILL.md": front("ops", "agent")}), 401)
	}
	good := front("ops", "x")
	for _, files := range []map[string]string{
		nil, {"SKILL.md": "no header"}, {"SKILL.md": front("other", "x")}, {"x.md": "x"},
		{"SKILL.md": good, "references/logins.md": "x"}, {"SKILL.md": good, "../beta.md": "x"}, {"SKILL.md": good, "/etc/x": "x"},
		{"SKILL.md": good, ".skillignore": "SKILL.md"}, {"SKILL.md": good, "a/.git/config": "x"}, {"SKILL.md": good, `a\b`: "x"},
		{"SKILL.md": good, "a": "x", "a/b": "x"}, {"SKILL.md": good, "big": strings.Repeat("x", 1<<20+1)},
	} {
		refused(put(anas, "acme/ops", files), 409, "invalid_skill")
	}
	for _, name := range []string{"Ops", "..%2Fbeta", ".new-1", strings.Repeat("a", 65)} {
		refused(put(anas, "acme/"+name, map[string]string{"SKILL.md": good}), 409, "invalid_skill")
	}
	if w := put(anas, "acme/ops", map[string]string{"SKILL.md": good, "big": strings.Repeat("x", skillWriteBody)}); w.Code != 400 {
		t.Fatalf("too large: %d", w.Code)
	}
	if !strings.Contains(read(ops), "dois") {
		t.Fatal("a refused one changed the skill")
	}
	dir := filepath.Join(f.s.companyDir("acme"), "skills")
	if left, err := os.ReadDir(dir); err != nil || len(left) != 1 {
		t.Fatalf("left behind: %v %v", left, err)
	}

	// Next to the company's repository, which keeps its own skills.
	repo := t.TempDir()
	must(os.MkdirAll(filepath.Join(repo, "deploy"), 0o755))
	must(os.WriteFile(filepath.Join(repo, "deploy", "SKILL.md"), []byte(front("deploy", "do repositório")), 0o600))
	t.Setenv("ACME_SKILLS_DIR", repo)
	if out := f.tool(t, dots, skillsTool, nil); !strings.Contains(out, "skill://acme/deploy/") || !strings.Contains(out, ops) {
		t.Fatal(out)
	}
	if !strings.Contains(read("skill://acme/deploy/SKILL.md"), "do repositório") || !strings.Contains(read(ops), "dois") {
		t.Fatal("one hides the other")
	}
	refused(put(anas, "acme/deploy", map[string]string{"SKILL.md": front("deploy", "x")}), 409, "skill_in_repository")
	refused(f.api("DELETE", "/me/skills/acme/deploy", anas, ""), 409, "skill_in_repository")

	refused(f.api("DELETE", "/me/skills/acme/nothing", anas, ""), 404, "no_skill")
	status(t, f.api("DELETE", "/me/skills/acme/ops", anas, ""), 204)
	if left, _ := os.ReadDir(dir); read(ops) != noSkill || len(left) != 0 {
		t.Fatalf("not removed: %v", left)
	}
}

// One setting for every company would show the notes of one to another.
func TestSkillsFolderIsPerCompany(t *testing.T) {
	f, ana, _ := team(t)
	dir := t.TempDir()
	must(os.MkdirAll(filepath.Join(dir, "acme-ops"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "acme-ops", "SKILL.md"), []byte("---\nname: acme-ops\ndescription: x\n---\n"), 0o600))
	token, _ := f.connects(t, ana, "Muse", museCallback, everything)
	t.Setenv("MEGAMIND_SKILLS_DIR", dir)
	if out := f.tool(t, token, skillsTool, nil); strings.Contains(out, "acme-ops") {
		t.Fatalf("the shared folder is served: %s", out)
	}
	t.Setenv("MEGAMIND_URL", issuer)
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "_SKILLS_DIR") {
		t.Fatalf("the operator is not told: %v", err)
	}
	t.Setenv("ACME_SKILLS_DIR", dir)
	if out := f.tool(t, token, skillsTool, nil); !strings.Contains(out, "skill://acme/acme-ops/") || strings.Contains(out, "skill://beta/") {
		t.Fatal(out)
	}
}

// --- machines ---

type owned struct {
	vms       []map[string]any
	operators map[string][]string
	mac, wa   map[string]any
	sync      map[string]string
}

func (o owned) load(t *testing.T) *remote.Targets {
	t.Helper()
	for name, v := range map[string]any{"MEGAMIND_VMS_JSON": o.vms, "MEGAMIND_VM_OPERATORS_JSON": o.operators, "MEGAMIND_MAC_JSON": o.mac, "MEGAMIND_WHATSAPP_JSON": o.wa, "MEGAMIND_OWNERS_SYNC_HOOKS_JSON": o.sync} {
		if raw := jsonText(v); raw != "null" {
			t.Setenv(name, raw)
		} else {
			t.Setenv(name, "")
		}
	}
	targets, err := remote.Load()
	if err != nil {
		t.Fatal(err)
	}
	return targets
}

func machine(t *testing.T, extra ...any) (map[string]any, chan string) {
	target, commands := remote.TestMachine(t)
	for i := 0; i < len(extra); i += 2 {
		target[extra[i].(string)] = extra[i+1]
	}
	return target, commands
}

func macOf(t *testing.T, email string) *remote.Targets {
	target, _ := machine(t, "owners", []string{email})
	return owned{mac: target}.load(t)
}

// with starts the server again with these machines.
func (f *fixture) with(t *testing.T, o owned) {
	t.Helper()
	f.s.Close()
	c := f.s.Config
	c.Machines = o.load(t)
	f.open(t, c)
}

func TestAgentMachines(t *testing.T) {
	f, ana, bob := team(t)
	app, commands := machine(t, "id", "app", "empresa", "acme", "label", "Acme app")
	other, others := machine(t, "id", "app", "empresa", "beta")
	marker := filepath.Join(t.TempDir(), "synced")
	hook := filepath.Join(t.TempDir(), "hook")
	must(os.WriteFile(hook, []byte("#!/bin/sh\necho ran >> "+marker+"\n"), 0o755))
	f.with(t, owned{vms: []map[string]any{app, other}, operators: map[string][]string{"acme": {"bob@example.com"}}, sync: map[string]string{"acme": hook}})
	f.start(t)

	// Its own box, not marked, for whoever may operate them.
	client := f.registerAgent(t, "", "Muse", museCallback)
	page, _ := f.asks(t, bob, "", agentQuery(client, museCallback))
	if !strings.Contains(page, `name="machines" value="1">`) || !strings.Contains(page, "acme:app") || strings.Contains(page, "beta:app") {
		t.Fatalf("%s", page)
	}
	if page, _ := f.asks(t, ana, "", agentQuery(client, museCallback)); strings.Contains(page, `name="machines"`) {
		t.Fatal("offered to somebody who is no operator")
	}
	chosen := url.Values{"company": {"acme"}, "machines": {"1"}}
	token, _ := f.connects(t, bob, "Muse", museCallback, chosen)
	plain, _ := f.connects(t, bob, "Dots", claudeCallback, url.Values{"company": {"acme"}})
	forged, _ := f.connects(t, ana, "x", claudeCallback, url.Values{"company": {"acme", "beta"}, "machines": {"1"}})
	for _, no := range []string{plain, forged} {
		if strings.Contains(string(f.mcp(t, no, "tools/list", nil).Result), "vm_exec") {
			t.Fatal("machines nobody gave")
		}
		f.refused(t, no, "vm_exec", map[string]any{"vm": "acme:app", "comando": "id"}, "Nenhuma VM")
		f.refused(t, no, "vms", nil, "Nenhuma VM")
	}
	if out := f.tool(t, token, "vms", nil); !strings.Contains(out, "acme:app") || strings.Contains(out, "beta:app") {
		t.Fatal(out)
	}
	run := func(vm, command string) (string, bool) {
		return f.toolAt(t, "/mcp", token, "vm_exec", map[string]any{"vm": vm, "comando": command})
	}
	if out, failed := run("beta:app", "id"); !failed || !strings.Contains(out, "não autorizada") {
		t.Fatalf("a machine of another company: %s", out)
	}
	f.tool(t, token, "vm_status", map[string]any{"vm": "acme:app"})
	if cmd := <-commands; !strings.Contains(cmd, "docker ps") {
		t.Fatal(cmd)
	}
	f.tool(t, token, "vm_logs", map[string]any{"vm": "acme:app", "container": "app-web.1", "linhas": 500, "since": "2h"})
	if cmd := <-commands; cmd != "'docker' 'logs' '--tail' '500' '--since' '2h' '--' 'app-web.1'" {
		t.Fatal(cmd)
	}
	out, failed := run("acme:app", "large fake; echo ghp_fixture_segredo; exit 7")
	var large struct {
		Stdout      string
		Exit_code   *int
		Truncado    bool
		Bytes_saida int
	}
	_ = json.Unmarshal([]byte(out), &large)
	if !failed || large.Exit_code == nil || *large.Exit_code != 7 || !large.Truncado || len(large.Stdout) != 64<<10 || large.Bytes_saida != 70<<10 {
		t.Fatalf("%d %d %v", len(large.Stdout), large.Bytes_saida, large.Exit_code)
	}
	if cmd := <-commands; !strings.Contains(cmd, "'megamind-vm' 'large fake; echo ghp_fixture_segredo; exit 7' '60'") || !strings.HasPrefix(cmd, "'sudo' '-n' 'bash' '-c'") {
		t.Fatal(cmd)
	}
	// The company's own history, whole and before the command; the list every
	// member reads shows only the program.
	history := func(q string, v ...any) { t.Helper(); f.s.company("acme").QueryForTest(q, v...) }
	var phases, users int
	var command, preview string
	history(`SELECT count(*),count(DISTINCT user),max(command) FROM mm_ops_exec_audit WHERE command LIKE 'large%'`, &phases, &users, &command)
	history(`SELECT max(preview) FROM mm_ops_activity WHERE preview<>''`, &preview)
	if phases != 2 || users != 1 || command != "large fake; echo ghp_fixture_segredo; exit 7" || preview != "large" {
		t.Fatalf("%d %d %q %q", phases, users, command, preview)
	}
	var account, target, tool, first string
	var exit, size int
	if !scan(f.s.readDB.QueryRow(`SELECT account,target,tool,command,exit_code,output_bytes FROM ssh_audit WHERE tool='vm_exec'`), &account, &target, &tool, &first, &exit, &size) || account != f.accountOf(bob).ID || target != "acme:app" || first != "large" || exit != 7 || size != 70<<10 {
		t.Fatalf("%s %s %s %d %d", account, target, first, exit, size)
	}

	// Disconnecting stops a command in progress; so does leaving the company.
	mm := access(f.authenticate(t, bob, appClient, loopback))
	stops := func(end func()) {
		t.Helper()
		done := make(chan string, 1)
		go func() { out, _ := run("acme:app", "sleep fake"); done <- out }()
		select {
		case <-commands:
		case <-time.After(5 * time.Second):
			t.Fatal("it never started")
		}
		end()
		select {
		case out := <-done:
			if !strings.Contains(out, "cancelada") {
				t.Fatal(out)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the command goes on")
		}
	}
	stops(func() {
		for _, v := range f.myAgents(t, mm) {
			if v.Name == "Muse" {
				status(t, f.api("DELETE", "/me/agents/"+v.ID, mm, ""), 204)
			}
		}
	})
	token, _ = f.connects(t, bob, "Muse", museCallback, chosen)
	stops(func() { f.s.changeMember("acme", f.accountOf(ana).ID, f.accountOf(bob).ID, "") })
	if out, failed := run("acme:app", "id"); !failed || !strings.Contains(out, "Nenhuma VM") {
		t.Fatal(out)
	}
	eventually(t, func() bool { raw, _ := os.ReadFile(marker); return string(raw) == "ran\n" })
	eventually(t, func() bool { return count(f.s.readDB, `SELECT count(*) FROM owners_sync`) == 0 })
	select {
	case cmd := <-others:
		t.Fatalf("the other company's machine ran %s", cmd)
	case cmd := <-commands:
		t.Fatalf("a refused command ran: %s", cmd)
	default:
	}
	// So does closing the company.
	t.Setenv("BETA_VM_MEMBERS", "1")
	token, _ = f.connects(t, ana, "Muse", museCallback, url.Values{"company": {"beta"}, "machines": {"1"}})
	done := make(chan string, 1)
	go func() { out, _ := run("beta:app", "sleep fake"); done <- out }()
	<-others
	f.s.closeCompany("beta", f.accountOf(ana).ID)
	select {
	case out := <-done:
		if !strings.Contains(out, "cancelada") && !strings.Contains(out, "auditoria") {
			t.Fatal(out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command goes on")
	}
}

// The Mac and the WhatsApp have their own address, client, consent and token.
func TestAgentPersonalConnector(t *testing.T) {
	f, ana, bob := team(t)
	mac, commands := machine(t, "owners", []string{"ana@example.com"})
	wa := remote.TestWhatsApp(t)
	wa.Target["owners"] = []string{"ana@example.com"}
	f.with(t, owned{mac: mac, wa: wa.Target})
	const prefix, at = "/pessoal", "/pessoal/mcp"
	here, there := f.registerAgent(t, prefix, "Muse", museCallback), f.registerAgent(t, "", "Muse", museCallback)
	// A client of one address is unknown at the other.
	status(t, f.request(ana, "GET", prefix+"/authorize?"+agentQuery(there, museCallback).Encode(), "", "", ""), 400)
	status(t, f.request(ana, "GET", "/authorize?"+agentQuery(here, museCallback).Encode(), "", "", ""), 400)
	errorCode(t, f.request(bob, "GET", prefix+"/authorize?"+agentQuery(here, museCallback).Encode(), "", "", ""), 403, "access_denied")
	page, consent := f.asks(t, ana, prefix, agentQuery(here, museCallback))
	if !strings.Contains(page, "Mac: executar comandos") || !strings.Contains(page, "WhatsApp: ler conversas") || strings.Contains(page, `name="company"`) || !strings.Contains(page, `action="/pessoal/authorize"`) {
		t.Fatal(page)
	}
	// Its consent does not open the other address either.
	errorCode(t, f.decides(ana, "", url.Values{"consent": {consent}, "decision": {"connect"}, "company": {"acme"}}), 400, "invalid_client")
	grant := f.approves(t, ana, prefix, here, museCallback, everything)
	errorCode(t, f.agentToken("", grant), 400, "invalid_grant")
	wrong := url.Values{}
	for k, v := range grant {
		wrong[k] = v
	}
	wrong.Set("resource", issuer+"/mcp")
	errorCode(t, f.agentToken(prefix, wrong), 400, "invalid_target")
	w := f.agentToken(prefix, grant)
	status(t, w, 200)
	token := access(parse[map[string]any](t, w))
	main, _ := f.connects(t, ana, "Claude", claudeCallback, everything)
	status(t, f.mcpRaw("/mcp", token, "ping", nil), 401)
	status(t, f.mcpRaw(at, main, "ping", nil), 401)

	list := func(path, token string) string {
		w := f.mcpRaw(path, token, "tools/list", nil)
		status(t, w, 200)
		return string(parse[rpcReply](t, w).Result)
	}
	mine := list(at, token)
	for _, want := range []string{"mac_exec", "mac_open", "mac_read_file", "mac_list_dir", "whatsapp_chat_history", "whatsapp_chat_send_message"} {
		if !strings.Contains(mine, `"`+want+`"`) {
			t.Errorf("no %s", want)
		}
	}
	if strings.Contains(mine, "send_message\"") && !strings.Contains(mine, "whatsapp_chat_send_message") || strings.Contains(mine, "pessoal_") || strings.Contains(mine, "empresas") || strings.Contains(list("/mcp", main), "mac_") {
		t.Error("tools of one address at the other")
	}
	for path, name := range map[string]string{at: "vms", "/mcp": "mac_exec"} {
		tok := map[string]string{at: token, "/mcp": main}[path]
		if out, failed := f.toolAt(t, path, tok, name, nil); !failed || !strings.Contains(out, "desconhecida") {
			t.Errorf("%s at %s: %s", name, path, out)
		}
	}
	if w := f.mcpRaw(at, token, "skills/list", nil); !strings.Contains(w.Body.String(), "-32601") {
		t.Error("skills at the other address")
	}
	if out, failed := f.toolAt(t, at, token, "mac_exec", map[string]any{"comando": "echo oi"}); failed {
		t.Fatal(out)
	}
	if cmd := <-commands; cmd != "'/bin/bash' '-lc' 'echo oi'" {
		t.Fatal(cmd)
	}
	began := time.Now()
	// lint:testclock far from both: the fault it looks for takes much longer
	if out, failed := f.toolAt(t, at, token, "mac_exec", map[string]any{"comando": "sleep fake", "timeout_segundos": 1}); !failed || !strings.Contains(out, "Tempo limite") || time.Since(began) > 4*time.Second {
		t.Fatal(out)
	}
	<-commands
	raw := f.mcpRaw(at, token, "tools/call", map[string]any{"name": "whatsapp_chat_history", "arguments": map[string]any{"chat_id": "chat-1"}})
	if !strings.Contains(raw.Body.String(), "histórico preservado") || !strings.Contains(raw.Body.String(), `"items":["mensagem"]`) {
		t.Fatal(raw.Body)
	}
	if raw := f.mcpRaw(at, token, "tools/call", map[string]any{"name": "whatsapp_chat_history", "arguments": map[string]any{"chat_id": "rpc-error"}}); !strings.Contains(raw.Body.String(), `"error":{"code":-32603`) {
		t.Fatal(raw.Body)
	}
	// No longer an owner: the next call is refused.
	f.with(t, owned{mac: func() map[string]any { mac["owners"] = []string{"bob@example.com"}; return mac }()})
	if out, failed := f.toolAt(t, at, token, "mac_exec", map[string]any{"comando": "id"}); !failed || !strings.Contains(out, "não autorizado") {
		t.Fatal(out)
	}
	// Its page opens 10 times a minute, for each address and each client.
	f.s.agentRate = minuteRate{}
	for range personalRate {
		f.asks(t, bob, prefix, agentQuery(here, museCallback))
	}
	again := f.registerAgent(t, prefix, "Dots", claudeCallback)
	if w := f.request(bob, "GET", prefix+"/authorize?"+agentQuery(again, claudeCallback).Encode(), "", "", ""); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("by address: %d", w.Code)
	}
	elsewhere := &browserTest{session: bob.session, ip: "198.51.100.7"}
	errorCode(t, f.request(elsewhere, "GET", prefix+"/authorize?"+agentQuery(here, museCallback).Encode(), "", "", ""), 429, "temporarily_unavailable")
	f.asks(t, elsewhere, prefix, agentQuery(again, claudeCallback))
	// Ending one address leaves the other.
	mm := access(f.authenticate(t, ana, appClient, loopback))
	for _, v := range f.myAgents(t, mm) {
		if v.Name == "Muse" {
			status(t, f.api("DELETE", "/me/agents/"+v.ID, mm, ""), 204)
		}
	}
	status(t, f.mcpRaw(at, token, "ping", nil), 401)
	f.tool(t, main, "empresas", nil)
}

// Between the request and the connection to the Mac or the phone, the agent was
// disconnected, or its account stopped being the owner's: nothing runs.
func TestPersonalMachinesCheckAgain(t *testing.T) {
	f, ana, _ := team(t)
	mac, commands := machine(t, "owners", []string{"ana@example.com"})
	wa := remote.TestWhatsApp(t)
	wa.Target["owners"] = []string{"ana@example.com"}
	f.with(t, owned{mac: mac, wa: wa.Target})
	client := f.registerAgent(t, "/pessoal", "Muse", museCallback)
	status(t, f.agentToken("/pessoal", f.approves(t, ana, "/pessoal", client, museCallback, nil)), 200)
	g, ok := f.s.liveAgent(count1(f, `SELECT family FROM agent_connections`))
	if !ok {
		t.Fatal("not connected")
	}
	call := func(when string, refused bool) {
		t.Helper()
		for name, args := range map[string]map[string]any{"mac_exec": {"comando": "id"}, "whatsapp_accounts": {}} {
			if r := f.s.runMachineTool(t.Context(), g, name, args); strings.Contains(r.Text, "não autorizado") != refused {
				t.Errorf("%s: %s: %+v", when, name, r)
			}
		}
	}
	call("connected", false)
	<-commands
	exec(f.s.db, `UPDATE accounts SET email='new@example.com' WHERE email='ana@example.com'`)
	call("another address", true)
	exec(f.s.db, `UPDATE accounts SET email='ana@example.com' WHERE email='new@example.com'`)
	exec(f.s.db, `UPDATE families SET revoked=1`)
	call("disconnected", true)
	if len(commands) != 0 || wa.Prepared.Load() != 1 {
		t.Fatal("a refused call reached the machine")
	}
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)"`)
var checkedBox = regexp.MustCompile(`<input type="checkbox" name="([^"]+)" value="([^"]*)" checked`)

// An agent that signed in at a company's own address is in the list too, and
// is ended the same way.
func TestCompanyConnectorsAreListed(t *testing.T) {
	t.Setenv("MEGAMIND_OAUTH_REDIRECT_ALLOWLIST", "")
	f, ana, _ := team(t)
	mm := access(f.authenticate(t, ana, appClient, loopback))
	const at = "/api/acme/oauth"
	w := f.request(nil, "POST", at+"/register", "", "application/json", registration("Direto", claudeCallback))
	status(t, w, 201)
	client := parse[map[string]any](t, w)["client_id"].(string)
	q := agentQuery(client, claudeCallback)
	q.Set("scope", "megamind owner")
	q.Set("resource", issuer+"/api/acme/mcp")
	page := f.request(ana, "GET", at+"/authorize?"+q.Encode(), "", "", "")
	status(t, page, 200)
	form := url.Values{}
	for _, m := range hiddenField.FindAllStringSubmatch(page.Body.String(), -1) {
		form.Set(m[1], m[2])
	}
	form.Set("action", "approve")
	for _, m := range checkedBox.FindAllStringSubmatch(page.Body.String(), -1) {
		form.Add(m[1], m[2])
	}
	back := f.request(ana, "POST", at+"/authorize?"+q.Encode(), "", "application/x-www-form-urlencoded", form.Encode())
	to, _ := url.Parse(back.Header().Get("Location"))
	if to == nil || to.Query().Get("code") == "" {
		t.Fatalf("%d %s\n%s", back.Code, back.Header(), page.Body)
	}
	kind, body := formBody(url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {claudeCallback}, "code_verifier": {verifier}, "code": {to.Query().Get("code")}, "resource": {issuer + "/api/acme/mcp"}})
	w = f.request(nil, "POST", at+"/token", "", kind, body)
	status(t, w, 200)
	token := access(parse[map[string]any](t, w))
	status(t, f.mcpRaw("/api/acme/mcp", token, "tools/list", nil), 200)
	other, _ := f.connects(t, ana, "Muse", museCallback, everything)
	var id string
	for _, v := range f.myAgents(t, mm) {
		if v.Name == "Direto" {
			id = v.ID
			if v.Domain != "claude.ai" || !slices.Equal(v.Companies, []string{"acme"}) {
				t.Fatalf("%+v", v)
			}
		}
	}
	if !strings.HasPrefix(id, "acme.") || len(f.myAgents(t, mm)) != 2 {
		t.Fatalf("%+v", f.myAgents(t, mm))
	}
	status(t, f.api("DELETE", "/me/agents/"+id, mm, ""), 204)
	status(t, f.mcpRaw("/api/acme/mcp", token, "tools/list", nil), 401)
	f.tool(t, other, "empresas", nil)
	if len(f.myAgents(t, mm)) != 1 {
		t.Fatal("still listed")
	}
}

// A company's refusal reaches the model as one clean, bounded line, and only
// with a code of the contract.
func TestCompanyRefusalsAreCleaned(t *testing.T) {
	long := strings.Repeat("ã", 320)
	for _, tc := range []struct {
		f    megamind.Failure
		want string
	}{
		{megamind.Failure{Code: "no_active_session", Message: "@offline não tem sessão aberta.", Detail: "não encaminhar"}, "no_active_session: @offline não tem sessão aberta."},
		{megamind.Failure{Code: "unexpected_code", Message: "não encaminhar"}, companyToolFailure},
		{megamind.Failure{Code: "no_active_session", Message: "  Sessão\n\r\t\x1b[31minativa\x1b[0m\u202e\u200b\u0007\u0085\u009b1m\x1b]0;oculto\u0007  agora  "}, "no_active_session: Sessão inativa agora"},
		{megamind.Failure{Code: "forbidden", Message: "\n\x1b[31m\u202e"}, "forbidden: Acesso negado."},
		{megamind.Failure{Code: "no_active_session", Message: long}, "no_active_session: " + strings.Repeat("ã", 279) + "…"},
		{megamind.Failure{Code: "invalid_request", Message: "Não.", Field: "status", Expected: "done or failed", Hint: "Fix it."}, "invalid_request: Não. Campo status: done or failed. Fix it."},
	} {
		if got := failureText(&tc.f); got != tc.want {
			t.Errorf("%q, want %q", got, tc.want)
		}
	}
}

// Companies are read at the same time, and an answer never passes the limit of
// the model.
func TestMergedReadsAreParallelAndBounded(t *testing.T) {
	f, ana, bob := team(t)
	f.company(t, "gamma", ana, bob)
	bobs := map[string]string{"acme": f.computer(t, bob, "acme"), "gamma": f.computer(t, bob, "gamma")}
	f.session(t, "acme", bobs["acme"], sessionC, true)
	f.session(t, "gamma", bobs["gamma"], sessionD, true)
	token, _ := f.connects(t, ana, "Muse", museCallback, url.Values{"company": {"acme", "gamma"}})
	f.all(t, token, "read_inbox", nil)
	began := time.Now()
	f.all(t, token, "read_inbox", map[string]any{"wait_s": 5})
	// lint:testclock one after the other they take 10 s: 4 s are left for a busy machine
	if took := time.Since(began); took < 4900*time.Millisecond || took > 9*time.Second {
		t.Fatalf("two companies, 5 s each: %s", took)
	}
	for i := range 4 {
		for slug, session := range map[string]string{"acme": sessionC, "gamma": sessionD} {
			var asked struct{ ID string }
			_ = json.Unmarshal([]byte(f.tool(t, token, "send_message", map[string]any{"to": session, "body": fmt.Sprintf("question %d", i), "ask": true, "empresa": slug})), &asked)
			f.at(t, slug, bobs[slug], "reply_request", map[string]any{"id": asked.ID, "status": "done", "result": strings.Repeat("texto ", 1300)}, session)
		}
	}
	// Long answers come over several pages, and none is lost.
	seen := 0
	for range 8 {
		text, failed := f.toolAt(t, "/mcp", token, "read_inbox", nil)
		if failed || len(text) > 2*maxAnswer+300 || !utf8.ValidString(text) {
			t.Fatalf("%d bytes: %.200s", len(text), text)
		}
		seen += strings.Count(text, `"kind":"reply"`) + strings.Count(text, `"kind":"request_update"`)
	}
	if seen != 8 {
		t.Fatalf("%d answers of 8", seen)
	}
	if got := cut(strings.Repeat("a", maxAnswer-1) + "ção"); !utf8.ValidString(got) || len(got) != maxAnswer-1 {
		t.Fatalf("cut in the middle of a character: %d", len(got))
	}
}

// What went wrong while connecting, on a page the person understands.
func TestAgentProblemPages(t *testing.T) {
	for _, tc := range []struct {
		f    fault
		want string
	}{
		{fault{429, "temporarily_unavailable", ""}, "Muitas tentativas agora"}, {fault{503, "temporarily_unavailable", ""}, "Muitas tentativas agora"},
		{fault{400, "invalid_client", ""}, "Adicione o conector de novo"}, {fault{400, "consent_expired", ""}, "Este pedido expirou"},
		{fault{401, "login_required", ""}, "Entre de novo"}, {fault{400, "nothing_chosen", ""}, "Escolha o que o agente alcança"},
		{fault{403, "access_denied", ""}, "Esta conta não tem acesso"}, {fault{500, "server_error", ""}, "A conexão não foi concluída"},
		{fault{400, "invalid_request", ""}, "Pedido de conexão inválido"}, {fault{400, "invalid_target", ""}, "Pedido de conexão inválido"},
	} {
		if got := problemOf(tc.f); got.Heading != tc.want || got.State == "" || got.Next == "" || got.Code != tc.f.code {
			t.Errorf("%s: %+v", tc.f.code, got)
		}
	}
	f, ana, _ := team(t)
	w := f.request(ana, "POST", "/authorize", "", "application/x-www-form-urlencoded", "consent="+secret(32)+"&decision=connect", "Accept", "text/html,*/*")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "Este pedido expirou") || !strings.Contains(w.Header().Get("Content-Type"), "text/html") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
