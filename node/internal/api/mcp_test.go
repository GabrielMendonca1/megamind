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
		} else if err := c.Do(ctx, "POST", "/mcp", request, &envelope); err != nil {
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
			Items []struct {
				ID      string `json:"session_id"`
				Harness string
			}
		}
		call(stdio, "local_list", nil, &list)
		if len(list.Items) != 2 {
			t.Fatalf("local_list: %+v", list)
		}
		for _, s := range list.Items {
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
	call(false, "local_send", map[string]any{"from_session_id": sessionA, "to_session_id": stdioID, "body": "ping"}, &sent)
	call(true, "local_read", nil, &page)
	if len(page.Items) != 1 || page.Items[0] != (item{sent.ID, "ping", sessionA}) {
		t.Fatalf("stdio inbox: %+v", page)
	}
	call(true, "local_read", map[string]any{"cursor": page.Cursor}, &page)
	if len(page.Items) != 0 {
		t.Fatalf("stdio ack: %+v", page)
	}
	call(true, "local_send", map[string]any{"to_session_id": sessionA, "body": "pong"}, &sent)
	call(false, "local_read", map[string]any{"session_id": sessionA}, &page)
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
	call := func(name string, args map[string]any, out any) {
		t.Helper()
		args["session_id"] = sessionA
		var res struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
			Error json.RawMessage
		}
		sessionCall(t, c, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}, &res)
		if res.Result.IsError || len(res.Error) > 0 || len(res.Result.Content) != 1 {
			t.Fatalf("%s: %+v", name, res)
		}
		if err := json.Unmarshal([]byte(res.Result.Content[0].Text), out); err != nil {
			t.Fatal(err)
		}
	}
	var page struct{ Cursor string }
	call("read", map[string]any{"cursor": ""}, &page)
	if page.Cursor != "fixture-cursor" {
		t.Fatalf("read cursor: %q", page.Cursor)
	}
	var ack struct{ Acknowledged []string }
	call("acknowledge", map[string]any{"cursor": page.Cursor}, &ack)
	if !slices.Equal(ack.Acknowledged, []string{"fixture-item"}) {
		t.Fatalf("ack: %+v", ack)
	}
	call("who", map[string]any{}, new(any))
	hub.Lock(func() {
		for _, d := range hub.Devices {
			for _, name := range []string{"read", "acknowledge", "who"} {
				calls := d.Calls[name]
				if len(calls) != 1 || calls[0]["session_id"] != sessionA {
					t.Errorf("%s lost caller: %+v", name, calls)
				}
			}
			if calls := d.Calls["acknowledge"]; len(calls) == 1 && calls[0]["cursor"] != page.Cursor {
				t.Errorf("ack lost cursor: %+v", calls)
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
			input := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"session_info"}}` + "\n")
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
				t.Fatalf("session_info: %s (%v)", output.String(), err)
			}
			var info struct{ Hub struct{ State, Error string } }
			if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &info); err != nil || info.Hub.State != state || (state == "failed" && info.Hub.Error != "invalid_request") {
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
	for _, company := range []string{"arca", "lumen", "arca"} {
		data := callLazyFixture(t, c, "status", map[string]any{"company": company, "session_id": sessionA}, false)
		if data["inbox"] == nil {
			t.Fatalf("status %s: %v", company, data)
		}
	}
	data := callLazyFixture(t, c, "session_info", map[string]any{"session_id": sessionA}, false)
	if states, _ := data["hubs"].(map[string]any); len(states) != 0 {
		t.Fatalf("session_info: %v", data)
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
			for _, call := range d.Calls["status"] {
				if call["session_id"] == sessionA {
					t.Errorf("%s: status carried the personal session: %v", d.Slug, call)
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
	failed := callLazyFixture(t, c, "status", map[string]any{"company": "arca", "session_id": sessionA}, true)
	detail, _ := failed["error"].(map[string]any)
	if detail["code"] != "invalid_request" || detail["message"] != "fixture hello rejected" {
		t.Fatalf("hello error lost: %v", failed)
	}
	self := callLazyFixture(t, c, "status", map[string]any{"company": "arca", "session_id": sessionB}, true)
	detail, _ = self["error"].(map[string]any)
	if detail["code"] != "not_found" {
		t.Fatalf("self caller did not reach hub unchanged: %v", self)
	}
	hub.Lock(func() {
		for _, d := range hub.Devices {
			if d.Slug != "arca" {
				continue
			}
			if len(d.Calls["hello"]) != 1 || d.Calls["hello"][0]["session_id"] != sessionA || len(d.Calls["status"]) != 1 || d.Calls["status"][0]["session_id"] != sessionB {
				t.Errorf("hub calls: %v", d.Calls)
			}
		}
	})
}

func callLazyFixture(t *testing.T, c *Client, name string, args map[string]any, fail bool) map[string]any {
	t.Helper()
	var res struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
		Error json.RawMessage
	}
	sessionCall(t, c, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}, &res)
	if res.Result.IsError != fail || len(res.Error) > 0 || len(res.Result.Content) != 1 {
		t.Fatalf("%s: %+v", name, res)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Result.Content[0].Text), &out); err != nil {
		t.Fatal(err)
	}
	return out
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
		callLazyFixture(t, c, "status", map[string]any{"company": "arca", "session_id": id}, true)
		if id == sessionB {
			data := callLazyFixture(t, c, "status", map[string]any{"company": "arca", "session_id": id}, false)
			if data["online"] != true {
				t.Fatalf("retry returned: %v", data)
			}
		}
		sessionCall(t, c, "DELETE", "/v1/sessions/"+id, nil, nil)
	}
	hub.Lock(func() {
		for _, d := range hub.Devices {
			if d.Slug != "arca" {
				continue
			}
			if len(d.Hellos) != 3 || len(d.Calls["status"]) != 1 || len(d.Byes) != 2 || d.Byes[0]["session_id"] != sessionA || d.Byes[1]["session_id"] != sessionB {
				t.Errorf("lost hello cleanup/retry: hellos=%v calls=%v byes=%v", d.Hellos, d.Calls["status"], d.Byes)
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
