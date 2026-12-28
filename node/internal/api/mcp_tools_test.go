package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/fake"
	"megamind/node/internal/mcp"
)

// mmCases are valid arguments for every tool mm can list. The matrix fails
// when tools/list advertises a tool without a case here.
func mmCases(local, child, cwd string) map[string]map[string]any {
	return map[string]map[string]any{
		"get_status":       {},
		"list_sessions":    {},
		"read_session":     {"session": local, "view": "transcript"},
		"read_inbox":       {},
		"wait_for":         {"ids": []string{local}, "timeout_s": 0},
		"search_workspace": {"query": "login"},
		"list_projects":    {},
		"read_board":       {"project": "site"},
		"send_message":     {"to": local, "body": "hello"},
		"reply_request":    {"id": "abcdefghijklmno", "status": "done", "result": "ok"},
		"delegate_task":    {"to": "@someone", "title": "Fix", "body": "Please"},
		"start_session":    {"cwd": cwd, "prompt": "hi"},
		"steer_session":    {"session": local, "input": "go on"},
		"stop_session":     {"session": child},
		"read_workers":     {},
		"start_workers":    {"title": "Login", "goal": "Find the cause", "project": "site", "budget_usd": 1.5, "workers": []map[string]any{{"title": "Check logs", "brief": "Find errors", "access": "read", "model": "a/b"}}},
		"correct_workers":  {"task": "abcdefghijklmno", "text": "Check yesterday only"},
		"end_workers":      {"task": "abcdefghijklmno", "status": "cancelled"},
		"freeze_project":   {"project": "site", "on": true, "reason": "during review"},
		"claim_area":       {"task": "login", "areas": []string{"server/"}, "project": "site"},
		"release_area":     {"task": "login"},
		"post_note":        {"kind": "note", "text": "noted"},
		"list_spaces":      {},
		"read_space":       {"space": "abcdefghijklmno"},
		"set_space_work":   {"goal": "ship", "tasks": []map[string]any{{"title": "tests", "state": "working"}}},
	}
}

// childLauncher opens the session an Agent would open for a local start.
type childLauncher struct{ c **Client }

var childSessions atomic.Int64

func (l childLauncher) Start(launch engine.Launch) (string, error) {
	// A real process stands in for the Agent, so stop_session can end it.
	agent := exec.Command("sleep", "60")
	if err := agent.Start(); err != nil {
		return "", err
	}
	childPIDs.Store(agent.Process.Pid, agent.Process)
	go func() { _ = agent.Wait() }()
	go func() {
		id := fmt.Sprintf("03000000-0000-4000-8000-%012d", childSessions.Add(1))
		_ = (*l.c).Do(context.Background(), "POST", "/v1/sessions", map[string]any{"session_id": id, "cwd": launch.Cwd, "pid": agent.Process.Pid, "harness": "pi", "open_command_id": launch.CommandID, "origin_session_id": launch.OriginSession}, nil)
	}()
	return "", nil
}

var childPIDs sync.Map

// Owns marks the stand-in Agents as mm's background sessions.
func (childLauncher) Owns(_ context.Context, pid int, _ time.Time) bool {
	_, ok := childPIDs.Load(pid)
	return ok
}

func (childLauncher) Stop(_ context.Context, pid int, _ time.Time) error {
	p, ok := childPIDs.Load(pid)
	if !ok {
		return engine.ErrNotLaunched
	}
	return p.(*os.Process).Kill()
}
func (childLauncher) Close() {}

type mmMode struct {
	name     string
	signedIn bool
	hub      func(*fake.Server)
	query    string // ?read_only / ?toolsets
	session  mcp.Session
	want     func(t *testing.T, names []string)
}

func TestMCPToolMatrix(t *testing.T) {
	local := []string{"get_status", "list_sessions", "read_session", "read_inbox", "wait_for", "send_message", "reply_request", "start_session", "steer_session", "stop_session"}
	all := []string{"get_status", "list_sessions", "read_session", "read_inbox", "wait_for", "search_workspace", "list_projects", "read_board", "send_message", "reply_request", "delegate_task", "start_session", "steer_session", "stop_session", "claim_area", "release_area", "post_note", "read_workers", "start_workers", "correct_workers", "end_workers", "freeze_project"}
	reads := []string{"get_status", "list_sessions", "read_session", "read_inbox", "wait_for", "search_workspace", "list_projects", "read_board", "read_workers"}
	modes := []mmMode{
		{name: "no company", want: exactly(local)},
		{name: "default", signedIn: true, want: exactly(all)},
		{name: "readonly role", signedIn: true, hub: func(h *fake.Server) { h.ReadOnlyRole = true },
			// Local writes stay callable: they never reach the company.
			want: exactly(append(slices.Clone(reads), "send_message", "reply_request", "start_session", "steer_session", "stop_session"))},
		{name: "read_only=true", signedIn: true, query: "&read_only=true", session: mcp.Session{ReadOnly: true}, want: exactly(reads)},
		{name: "toolsets=sessions,board", signedIn: true, query: "&toolsets=sessions,board", session: mcp.Session{Toolsets: "sessions,board"},
			want: exactly([]string{"list_sessions", "read_session", "read_board", "start_session", "steer_session", "stop_session", "claim_area", "release_area", "post_note"})},
		{name: "spaces on", signedIn: true, hub: func(h *fake.Server) { h.Spaces = true }, want: exactly(append(slices.Clone(all), "list_spaces", "read_space", "set_space_work"))},
	}
	for _, mode := range modes {
		for _, stdio := range []bool{false, true} {
			name := mode.name + map[bool]string{false: "/http", true: "/stdio"}[stdio]
			t.Run(name, func(t *testing.T) { runMatrix(t, mode, stdio) })
		}
	}
}

func exactly(want []string) func(*testing.T, []string) {
	return func(t *testing.T, got []string) {
		t.Helper()
		w := slices.Sorted(slices.Values(want))
		g := slices.Sorted(slices.Values(got))
		if !slices.Equal(w, g) {
			t.Fatalf("tools/list = %v, want %v", g, w)
		}
	}
}

func runMatrix(t *testing.T, mode mmMode, stdio bool) {
	var client *Client
	c, _, hub, _ := startWithOptions(t, nil, func(opt *engine.Options) { opt.Launcher = childLauncher{&client} })
	client = c
	cwd := t.TempDir()
	if mode.signedIn {
		signInMappedSession(t, c, cwd)
	}
	if mode.hub != nil {
		hub.Lock(func() { mode.hub(hub) })
	}
	openSession(t, c, sessionB, t.TempDir(), "pi", os.Getpid())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var rpc func(method string, params any) json.RawMessage
	if stdio {
		stdin, writeStdin := io.Pipe()
		stdout, writeStdout := io.Pipe()
		done := make(chan error, 1)
		session := mode.session
		session.CWD, session.Harness, session.PID = cwd, "claude-code", os.Getpid()
		go func() {
			defer writeStdout.Close()
			defer stdin.Close()
			done <- mcp.RunStdio(ctx, mcp.Endpoint{URL: c.Endpoint.URL, Token: c.Endpoint.Token}, session, stdin, writeStdout)
		}()
		t.Cleanup(func() { writeStdin.Close(); <-done; stdout.Close() })
		out := bufio.NewScanner(stdout)
		out.Buffer(make([]byte, 1<<20), 1<<22)
		rpc = func(method string, params any) json.RawMessage {
			t.Helper()
			must(t, json.NewEncoder(writeStdin).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}))
			if !out.Scan() {
				t.Fatalf("stdio: %v", out.Err())
			}
			return append(json.RawMessage(nil), out.Bytes()...)
		}
	} else {
		openSession(t, c, sessionA, cwd, "pi", os.Getpid())
		rpc = func(method string, params any) json.RawMessage {
			t.Helper()
			var envelope json.RawMessage
			must(t, c.Do(ctx, "POST", "/mcp?session="+sessionA+mode.query, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}, &envelope))
			return envelope
		}
	}

	var init struct {
		Result struct{ Instructions string }
	}
	_ = json.Unmarshal(rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"}), &init)
	var list struct {
		Result struct {
			Tools []struct {
				Name        string
				Description string
				InputSchema map[string]any
				Annotations map[string]any
			}
		}
	}
	must(t, json.Unmarshal(rpc("tools/list", map[string]any{}), &list))
	names := []string{}
	for _, tool := range list.Result.Tools {
		names = append(names, tool.Name)
		if slices.Contains(mcp.AliasNames(), tool.Name) || !mcp.Known(tool.Name) {
			t.Errorf("a new client sees the old name %s", tool.Name)
		}
		if len(tool.Description) >= 250 && (tool.Name != "start_workers" || len(tool.Description) > 260) || tool.Annotations["readOnlyHint"] == nil || tool.Annotations["destructiveHint"] == nil || tool.Annotations["idempotentHint"] == nil || tool.Annotations["openWorldHint"] == nil {
			t.Errorf("%s: description %d chars, annotations %v", tool.Name, len(tool.Description), tool.Annotations)
		}
		for _, key := range []string{"session_id", "from_session_id", "to_session_id"} {
			if tool.InputSchema["properties"].(map[string]any)[key] != nil {
				t.Errorf("%s takes %s", tool.Name, key)
			}
		}
	}
	mode.want(t, names)
	if len(init.Result.Instructions) == 0 || len(init.Result.Instructions) >= 600 {
		t.Fatalf("instructions: %q", init.Result.Instructions)
	}
	for _, word := range strings.FieldsFunc(init.Result.Instructions, func(r rune) bool { return r == ' ' || r == ',' || r == ';' || r == '.' }) {
		if strings.Contains(word, "_") && mcp.Known(word) && !slices.Contains(names, word) {
			t.Errorf("instructions name hidden tool %s: %q", word, init.Result.Instructions)
		}
	}

	// Unknown arguments fail before mm or a hub does anything: the reply
	// names the key, and no hub saw a call.
	calls := func() int {
		n := 0
		hub.Lock(func() {
			for _, d := range hub.Devices {
				for _, list := range d.Calls {
					n += len(list)
				}
			}
		})
		return n
	}
	before := calls()
	for _, name := range names {
		text, isError := toolText(t, rpc("tools/call", map[string]any{"name": name, "arguments": map[string]any{"bogus_key": 1}}))
		if !isError || !strings.Contains(text, `"field":"bogus_key"`) || !strings.Contains(text, "invalid_request") {
			t.Errorf("%s accepted an unknown key: %s", name, text)
		}
		text, isError = toolText(t, rpc("tools/call", map[string]any{"name": name, "arguments": map[string]any{"session_id": sessionA}}))
		if !isError || !strings.Contains(text, `"field":"session_id"`) {
			t.Errorf("%s accepted session_id: %s", name, text)
		}
	}
	if after := calls(); after != before {
		t.Fatalf("invalid arguments reached a hub: %d calls", after-before)
	}

	// Every listed tool is callable by this caller.
	cases := mmCases(sessionB, "", t.TempDir())
	sessionCall(t, c, "PUT", "/v1/sessions/"+sessionB+"/transcript", map[string]any{"turns": []map[string]any{{"role": "user", "at": time.Now().UTC().Format(time.RFC3339), "text": "hello"}}}, nil)
	order := slices.Clone(names)
	slices.SortStableFunc(order, func(a, b string) int {
		rank := func(n string) int { return map[string]int{"start_session": -1, "stop_session": 1}[n] }
		return rank(a) - rank(b)
	})
	for _, name := range order {
		args, ok := cases[name]
		if !ok {
			t.Fatalf("tools/list advertises %s, which no test case covers", name)
		}
		text, isError := toolText(t, rpc("tools/call", map[string]any{"name": name, "arguments": args}))
		if name == "reply_request" && (mode.name == "no company" || mode.name == "readonly role") {
			// Only tasks of this computer: TestMCPTaskResult answers a real one.
			if !isError {
				t.Errorf("reply_request answered a company request: %s", text)
			}
			continue
		}
		if isError {
			t.Errorf("%s(%v) is listed but failed: %s", name, args, text)
			continue
		}
		if len(text) > 16000+200 || strings.Contains(text, ":null") || strings.Contains(text, `:""`) || strings.Contains(text, "collectionId") {
			t.Errorf("%s answer leaks empties or exceeds the cap: %s", name, text)
		}
		if name == "start_session" {
			var started struct {
				Session struct {
					ID string `json:"session_id"`
				}
			}
			_ = json.Unmarshal([]byte(text), &started)
			if started.Session.ID == "" {
				t.Fatalf("start_session gave no session: %s", text)
			}
			cases["stop_session"]["session"] = started.Session.ID
		}
	}
}

func toolText(t *testing.T, envelope json.RawMessage) (string, bool) {
	t.Helper()
	var r struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
		Error json.RawMessage
	}
	if err := json.Unmarshal(envelope, &r); err != nil || len(r.Error) > 0 || len(r.Result.Content) != 1 {
		t.Fatalf("envelope: %s (%v)", envelope, err)
	}
	return r.Result.Content[0].Text, r.Result.IsError
}

// A task given with start_session: the child reports with reply_request, and
// the opener gets it from wait_for and in its inbox, with no company at all.
func TestMCPTaskResult(t *testing.T) {
	var client *Client
	c, _, _, _ := startWithOptions(t, nil, func(opt *engine.Options) { opt.Launcher = childLauncher{&client} })
	client = c
	openSession(t, c, sessionA, t.TempDir(), "pi", os.Getpid())
	call := func(session, name string, args map[string]any) (string, bool) {
		t.Helper()
		var envelope json.RawMessage
		must(t, c.Do(context.Background(), "POST", "/mcp?session="+session, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}, &envelope))
		return toolText(t, envelope)
	}
	text, isError := call(sessionA, "start_session", map[string]any{"cwd": t.TempDir(), "prompt": "count the files"})
	var started struct {
		Task    string `json:"task_id"`
		Session struct {
			ID string `json:"session_id"`
		}
	}
	if err := json.Unmarshal([]byte(text), &started); err != nil || isError || started.Task == "" || started.Session.ID == "" {
		t.Fatalf("start_session: %s", text)
	}
	child := started.Session.ID
	t.Cleanup(func() { call(sessionA, "stop_session", map[string]any{"session": child}) })
	both := []string{started.Task, child}
	// A session that has just opened is idle, but its task has not ended.
	if text, _ = call(sessionA, "wait_for", map[string]any{"ids": both, "timeout_s": 0}); !strings.Contains(text, `"ready":[]`) && strings.Contains(text, `"state"`) {
		t.Fatalf("ready before any answer: %s", text)
	}
	if text, isError = call(child, "reply_request", map[string]any{"id": started.Task, "status": "done"}); !isError || !strings.Contains(text, `"field":"result"`) {
		t.Fatalf("done without a result: %s", text)
	}
	if text, isError = call(sessionA, "reply_request", map[string]any{"id": started.Task, "status": "done", "result": "x"}); !isError || !strings.Contains(text, "not_found") {
		t.Fatalf("the opener answered its own task: %s", text)
	}
	if text, isError = call(child, "reply_request", map[string]any{"id": started.Task, "status": "done", "result": "42 files"}); isError {
		t.Fatalf("reply_request: %s", text)
	}
	text, _ = call(sessionA, "wait_for", map[string]any{"ids": both, "timeout_s": 0})
	var waited struct {
		Ready   []struct{ ID string }
		Pending []string
	}
	if err := json.Unmarshal([]byte(text), &waited); err != nil || len(waited.Ready) != 2 || len(waited.Pending) != 0 || !strings.Contains(text, "42 files") {
		t.Fatalf("wait_for: %s", text)
	}
	if text, _ = call(sessionA, "read_inbox", map[string]any{}); !strings.Contains(text, "42 files") || !strings.Contains(text, started.Task+" is done") {
		t.Fatalf("read_inbox: %s", text)
	}
}
