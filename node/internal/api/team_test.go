package api

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/vault"
)

// Reload runs as mm does after a restart, without starting an Agent.
func teamClient(t *testing.T, more ...string) (*Client, func() *Client) {
	t.Helper()
	c, e, hub, layout := start(t)
	signInOther(t, c, hub, acc)
	company := e.Companies()[0]
	dir := filepath.Join(layout.State, "teams", "run")
	must(t, os.MkdirAll(filepath.Join(dir, "megamind", "mm"), 0700))
	work := filepath.Join(dir, "work")
	must(t, os.Mkdir(work, 0700))
	work, err := filepath.EvalSymlinks(work)
	must(t, err)
	run := map[string]any{"id": "run", "command": "cmd", "run": "work", "token": "team_live", "dir": dir, "work": work,
		"account": acc, "company": company.Slug, "device": company.DeviceID, "origin": company.Origin}
	for _, field := range more {
		run[field] = true
	}
	ended := maps.Clone(run)
	ended["id"], ended["command"], ended["token"], ended["over"] = "old", "old", "team_ended", "limit"
	data, err := json.Marshal([]map[string]any{run, ended})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(layout.State, "team-runs.json"), data, 0600))
	e, err = engine.New(engine.Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), HTTP: hub.Client()})
	must(t, err)
	c = serve(t, &Server{E: e, Layout: layout})
	c.Endpoint.Token = "team_live"
	return c, func() *Client {
		e, err := engine.New(engine.Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), HTTP: hub.Client()})
		must(t, err)
		c := serve(t, &Server{E: e, Layout: layout})
		c.Endpoint.Token = "team_live"
		return c
	}
}

func TestTeamToken(t *testing.T) {
	c, _ := teamClient(t)
	var status map[string]any
	sessionCall(t, c, "GET", "/v1/status", nil, &status)
	features, _ := status["features"].([]any)
	if len(status) != 2 || status["version"] != engine.Version || len(features) != 1 || features[0] != engine.SessionResultsFeature {
		t.Fatalf("team status: %v", status)
	}
	const sessions = "/v1/sessions"
	in := engine.SessionOpen{ID: sessionA, Command: "other", Harness: "pi", PID: os.Getpid()}
	open := func() error { return c.Do(t.Context(), "POST", sessions, in, nil) }
	sessionError(t, open(), 403, "forbidden")
	in.Command = "cmd"
	must(t, open())
	in.ID = sessionB
	sessionError(t, open(), 403, "forbidden")

	for _, route := range []string{
		"GET /v1/accounts", "GET /v1/teams", "POST /v1/teams/stop", "POST /v1/shutdown",
		"GET /v1/companies", "GET /v1/companies/lumen/projects", "PUT /v1/companies/lumen/prefs",
		"GET /v1/local/sessions", "POST /v1/sessions/attach", "GET /v1/sessions/" + sessionA + "/context/static",
		"POST /hub/lumen/mcp", "GET /hub/lumen/board", "GET /hub/lumen/events", "GET /v1/events",
	} {
		method, path, _ := strings.Cut(route, " ")
		resp, err := c.HTTP.Do(request(t, c, t.Context(), method, path, nil))
		must(t, err)
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Errorf("%s: %d, want 403", route, resp.StatusCode)
		}
	}
	for _, tc := range []struct {
		method, suffix string
		body           any
	}{
		{"GET", "", nil},
		{"PUT", "", map[string]bool{"busy": true}},
		{"GET", "/deliveries", nil},
		{"POST", "/deliveries/ack", map[string]string{"token": "receipt"}},
		{"PUT", "/transcript", map[string][]string{"turns": {}}},
		{"POST", "/result", engine.SessionResult{Outcome: "ended"}},
		{"DELETE", "", nil},
	} {
		err := c.Do(t.Context(), tc.method, sessions+"/"+sessionB+tc.suffix, tc.body, nil)
		sessionError(t, err, 403, "forbidden")
		sessionCall(t, c, tc.method, sessions+"/"+sessionA+tc.suffix, tc.body, nil)
	}
	c.Endpoint.Token = "team_ended"
	sessionError(t, c.Do(t.Context(), "GET", "/v1/status", nil, nil), 401, "unauthenticated")
}

func TestTeamBeforeOpen(t *testing.T) {
	c, restart := teamClient(t)
	report := func(wantError bool) {
		t.Helper()
		var out json.RawMessage
		sessionCall(t, c, "POST", "/mcp", json.RawMessage(`{
			"jsonrpc":"2.0", "id":1, "method":"tools/call",
			"params":{"name":"reply_request", "arguments":{"id":"run", "status":"done",
				"result":"What changed: fixed. Proof: tested. Needs: none."}}
		}`), &out)
		if text, failed := toolText(t, out); failed != wantError {
			t.Errorf("report: %s", text)
		}
	}
	report(true)
	// A failed open can reserve the id without opening a session.
	in := engine.SessionOpen{ID: sessionA, Command: "cmd", Harness: "pi"}
	sessionError(t, c.Do(t.Context(), "POST", "/v1/sessions", in, nil), 400, "invalid_request")
	report(true)
	in.PID = os.Getpid()
	sessionCall(t, c, "POST", "/v1/sessions", in, nil)
	// mm restarts, and the session reports before its Agent opened it again.
	c = restart()
	report(false)
	// What goes to the server waits until its Agent opened it again.
	board := make(chan json.RawMessage, 1)
	go func() {
		var out json.RawMessage
		_ = c.Do(t.Context(), "POST", "/mcp", json.RawMessage(`{"jsonrpc":"2.0", "id":2, "method":"tools/call", "params":{"name":"read_board", "arguments":{}}}`), &out)
		board <- out
	}()
	select {
	case out := <-board:
		t.Fatalf("the board did not wait: %s", out)
	case <-time.After(time.Second):
	}
	sessionError(t, c.Do(t.Context(), "GET", "/v1/sessions/"+sessionA, nil, nil), 404, "not_found")
	sessionCall(t, c, "POST", "/v1/sessions", in, nil)
	if text, _ := toolText(t, <-board); text == "" || strings.Contains(text, "hub_unavailable") || strings.Contains(text, "session_") {
		t.Errorf("board after the restart: %s", text)
	}
}

// The token of the hive's session has the hive's tools, and no other one has.
func TestHiveToken(t *testing.T) {
	for _, more := range [][]string{nil, {"hive"}} {
		c, _ := teamClient(t, more...)
		must(t, c.Do(t.Context(), "POST", "/v1/sessions", engine.SessionOpen{ID: sessionA, Command: "cmd", Harness: "pi", PID: os.Getpid()}, nil))
		var reply struct {
			Result struct {
				Tools []struct{ Name string }
			}
		}
		must(t, c.Do(t.Context(), "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, &reply))
		names := ""
		for _, tool := range reply.Result.Tools {
			names += tool.Name + " "
		}
		if strings.Contains(names, "hive_land") != (more != nil) || strings.Contains(names, "read_channels") != (more != nil) || !strings.Contains(names, "read_board") {
			t.Errorf("%v: %s", more, names)
		}
	}
}
