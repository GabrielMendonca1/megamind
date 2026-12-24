package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"megamind/node/internal/engine"
	"megamind/node/internal/vault"
)

const sessionA = "01000000-0000-4000-8000-000000000001"
const sessionB = "01000000-0000-4000-8000-000000000002"

func sessionCall(t *testing.T, c *Client, method, path string, body, out any) {
	t.Helper()
	if err := c.Do(context.Background(), method, path, body, out); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}
func mapSessionProject(t *testing.T, c *Client, account, project, folder string) {
	t.Helper()
	if err := c.DoForAccount(context.Background(), account, "PUT", "/v1/companies/lumen/projects/"+project+"/folder", map[string]string{"folder": folder}, nil); err != nil {
		t.Fatal(err)
	}
}

func sessionError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var got *Error
	if !errors.As(err, &got) || got.Status != status || got.Code != code {
		t.Fatalf("expected %d %s, got %v", status, code, err)
	}
}

type contextWire struct{ Hash, Text string }
type openWire struct {
	ID      string `json:"session_id"`
	Company string
	Project string `json:"project_id"`
	Context struct{ Static contextWire }
}

func openSession(t *testing.T, c *Client, id, cwd, harness string, pid int) (out openWire) {
	t.Helper()
	sessionCall(t, c, "POST", "/v1/sessions", map[string]any{"session_id": id, "cwd": cwd, "pid": pid, "harness": harness}, &out)
	return
}
func TestClientSessionLifecycle(t *testing.T) {
	c, e, _, _ := start(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	defer func() { cancel(); <-done }()
	cwd := t.TempDir()
	a := openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	if b := openSession(t, c, sessionA, cwd, "pi", os.Getpid()); a != b || a.ID != sessionA || a.Company != "" {
		t.Fatalf("open: %+v / %+v", a, b)
	}
	sessionCall(t, c, "PUT", "/v1/sessions/"+sessionA, map[string]any{"busy": true, "note": "working", "last_input_at": "2026-12-05T00:00:00Z"}, nil)
	var local struct {
		Items []struct {
			ID          string `json:"session_id"`
			Busy        bool
			State, Note string
			Seen        time.Time `json:"last_seen"`
		}
	}
	sessionCall(t, c, "GET", "/v1/local/sessions", nil, &local)
	if list := local.Items; len(list) != 1 || list[0].ID != sessionA || !list[0].Busy || list[0].State != "busy" || list[0].Note != "working" || list[0].Seen.IsZero() {
		t.Fatalf("list: %+v", list)
	}
	sessionCall(t, c, "DELETE", "/v1/sessions/"+sessionA, nil, nil)
	sessionError(t, c.Do(ctx, "GET", "/v1/sessions/"+sessionA+"/context/static", nil, nil), 404, "not_found")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^$")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	_ = child.Wait()
	openSession(t, c, sessionB, cwd, "codex", pid)
	deadline := time.Now().Add(15 * time.Second) // slow Windows runners (CI 47660710065)
	for {
		sessionCall(t, c, "GET", "/v1/local/sessions", nil, &local)
		if len(local.Items) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dead pid not swept")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestContextStatusAndDelta(t *testing.T) {
	c, _, _, _ := start(t)
	var status struct{ Features []string }
	sessionCall(t, c, "GET", "/v1/status", nil, &status)
	for _, feature := range []string{"sessions_v1", "context_v1", "local_messages_v1", "mcp_v1", "hub_proxy_v1", "hub_proxy_v2", "account_bound_company_writes_v1", "spaces_v1", "chat_person_v1", "person_requests_v1"} {
		if !slices.Contains(status.Features, feature) {
			t.Fatalf("missing %s: %v", feature, status.Features)
		}
	}
	cwd := t.TempDir()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", "-b", "context-test", cwd)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	a := openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	staticPath := "/v1/sessions/" + sessionA + "/context/static"
	deltaPath := "/v1/sessions/" + sessionA + "/context/delta"
	var static, delta contextWire
	sessionCall(t, c, "GET", staticPath, nil, &static)
	if static != a.Context.Static || static.Hash == "" || !strings.Contains(static.Text, "pt-BR") {
		t.Fatalf("static: %+v", static)
	}
	sessionCall(t, c, "GET", deltaPath, nil, &delta)
	if !strings.Contains(delta.Text, "context-test") {
		t.Fatalf("git missing: %+v", delta)
	}
	req, _ := http.NewRequest("GET", c.Endpoint.URL+deltaPath+"?since="+delta.Hash, nil)
	req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("unchanged: %d", resp.StatusCode)
	}
	openSession(t, c, sessionB, cwd, "gemini", os.Getpid())
	sessionCall(t, c, "PUT", "/v1/sessions/"+sessionB, map[string]any{"busy": true, "note": "busy peer"}, nil)
	for range 3 {
		sessionCall(t, c, "POST", "/v1/local/messages", map[string]any{"from_session_id": sessionB, "to_session_id": sessionA, "body": strings.Repeat("界", 1500)}, nil)
	}
	if err := os.WriteFile(filepath.Join(cwd, "untracked"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	sessionCall(t, c, "GET", deltaPath+"?since="+delta.Hash, nil, &delta)
	if n := utf8.RuneCountInString(delta.Text); n > 800 || !strings.Contains(delta.Text, "busy peer") || !strings.Contains(delta.Text, "dirty") || !strings.Contains(delta.Text, "3 pending") {
		t.Fatalf("delta (%d): %s", n, delta.Text)
	}
	sessionCall(t, c, "GET", staticPath, nil, &static)
	if static != a.Context.Static {
		t.Fatal("static changed after session state changed")
	}
}

func TestLocalMessagesOffline(t *testing.T) {
	c, _, _, _ := start(t)
	cwd := t.TempDir()
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	openSession(t, c, sessionB, cwd, "claude-code", os.Getpid())
	inbox := "/v1/sessions/" + sessionB + "/inbox"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", c.Endpoint.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	type pageWire struct {
		Items []struct {
			ID, Body    string
			From        string `json:"from_session_id"`
			ReplyTo     string `json:"reply_to"`
			Ask         bool
			FromHarness string    `json:"from_harness"`
			CreatedAt   time.Time `json:"created_at"`
			Steer       struct{ Mode string }
		}
		Cursor string
	}
	var page pageWire
	received := make(chan error, 1)
	go func() { received <- c.Do(ctx, "GET", inbox+"?wait_s=3", nil, &page) }()
	select {
	case err := <-received:
		t.Fatalf("long-poll did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	msg := map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "body": "ping", "ask": true, "steer": map[string]string{"mode": "interrupt"}}
	var send struct{ ID, State string }
	sessionCall(t, c, "POST", "/v1/local/messages", msg, &send)
	if send.ID == "" || send.State != "delivered" {
		t.Fatalf("send: %+v", send)
	}
	if err := <-received; err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != send.ID || page.Items[0].Body != "ping" || page.Items[0].From != sessionA || !page.Items[0].Ask || page.Items[0].FromHarness != "pi" || page.Items[0].CreatedAt.IsZero() || page.Items[0].Steer.Mode != "interrupt" || page.Cursor == "" {
		t.Fatalf("page: %+v", page)
	}
	events := bufio.NewScanner(resp.Body)
	for events.Scan() && events.Text() != "event: local_message" {
	}
	if events.Text() != "event: local_message" || !events.Scan() || !strings.Contains(events.Text(), send.ID) {
		t.Fatalf("missing SSE: %s (%v)", events.Text(), events.Err())
	}
	var next pageWire
	sessionCall(t, c, "GET", inbox+"?cursor="+page.Cursor, nil, &next)
	if len(next.Items) != 0 {
		t.Fatalf("cursor page: %+v", next)
	}
	sessionCall(t, c, "GET", inbox, nil, &next)
	if len(next.Items) != 1 || next.Items[0].ID != send.ID {
		t.Fatalf("cursor accidentally acked: %+v", next)
	}
	sessionError(t, c.Do(ctx, "POST", inbox+"/ack", map[string]string{}, nil), 400, "invalid_request")
	sessionCall(t, c, "POST", inbox+"/ack", map[string]string{"cursor": page.Cursor}, nil)
	sessionCall(t, c, "GET", inbox, nil, &page)
	if len(page.Items) != 0 {
		t.Fatalf("acked page: %+v", page)
	}
	for events.Scan() && events.Text() != "event: local_message_receipt" {
	}
	if events.Text() != "event: local_message_receipt" || !events.Scan() || !strings.Contains(events.Text(), send.ID) {
		t.Fatalf("missing delivery receipt: %s (%v)", events.Text(), events.Err())
	}
	sessionCall(t, c, "POST", "/v1/local/messages", map[string]any{"from_session_id": sessionB, "to_session_id": sessionA, "body": "pong", "reply_to": send.ID}, nil)
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionA+"/inbox", nil, &page)
	if len(page.Items) != 1 || page.Items[0].ReplyTo != send.ID {
		t.Fatalf("reply: %+v", page)
	}
	msg["body"] = "-----BEGIN PRIVATE KEY-----"
	sessionError(t, c.Do(ctx, "POST", "/v1/local/messages", msg, nil), 400, "secret_detected")
}

func TestLocalTranscript(t *testing.T) {
	c, _, _, _ := start(t)
	cwd := t.TempDir()
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	openSession(t, c, sessionB, cwd, "codex", os.Getpid())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	path := "/v1/local/transcript"
	ask := map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "max_chars": 4}
	for _, answer := range []bool{true, false} {
		var result struct{ Text string }
		done := make(chan error, 1)
		began := time.Now()
		go func() { done <- c.Do(ctx, "POST", path, ask, &result) }()
		var page struct {
			Items []struct {
				Control struct {
					Kind    string
					Request string `json:"request_id"`
					Max     int    `json:"max_chars"`
				}
			}
			Cursor string
		}
		inbox := "/v1/sessions/" + sessionB + "/inbox"
		sessionCall(t, c, "GET", inbox+"?wait_s=2", nil, &page)
		if len(page.Items) != 1 || page.Items[0].Control.Kind != "transcript" || page.Items[0].Control.Max != 4 || page.Items[0].Control.Request == "" {
			t.Fatalf("control: %+v", page)
		}
		target := path + "/" + page.Items[0].Control.Request + "/result"
		if answer {
			sessionCall(t, c, "POST", target, map[string]string{"text": "ábcdef"}, nil)
			if err := <-done; err != nil || result.Text != "ábcd" {
				t.Fatalf("result %v %q", err, result.Text)
			}
		} else {
			sessionError(t, <-done, 409, "target_busy")
			if time.Since(began) < 10*time.Second {
				t.Fatal("timeout early")
			}
			sessionCall(t, c, "POST", target, map[string]string{"text": "late"}, nil)
		}
		sessionCall(t, c, "POST", inbox+"/ack", map[string]string{"cursor": page.Cursor}, nil)
	}
}

func TestMappedSessionMirrorsAndFreezesCompanyContext(t *testing.T) {
	birth := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	c, e, hub, _ := startWithOptions(t, nil, func(opt *engine.Options) {
		opt.SessionProcessBirth = func(context.Context, int) (time.Time, error) { return birth, nil }
	})
	hub.Lock(func() {
		hub.Projects["lumen"] = []map[string]any{{"id": "site"}, {"id": "waiting"}}
		hub.Ops = map[string]any{"manual": "Approval required before release.", "vms": []map[string]string{{"label": "test-vm"}}}
		hub.ProjectStatus = map[string]any{"board": []map[string]string{{"task": "Retest release"}}}
		hub.OwnStatus = map[string]any{"inbox": map[string]any{"unread": 2, "asks_for_me": []map[string]string{{"title": "Review release"}}}, "board": map[string]any{"open": 3, "taken": 1}}
		hub.Who = map[string]any{"people": []map[string]any{{"sessions": []map[string]string{{"session_id": sessionB, "project_id": "site", "status": "active", "label": "remote client", "note": "hub peer"}}}}}
	})
	sessionCall(t, c, "POST", "/v1/account/login", map[string]bool{"open_browser": true}, nil)
	deadline := time.Now().Add(15 * time.Second) // slow Windows runners (CI 47660710065)
	for {
		var companies []struct{ Enrolled bool }
		sessionCall(t, c, "GET", "/v1/companies", nil, &companies)
		if len(companies) == 1 && companies[0].Enrolled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not enrolled")
		}
		time.Sleep(20 * time.Millisecond)
	}
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	for project, folder := range map[string]string{"site": nested, "outer": root} {
		mapSessionProject(t, c, acc, project, folder)
	}
	selfID := "01000000-0000-4000-8000-000000000004"
	sessionCall(t, c, "POST", "/v1/sessions", map[string]any{"session_id": selfID, "cwd": nested, "pid": os.Getpid(), "harness": "pi", "hub_presence": "self"}, nil)
	sessionCall(t, c, "PUT", "/v1/sessions/"+selfID, map[string]bool{"busy": true}, nil)
	var local json.RawMessage
	sessionCall(t, c, "GET", "/v1/local/sessions", nil, &local)
	if !strings.Contains(string(local), selfID) {
		t.Fatalf("self missing from local list: %s", local)
	}
	sessionCall(t, c, "DELETE", "/v1/sessions/"+selfID, nil, nil)
	a := openSession(t, c, sessionA, nested, "claude-code", os.Getpid())
	if a.Company != "lumen" || a.Project != "site" {
		t.Fatalf("cwd resolution: %+v", a)
	}
	for _, want := range []string{"Company: lumen", "Company display name: Personal", "waiting", "not cloned", "test-vm", "Approval required"} {
		if !strings.Contains(a.Context.Static.Text, want) {
			t.Fatalf("static missing %q: %s", want, a.Context.Static.Text)
		}
	}
	var delta contextWire
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionA+"/context/delta", nil, &delta)
	for _, want := range []string{"2 pending", "Review release", "Retest release", "hub peer", "Company board: 3 open"} {
		if !strings.Contains(delta.Text, want) {
			t.Fatalf("delta missing %q: %s", want, delta.Text)
		}
	}
	hub.Lock(func() { hub.Ops = map[string]any{"manual": "New rules."} })
	if again := openSession(t, c, sessionA, nested, "claude-code", os.Getpid()); again != a {
		t.Fatal("idempotent open refreshed static")
	}
	sessionCall(t, c, "PUT", "/v1/sessions/"+sessionA, map[string]any{"busy": true, "last_input_at": "2026-12-05T00:00:00Z"}, nil)
	sessionCall(t, c, "DELETE", "/v1/sessions/"+sessionA, nil, nil)
	hub.Lock(func() {
		for _, dev := range hub.Devices {
			if len(dev.Hellos) != 2 || dev.Hellos[0]["session_id"] != sessionA || dev.Hellos[0]["harness"] != "claude-code" || dev.Hellos[0]["pid_birth"] != birth.Format(time.RFC3339Nano) || dev.Hellos[1]["idle"] != false || dev.Hellos[1]["last_input_at"] != "2026-12-05T00:00:00Z" || len(dev.Byes) != 1 || dev.Byes[0]["session_id"] != sessionA {
				t.Errorf("hello/bye: %+v / %+v", dev.Hellos, dev.Byes)
			}
		}
	})
	hub.Lock(func() {
		hub.Ops = map[string]any{"manual": "Approval required before release.", "vms": []map[string]string{{"label": "test-vm"}}}
	})
	if reopened := openSession(t, c, sessionA, nested, "claude-code", os.Getpid()); reopened.Context.Static != a.Context.Static {
		t.Fatal("static is not deterministic")
	}
	hub.Lock(func() { hub.Ops = map[string]any{"manual": "New rules."} })
	if newer := openSession(t, c, sessionB, nested, "pi", os.Getpid()); !strings.Contains(newer.Context.Static.Text, "New rules.") {
		t.Fatal("new session did not refresh rules")
	}

	// Exercise a session_start handoff through the real desktop command runner.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	defer func() { cancel(); <-done }()
	req, _ := http.NewRequestWithContext(ctx, "GET", c.Endpoint.URL+"/v1/events?handle=open", nil)
	req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	cmd, err := hub.QueueKind(acc, "lumen", "open", map[string]any{"harness": "pi", "project_id": "site", "prompt": "Investigate the release regression", "origin_session_id": sessionA})
	if err != nil {
		t.Fatal(err)
	}
	events := bufio.NewScanner(resp.Body)
	for events.Scan() && events.Text() != "event: device_command" {
	}
	if events.Text() != "event: device_command" || !events.Scan() {
		t.Fatalf("missing open command: %v", events.Err())
	}
	var command struct{ ID string }
	if err := json.Unmarshal([]byte(strings.TrimPrefix(events.Text(), "data: ")), &command); err != nil || command.ID != cmd.ID {
		t.Fatalf("open command: %s (%v)", events.Text(), err)
	}
	id := "01000000-0000-4000-8000-000000000003"
	sessionCall(t, c, "POST", "/v1/sessions", map[string]any{"session_id": id, "harness": "pi", "cwd": nested, "pid": os.Getpid(), "origin_session_id": sessionA, "open_command_id": cmd.ID}, nil)
	sessionCall(t, c, "POST", "/v1/device-commands/"+cmd.ID+"/result", map[string]bool{"ok": true}, nil)
	deltaPath := "/v1/sessions/" + id + "/context/delta"
	sessionCall(t, c, "GET", deltaPath, nil, &delta)
	if !strings.Contains(delta.Text, "Investigate the release regression") {
		t.Fatalf("handoff missing: %s", delta.Text)
	}
	firstHandoffHash := delta.Hash
	sessionCall(t, c, "GET", deltaPath, nil, &delta)
	if !strings.Contains(delta.Text, "Investigate the release regression") || delta.Hash != firstHandoffHash {
		t.Fatalf("unacknowledged handoff disappeared: %+v", delta)
	}
	sessionCall(t, c, "GET", deltaPath+"?since="+firstHandoffHash, nil, &delta)
	if strings.Contains(delta.Text, "Handoff:") {
		t.Fatalf("handoff repeated: %s", delta.Text)
	}
}

func TestPublishedTranscriptReplacesSnapshot(t *testing.T) {
	c, _, _, _ := start(t)
	cwd := t.TempDir()
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	openSession(t, c, sessionB, cwd, "codex", os.Getpid())
	path := "/v1/sessions/" + sessionB + "/transcript"
	at := "2026-12-05T12:10:00Z"
	for _, text := range []string{"discard me", "ábcdef"} {
		sessionCall(t, c, "PUT", path, map[string]any{"turns": []map[string]string{{"role": "assistant", "at": at, "text": text}}}, nil)
	}
	var out struct {
		Text  string
		Turns []struct{ Role, At, Text string }
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req := map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "max_chars": 4}
	if err := c.Do(ctx, "POST", "/v1/local/transcript", req, &out); err != nil {
		t.Fatal(err)
	}
	if out.Text != "assistant: ábcd" || len(out.Turns) != 1 || out.Turns[0].Role != "assistant" || out.Turns[0].At != at || out.Turns[0].Text != "ábcd" {
		t.Fatalf("excerpt: %+v", out)
	}
	sessionCall(t, c, "PUT", path, map[string]any{"turns": []any{}}, nil)
	if err := c.Do(ctx, "POST", "/v1/local/transcript", req, &out); err != nil || out.Text != "" || len(out.Turns) != 0 {
		t.Fatalf("empty publication: %+v %v", out, err)
	}
}

func TestLocalInboxSurvivesDaemonRestart(t *testing.T) {
	birth := time.Unix(100, 0).UTC()
	known := func(context.Context, int) (time.Time, error) { return birth, nil }
	denied := func(context.Context, int) (time.Time, error) { return time.Time{}, os.ErrPermission }
	unknown := func(context.Context, int) (time.Time, error) { return time.Time{}, nil }
	for _, tc := range []struct {
		name          string
		before, after func(context.Context, int) (time.Time, error)
	}{{"known", known, known}, {"denied on restart", known, denied}, {"unknown on restart", known, unknown}, {"unknown before restart", denied, known}} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _, layout := startWithOptions(t, nil, func(opt *engine.Options) { opt.SessionProcessBirth = tc.before })
			cwd := t.TempDir()
			openSession(t, c, sessionA, cwd, "pi", os.Getpid())
			openSession(t, c, sessionB, cwd, "codex", os.Getpid())
			inbox := "/v1/sessions/" + sessionB + "/inbox"
			send := func(body string) (out struct{ ID, State string }) {
				sessionCall(t, c, "POST", "/v1/local/messages", map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "body": body}, &out)
				if out.State != "queued" {
					t.Fatalf("no waiting receiver: %+v", out)
				}
				return
			}
			first := send("acked")
			var page struct {
				Items  []struct{ ID string }
				Cursor string
			}
			sessionCall(t, c, "GET", inbox, nil, &page)
			if len(page.Items) != 1 || page.Items[0].ID != first.ID {
				t.Fatalf("first page: %+v", page)
			}
			acked := page.Cursor
			sessionCall(t, c, "POST", inbox+"/ack", map[string]string{"cursor": acked}, nil)
			pending := send("unacked")
			sessionCall(t, c, "GET", inbox, nil, &page)
			outstanding := page.Cursor
			// A fresh daemon loads only persisted state; the original is no longer used.
			e, err := engine.New(engine.Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), SessionProcessBirth: tc.after})
			if err != nil {
				t.Fatal(err)
			}
			srv := &Server{E: e, Layout: layout}
			if _, err := srv.Listen(); err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.Serve() }()
			defer srv.Shutdown(context.Background())
			c, err = Dial(layout)
			if err != nil {
				t.Fatal(err)
			}
			openSession(t, c, sessionB, cwd, "codex", os.Getpid())
			sessionCall(t, c, "GET", inbox+"?cursor="+acked, nil, &page)
			if len(page.Items) != 1 || page.Items[0].ID != pending.ID || page.Cursor != outstanding {
				t.Fatalf("recovered page: %+v", page)
			}
			sessionCall(t, c, "POST", inbox+"/ack", map[string]string{"cursor": outstanding}, nil)
			sessionCall(t, c, "GET", inbox, nil, &page)
			if len(page.Items) != 0 {
				t.Fatalf("acked after recovery: %+v", page)
			}
		})
	}
}

// A different process reusing the session ID must not inherit the inbox,
// even when its process birth cannot be read (review 2026-12-05).
func TestLocalInboxNotHandedToDifferentPIDOnUnknownBirth(t *testing.T) {
	unknown := func(context.Context, int) (time.Time, error) { return time.Time{}, os.ErrPermission }
	c, _, _, layout := startWithOptions(t, nil, func(opt *engine.Options) { opt.SessionProcessBirth = unknown })
	cwd := t.TempDir()
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	openSession(t, c, sessionB, cwd, "codex", os.Getpid())
	var sent struct{ ID, State string }
	sessionCall(t, c, "POST", "/v1/local/messages", map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "body": "private"}, &sent)
	e, err := engine.New(engine.Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), SessionProcessBirth: unknown})
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{E: e, Layout: layout}
	if _, err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	defer srv.Shutdown(context.Background())
	if c, err = Dial(layout); err != nil {
		t.Fatal(err)
	}
	openSession(t, c, sessionB, cwd, "codex", os.Getppid())
	var page struct{ Items []struct{ ID string } }
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionB+"/inbox", nil, &page)
	if len(page.Items) != 0 {
		t.Fatalf("different PID received the old inbox: %+v", page.Items)
	}
}

func TestInboxLongPollCapacity(t *testing.T) {
	c, e, _, layout := start(t)
	srv := &Server{E: e, Layout: layout, endpoint: c.Endpoint, host: strings.TrimPrefix(c.Endpoint.URL, "http://")}
	handler := srv.Handler()
	cwd := t.TempDir()
	for _, tc := range []struct {
		name              string
		count, perSession int
	}{{"per session", 5, 5}, {"process", 257, 4}} {
		t.Run(tc.name, func(t *testing.T) {
			ids := make([]string, (tc.count+tc.perSession-1)/tc.perSession)
			for i := range ids {
				ids[i] = fmt.Sprintf("01000000-0000-4000-8000-%012d", i+1)
				openSession(t, c, ids[i], cwd, "pi", os.Getpid())
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result := make(chan *httptest.ResponseRecorder, tc.count)
			for i := range tc.count {
				go func() {
					req := httptest.NewRequestWithContext(ctx, "GET", c.Endpoint.URL+"/v1/sessions/"+ids[i/tc.perSession]+"/inbox?wait_s=25", nil)
					req.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, req)
					result <- w
				}()
			}
			w := <-result
			var failure apiError
			if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || w.Code != 429 || failure.Error != "local_capacity" {
				t.Fatalf("expected 429 local_capacity: %d %s", w.Code, w.Body.String())
			}
			cancel()
			for range tc.count - 1 {
				<-result
			}
		})
	}
}

func TestInboxGC(t *testing.T) {
	c, _, _, layout := start(t)
	cwd := t.TempDir()
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	openSession(t, c, sessionB, cwd, "codex", os.Getpid())
	sessionCall(t, c, "POST", "/v1/local/messages", map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "body": "discard on close"}, nil)
	sessionCall(t, c, "DELETE", "/v1/sessions/"+sessionB, nil, nil)
	file := filepath.Join(layout.State, "local-inbox", sessionB+".json")
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closed inbox still exists: %v", err)
	}
	openSession(t, c, sessionB, cwd, "codex", os.Getpid())
	var page struct{ Items []json.RawMessage }
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionB+"/inbox", nil, &page)
	if len(page.Items) != 0 {
		t.Fatal("closed inbox replayed")
	}
	if err := os.WriteFile(file, []byte(`{"pid":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.New(engine.Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile())}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan inbox still exists: %v", err)
	}
}

func signInMappedSession(t *testing.T, c *Client, cwd string) {
	t.Helper()
	sessionCall(t, c, "POST", "/v1/account/login", map[string]bool{"open_browser": true}, nil)
	deadline := time.Now().Add(15 * time.Second) // slow Windows runners (CI 47660710065)
	for {
		var status struct{ Login struct{ State string } }
		sessionCall(t, c, "GET", "/v1/status", nil, &status)
		if status.Login.State == "done" {
			break
		}
		if status.Login.State == "failed" || time.Now().After(deadline) {
			t.Fatalf("login: %+v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mapSessionProject(t, c, acc, "site", cwd)
}

func TestSessionHubOpenReportsRejectedV7(t *testing.T) {
	c, _, hub, _ := start(t)
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	hub.Lock(func() { hub.RejectV7Hello = true })
	var opened struct{ Hub struct{ State, Error string } }
	sessionCall(t, c, "POST", "/v1/sessions", map[string]any{"session_id": sessionA, "cwd": cwd, "pid": os.Getpid(), "harness": "pi"}, &opened)
	if opened.Hub.State != "failed" || opened.Hub.Error != "invalid_request" {
		t.Fatalf("rejected hello not reported: %+v", opened)
	}
}

func TestSessionInvalidatedBeforeLogoutOrCredentialReplacement(t *testing.T) {
	for _, path := range []string{"/v1/account/logout", "/v1/companies/lumen/rotate"} {
		t.Run(path, func(t *testing.T) {
			c, _, hub, _ := start(t)
			cwd := t.TempDir()
			signInMappedSession(t, c, cwd)
			openSession(t, c, sessionA, cwd, "pi", os.Getpid())
			sessionCall(t, c, "POST", path, nil, nil)
			sessionError(t, c.Do(context.Background(), "GET", "/v1/sessions/"+sessionA, nil, nil), 404, "not_found")
			hub.Lock(func() {
				for _, d := range hub.Devices {
					if len(d.Byes) != 1 || d.Byes[0]["session_id"] != sessionA {
						t.Errorf("missing prior-credential bye: %v", d.Byes)
					}
				}
			})
		})
	}
}

func TestAccountSwitchClosesMappedAndSoloSessions(t *testing.T) {
	const other = "acc_bbbbbbbbbbbbbbbbbbbb"
	c, _, hub, _ := start(t)
	hub.Lock(func() { hub.Members[other] = []string{"lumen"} })
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	var login struct {
		URL string `json:"authorize_url"`
	}
	sessionCall(t, c, "POST", "/v1/account/login", map[string]bool{"open_browser": false}, &login)
	if err := hub.Authorize(other, login.URL); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second) // slow Windows runners (CI 47660710065)
	for {
		var st struct {
			Account struct{ ID string }
			Login   struct{ State string }
		}
		sessionCall(t, c, "GET", "/v1/status", nil, &st)
		if st.Account.ID == other && st.Login.State == "done" {
			break
		}
		if time.Now().After(deadline) || st.Login.State == "failed" {
			t.Fatalf("second login: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cwd = t.TempDir()
	mapSessionProject(t, c, other, "site", cwd)
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	openSession(t, c, sessionB, t.TempDir(), "pi", os.Getpid())
	// The solo session calls the hub as the device and leaves no presence.
	callAs(t, c, sessionB, "get_status", map[string]any{}, false)
	sessionCall(t, c, "POST", "/v1/account/switch", map[string]string{"account": acc}, nil)
	for _, id := range []string{sessionA, sessionB} {
		sessionError(t, c.Do(context.Background(), "GET", "/v1/sessions/"+id, nil, nil), 404, "not_found")
	}
	var res json.RawMessage
	sessionCall(t, c, "POST", "/mcp?session="+sessionA, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "list_sessions", "arguments": map[string]any{}}}, &res)
	if !strings.Contains(string(res), "session_closed") {
		t.Fatalf("stale MCP caller: %s", res)
	}
	hub.Lock(func() {
		byes := map[string]bool{}
		for _, d := range hub.Devices {
			if d.Account == other {
				for _, bye := range d.Byes {
					if id, ok := bye["session_id"].(string); ok {
						byes[id] = true
					}
				}
			}
			if len(d.Calls["list_sessions"]) != 0 {
				t.Error("forwarded stale session to hub")
			}
		}
		if !byes[sessionA] || byes[sessionB] {
			t.Errorf("byes to the previous account: %v (want the mapped session only)", byes)
		}
	})
}

func TestDeadPIDReclaimsInbox(t *testing.T) {
	var dead atomic.Bool
	const syntheticPID = 5930
	c, e, _, layout := startWithOptions(t, nil, func(opt *engine.Options) {
		opt.SessionProcessBirth = func(_ context.Context, pid int) (time.Time, error) {
			if pid == syntheticPID && dead.Load() {
				return time.Time{}, os.ErrProcessDone
			}
			return time.Unix(200, 0), nil
		}
	})
	cwd := t.TempDir()
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	openSession(t, c, sessionB, cwd, "codex", syntheticPID)
	sessionCall(t, c, "POST", "/v1/local/messages", map[string]any{"from_session_id": sessionA, "to_session_id": sessionB, "body": "discard on sweep"}, nil)
	dead.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	defer func() { cancel(); <-done }()
	file := filepath.Join(layout.State, "local-inbox", sessionB+".json")
	for {
		if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("swept inbox file remains")
		}
		time.Sleep(20 * time.Millisecond)
	}
	sessionError(t, c.Do(ctx, "GET", "/v1/sessions/"+sessionB, nil, nil), 404, "not_found")
}

func TestHandoffRemembersOnlySixteenDistinctHashes(t *testing.T) {
	c, _, _, _ := start(t)
	cwd := t.TempDir()
	sessionCall(t, c, "POST", "/v1/sessions", map[string]any{"session_id": sessionA, "cwd": cwd, "pid": os.Getpid(), "harness": "pi", "open_command_id": "command"}, nil)
	openSession(t, c, sessionB, cwd, "codex", os.Getpid())
	path := "/v1/sessions/" + sessionA + "/context/delta"
	var first, latest contextWire
	sessionCall(t, c, "GET", path, nil, &first)
	for range 16 {
		sessionCall(t, c, "POST", "/v1/local/messages", map[string]string{"from_session_id": sessionB, "to_session_id": sessionA, "body": "ping"}, nil)
		sessionCall(t, c, "GET", path, nil, &latest)
	}
	var delta contextWire
	sessionCall(t, c, "GET", path+"?since="+first.Hash, nil, &delta)
	if !strings.Contains(delta.Text, "Handoff:") {
		t.Fatal("the evicted hash acknowledged the handoff")
	}
	sessionCall(t, c, "GET", path+"?since="+latest.Hash, nil, &delta)
	if strings.Contains(delta.Text, "Handoff:") {
		t.Fatal("the retained hash did not acknowledge the handoff")
	}
}
