package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/mcp"
)

func TestMCPUsesLocalAPIGuard(t *testing.T) {
	c, _, _, _ := start(t)
	for _, tc := range []struct {
		name, host, origin, auth string
		want                     int
	}{
		{"authorized", "", "", "Bearer " + c.Endpoint.Token, 200},
		{"bad host", "evil.example", "", "Bearer " + c.Endpoint.Token, 403},
		{"origin", "", "https://evil.example", "Bearer " + c.Endpoint.Token, 403},
		{"missing token", "", "", "", 401},
		{"wrong token", "", "", "Bearer wrong", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := http.NewRequest(http.MethodPost, c.Endpoint.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			if err != nil {
				t.Fatal(err)
			}
			r.Host = tc.host
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			r.Header.Set("Authorization", tc.auth)
			resp, err := c.HTTP.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
	var status struct {
		Features []string `json:"features"`
	}
	if err := c.Do(context.Background(), http.MethodGet, "/v1/status", nil, &status); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(status.Features, "mcp_v1") {
		t.Fatalf("features = %v", status.Features)
	}
}

func TestMCPStdioAndHTTPExchangeLocalMessages(t *testing.T) {
	c, _, _, _ := start(t)
	cwd := t.TempDir()
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stdin, writeStdin := io.Pipe()
	stdout, writeStdout := io.Pipe()
	defer stdout.Close()
	defer writeStdin.Close()
	done := make(chan error, 1)
	go func() {
		defer writeStdout.Close()
		defer stdin.Close()
		done <- mcp.RunStdio(ctx, mcp.Endpoint{URL: c.Endpoint.URL, Token: c.Endpoint.Token}, mcp.Session{CWD: cwd, Harness: "codex", PID: os.Getpid()}, stdin, writeStdout)
	}()
	stdioOut := bufio.NewScanner(stdout)
	call := func(stdio bool, name string, args map[string]any, out any) {
		t.Helper()
		request := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
		var envelope json.RawMessage
		if stdio {
			if err := json.NewEncoder(writeStdin).Encode(request); err != nil {
				t.Fatal(err)
			}
			if !stdioOut.Scan() {
				t.Fatalf("stdio reply: %v", stdioOut.Err())
			}
			envelope = stdioOut.Bytes()
		} else if err := c.Do(ctx, "POST", "/mcp?session="+sessionA, request, &envelope); err != nil {
			t.Fatal(err)
		}
		var response struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(envelope, &response); err != nil || response.Result.IsError || len(response.Result.Content) != 1 {
			t.Fatalf("%s: %s (%v)", name, envelope, err)
		}
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), out); err != nil {
			t.Fatal(err)
		}
	}
	var stdioID string
	for _, stdio := range []bool{true, false} {
		var list struct {
			Desktop []struct{} `json:"local_desktop"`
			Local   []struct {
				ID      string `json:"session_id"`
				Harness string
			} `json:"local_outside_desktop"`
		}
		call(stdio, "list_sessions", nil, &list)
		if len(list.Local) != 2 || list.Desktop == nil || len(list.Desktop) != 0 {
			t.Fatalf("list_sessions: %+v", list)
		}
		for _, s := range list.Local {
			if s.Harness == "codex" {
				stdioID = s.ID
			}
		}
		if stdioID == "" {
			t.Fatal("missing stdio session")
		}
	}
	type item struct {
		ID, Body string
		From     string `json:"from_session_id"`
	}
	var sent struct{ ID string }
	var page struct {
		Items  []item
		Cursor string
	}
	call(false, "send_message", map[string]any{"to": stdioID, "body": "ping"}, &sent)
	call(true, "read_inbox", nil, &page)
	if len(page.Items) != 1 || page.Items[0] != (item{sent.ID, "ping", sessionA}) {
		t.Fatalf("stdio inbox: %+v", page)
	}
	call(true, "read_inbox", map[string]any{"cursor": page.Cursor}, &page)
	if len(page.Items) != 0 {
		t.Fatalf("stdio ack: %+v", page)
	}
	call(true, "send_message", map[string]any{"to": sessionA, "body": "pong"}, &sent)
	call(false, "read_inbox", nil, &page)
	if len(page.Items) != 1 || page.Items[0] != (item{sent.ID, "pong", stdioID}) {
		t.Fatalf("HTTP inbox: %+v", page)
	}
	writeStdin.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestMCPHubSessionIdentityAndInboxAck(t *testing.T) {
	c, _, hub, _ := start(t)
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	openSession(t, c, sessionA, cwd, "pi", os.Getpid())
	var page struct {
		Items  []map[string]any
		Cursor string
	}
	decodeJSON(t, callAs(t, c, sessionA, "read_inbox", map[string]any{}, false), &page)
	if len(page.Items) != 1 || page.Items[0]["id"] != "fixture-item" || page.Items[0]["label"] == nil || page.Cursor == "" {
		t.Fatalf("read_inbox: %+v", page)
	}
	decodeJSON(t, callAs(t, c, sessionA, "read_inbox", map[string]any{"cursor": page.Cursor}, false), &page)
	if len(page.Items) != 0 {
		t.Fatalf("after the receipt: %+v", page)
	}
	callAs(t, c, sessionA, "list_sessions", map[string]any{"where": "company"}, false)
	hub.Lock(func() {
		for _, d := range hub.Devices {
			reads := d.Calls["read_inbox"]
			if len(reads) != 2 || reads[0]["cursor"] != "" || reads[1]["cursor"] != "fixture-cursor" {
				t.Errorf("read_inbox calls: %+v", reads)
			}
			for _, name := range []string{"read_inbox", "list_sessions"} {
				for _, call := range d.Calls[name] {
					if call["session_id"] != nil || call["_meta"].(map[string]any)[mcp.SessionMeta] != sessionA {
						t.Errorf("%s lost its caller or took a session argument: %+v", name, call)
					}
				}
			}
		}
	})
}

func TestStdioReportsHubMirrorState(t *testing.T) {
	for _, state := range []string{"failed", "local_only"} {
		t.Run(state, func(t *testing.T) {
			c, _, hub, _ := start(t)
			cwd := t.TempDir()
			if state == "failed" {
				signInMappedSession(t, c, cwd)
				hub.Lock(func() { hub.RejectV7Hello = true })
			}
			var output, diagnostics bytes.Buffer
			input := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_status"}}` + "\n")
			err := mcp.RunStdio(context.Background(), mcp.Endpoint{URL: c.Endpoint.URL, Token: c.Endpoint.Token}, mcp.Session{CWD: cwd, Harness: "codex", PID: os.Getpid(), Diagnostics: &diagnostics}, input, &output)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(diagnostics.String(), "\n") != 1 || !strings.Contains(diagnostics.String(), state) {
				t.Fatalf("stderr: %q", diagnostics.String())
			}
			var reply struct {
				Result struct{ Content []struct{ Text string } }
			}
			if err := json.Unmarshal(output.Bytes(), &reply); err != nil || len(reply.Result.Content) != 1 {
				t.Fatalf("get_status: %s (%v)", output.String(), err)
			}
			var info struct {
				Session struct{ Hub struct{ State, Error string } }
			}
			if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &info); err != nil || info.Session.Hub.State != state || (state == "failed" && info.Session.Hub.Error != "invalid_request") {
				t.Fatalf("mirror status: %+v (%v)", info, err)
			}
		})
	}
}

// A personal session (folder outside every company project) calls company
// hubs as the device: it never registers there, not even hidden, so it never
// shows up in a company's sessions.
func TestMCPHubPersonalSessionCallsAsDevice(t *testing.T) {
	birth := time.Unix(200, 0).UTC()
	c, _, hub, _ := startWithOptions(t, nil, func(opt *engine.Options) {
		opt.SessionProcessBirth = func(context.Context, int) (time.Time, error) { return birth, nil }
	})
	hub.Lock(func() {
		hub.Names["arca"] = "ARCA"
		hub.Members[acc] = []string{"lumen", "arca"}
		hub.RequireStatusSession = true
		hub.OwnStatus = map[string]any{"inbox": map[string]any{"unread": 0}}
	})
	signInMappedSession(t, c, t.TempDir()) // The folder used below is unmapped.
	cwd := t.TempDir()
	opened := openSession(t, c, sessionA, cwd, "codex", os.Getpid())
	if opened.Company != "" {
		t.Fatalf("expected unmapped session: %+v", opened)
	}
	for range 2 {
		data := callAs(t, c, sessionA, "get_status", map[string]any{}, false)
		companies, _ := data["companies"].(map[string]any)
		for _, company := range []string{"arca", "lumen"} {
			if status, _ := companies[company].(map[string]any); status["inbox"] == nil {
				t.Fatalf("get_status %s: %v", company, data)
			}
		}
		if states, _ := data["session"].(map[string]any)["hubs"].(map[string]any); len(states) != 0 {
			t.Fatalf("personal session mirrored: %v", data)
		}
	}
	sessionCall(t, c, "PUT", "/v1/sessions/"+sessionA, map[string]any{"busy": true, "note": "working"}, nil)
	sessionCall(t, c, "DELETE", "/v1/sessions/"+sessionA, nil, nil)
	hub.Lock(func() {
		for _, d := range hub.Devices {
			for _, hello := range d.Hellos {
				if hello["session_id"] == sessionA {
					t.Errorf("%s: personal session registered: %v", d.Slug, hello)
				}
			}
			for _, bye := range d.Byes {
				if bye["session_id"] == sessionA {
					t.Errorf("%s: personal session bye: %v", d.Slug, bye)
				}
			}
			for _, call := range d.Calls["get_status"] {
				if call["_meta"].(map[string]any)[mcp.SessionMeta] == sessionA {
					t.Errorf("%s: get_status carried the personal session: %v", d.Slug, call)
				}
			}
		}
	})
}

func TestMCPHubLazyFailureAndSelfPresence(t *testing.T) {
	c, _, hub, _ := start(t)
	hub.Lock(func() {
		hub.Names["arca"] = "ARCA"
		hub.Members[acc] = []string{"lumen", "arca"}
	})
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	hub.Lock(func() { hub.RejectV7Hello = true; hub.RequireStatusSession = true })
	// A lumen session calling arca registers there lazily; its hello error surfaces.
	openSession(t, c, sessionA, cwd, "codex", os.Getpid())
	sessionCall(t, c, "POST", "/v1/sessions", map[string]any{"session_id": sessionB, "cwd": cwd, "pid": os.Getpid(), "harness": "pi", "hub_presence": "self"}, nil)
	send := map[string]any{"to": "@someone", "body": "hi", "company": "arca"}
	failed := callAs(t, c, sessionA, "send_message", send, true)
	detail, _ := failed["error"].(map[string]any)
	if detail["code"] != "invalid_request" || detail["message"] != "fixture hello rejected" {
		t.Fatalf("hello error lost: %v", failed)
	}
	callAs(t, c, sessionB, "send_message", send, false)
	hub.Lock(func() {
		for _, d := range hub.Devices {
			if d.Slug != "arca" {
				continue
			}
			sends := d.Calls["send_message"]
			if len(d.Calls["hello"]) != 1 || d.Calls["hello"][0]["session_id"] != sessionA || len(sends) != 1 || sends[0]["_meta"].(map[string]any)[mcp.SessionMeta] != sessionB {
				t.Errorf("hub calls: %v", d.Calls)
			}
		}
	})
}

// callAs calls one tool over HTTP bound to session and returns its JSON.
func callAs(t *testing.T, c *Client, session, name string, args map[string]any, fail bool) map[string]any {
	t.Helper()
	var res struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
		Error json.RawMessage
	}
	sessionCall(t, c, "POST", "/mcp?session="+session, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}, &res)
	if res.Result.IsError != fail || len(res.Error) > 0 || len(res.Result.Content) != 1 {
		t.Fatalf("%s: %+v", name, res)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Result.Content[0].Text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func decodeJSON(t *testing.T, in map[string]any, out any) {
	t.Helper()
	b, _ := json.Marshal(in)
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}

func TestMCPHubLostHelloResponseRetriesAndCloses(t *testing.T) {
	var lost *lostHelloResponse
	c, _, hub, _ := startWithOptions(t, nil, func(opt *engine.Options) { lost = simulateLostHello(opt, "", context.DeadlineExceeded) })
	hub.Lock(func() {
		hub.Names["arca"] = "ARCA"
		hub.Members[acc] = []string{"lumen", "arca"}
	})
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	hub.Lock(func() { hub.RequireStatusSession = true; hub.OwnStatus = map[string]any{"online": true} })
	for _, id := range []string{sessionA, sessionB} {
		openSession(t, c, id, cwd, "codex", os.Getpid())
		lost.next.Store(true)
		send := map[string]any{"to": "@someone", "body": "hi", "company": "arca"}
		callAs(t, c, id, "send_message", send, true)
		if id == sessionB {
			callAs(t, c, id, "send_message", send, false)
		}
		sessionCall(t, c, "DELETE", "/v1/sessions/"+id, nil, nil)
	}
	hub.Lock(func() {
		for _, d := range hub.Devices {
			if d.Slug != "arca" {
				continue
			}
			if len(d.Hellos) != 3 || len(d.Calls["send_message"]) != 1 || len(d.Byes) != 2 || d.Byes[0]["session_id"] != sessionA || d.Byes[1]["session_id"] != sessionB {
				t.Errorf("lost hello cleanup/retry: hellos=%v calls=%v byes=%v", d.Hellos, d.Calls["send_message"], d.Byes)
			}
		}
	})
}

type lostHelloResponse struct {
	next      atomic.Bool
	transport http.RoundTripper
	sessionID string
	err       error
}

func simulateLostHello(opt *engine.Options, id string, err error) *lostHelloResponse {
	transport := &lostHelloResponse{transport: opt.HTTP.Transport, sessionID: id, err: err}
	opt.HTTP.Transport = transport
	return transport
}

func (t *lostHelloResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.next.Load() && strings.HasSuffix(r.URL.Path, "/mcp") && r.GetBody != nil {
		body, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		var rpc struct {
			Params struct {
				Name      string
				Arguments struct {
					SessionID string `json:"session_id"`
				}
			}
		}
		err = json.NewDecoder(body).Decode(&rpc)
		body.Close()
		if err == nil && rpc.Params.Name == "hello" && (t.sessionID == "" || rpc.Params.Arguments.SessionID == t.sessionID) && t.next.CompareAndSwap(true, false) {
			// The hub commits the hello, but mm never sees its reply.
			resp, err := t.transport.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			return nil, t.err
		}
	}
	return t.transport.RoundTrip(r)
}
