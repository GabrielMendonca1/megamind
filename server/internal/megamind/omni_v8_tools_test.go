//go:build testing

package megamind_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// rpcV8 posts one JSON-RPC call with an MCP protocol header (and optional
// extra headers) and returns the decoded envelope.
func (a *omniTestAPI) rpcV8(t *testing.T, token, protocol, method string, params any, headers ...string) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(omniRPCBody(method, params))
	req := httptest.NewRequest("POST", "https://mainframe.example/api/omni/mcp", bytes.NewReader(raw))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if protocol != "" {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	return omniJSON(t, rec, 200)
}

// modelCall is a tools/call as a model's client makes it through mm: the
// caller session and request id in _meta, never arguments.
func modelCall(name string, args map[string]any) map[string]any {
	public, meta := map[string]any{}, map[string]any{}
	for k, v := range args {
		switch k {
		case "session_id":
			meta["megamind/session_id"] = v
		case "request_id":
			meta["megamind/request_id"] = v
		default:
			public[k] = v
		}
	}
	return map[string]any{"name": name, "arguments": public, "_meta": meta}
}

// v8 calls one tool the way a model sees it (no full format) and returns
// the payload and its JSON text; a tool error fails the test.
func (a *omniTestAPI) v8(t *testing.T, token, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	res := a.rpcV8(t, token, "2025-06-18", "tools/call", modelCall(name, args))
	result := res["result"].(map[string]any)
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	require.NotContains(t, result, "isError", text)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &payload), text)
	return payload, text
}

func (a *omniTestAPI) v8Error(t *testing.T, token, name string, args map[string]any) map[string]any {
	t.Helper()
	res := a.rpcV8(t, token, "2025-06-18", "tools/call", modelCall(name, args))
	result := res["result"].(map[string]any)
	require.Equal(t, true, result["isError"], result)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &payload))
	return payload["error"].(map[string]any)
}

func TestOmniV8DelegateAwaitAndStatus(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, partner := omniChatPartner(t, a, "v8-partner@example.com", "partner", "Partner laptop")
	worker := uuid.NewString()
	omniHello(t, a, partner, map[string]any{"session_id": worker, "label": "Partner worker", "project_id": "mainframe"})
	mine := uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": mine, "label": "Owner main", "project_id": "mainframe", "last_prompt": "fix the login"})

	// E8: a bad address gets candidates; the second call succeeds.
	miss := a.v8Error(t, owner, "delegate_task", map[string]any{"to": "Partner workr", "title": "Fix", "body": "Do it"})
	require.Equal(t, "not_found", miss["code"])
	require.Equal(t, "to", miss["field"])
	require.Contains(t, miss["candidates"], "Partner worker")

	// E3: delegate without a session id (implicit caller), the worker replies,
	// await returns the result in one held call.
	out, text := a.v8(t, owner, "delegate_task", map[string]any{"to": "Partner worker", "title": "Fix login", "body": "Please fix"})
	id := out["id"].(string)
	require.Equal(t, "sent", out["state"])
	require.Contains(t, text, id)
	go func() {
		time.Sleep(300 * time.Millisecond)
		a.tool(t, partner, "reply_request", map[string]any{"session_id": worker, "id": id, "status": "accepted"})
		a.tool(t, partner, "reply_request", map[string]any{"session_id": worker, "id": id, "status": "done", "result": "fixed in abc123"})
	}()
	ready, text := a.v8(t, owner, "wait_for", map[string]any{"ids": []any{id}, "timeout_s": 10})
	require.Len(t, ready["ready"], 1, text)
	require.Equal(t, "fixed in abc123", ready["ready"].([]any)[0].(map[string]any)["result"])

	// The implicit caller is not a listed session anywhere.
	who := a.tool(t, owner, "list_sessions", map[string]any{})
	sessions := omniPersonByHandle(t, who, "omni-user")["sessions"].([]any)
	require.Len(t, sessions, 1)

	// E1: status me names the working session and the delegation.
	status, text := a.v8(t, owner, "get_status", map[string]any{})
	require.Len(t, status["sessions"], 1)
	require.Contains(t, text, "Owner main")
	require.Contains(t, text, "fix the login")
	require.Contains(t, text, "fixed in abc123")

	// An ask for me shows up under asks_for_me.
	a.tool(t, partner, "delegate_task", map[string]any{"session_id": worker, "to": "@omni-user", "title": "Review PR", "body": "Can you review?", "request_id": uuid.NewString()})
	status, text = a.v8(t, owner, "get_status", map[string]any{})
	require.Contains(t, text, "Review PR")

	// E7: search finds the reply.
	hits, _ := a.v8(t, owner, "search_workspace", map[string]any{"query": "abc123"})
	require.NotEmpty(t, hits["hits"])

	// session_read summary of another person's session; steer is refused.
	read, _ := a.v8(t, owner, "read_session", map[string]any{"session": worker[:8]})
	require.Equal(t, "Partner worker", read["session"].(map[string]any)["label"])
	refused := a.v8Error(t, owner, "steer_session", map[string]any{"session": worker[:8], "input": "stop"})
	require.Equal(t, "not_your_session", refused["code"])
	refused = a.v8Error(t, owner, "stop_session", map[string]any{"session": worker})
	require.Equal(t, "not_your_session", refused["code"])
}

func TestOmniV8StatusCallerSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	personal, _ := a.enrollLabeled(t, "Gabriel personal")
	other, _ := a.enrollLabeled(t, "Gabriel other device")
	me := func(token string, args map[string]any) map[string]any {
		t.Helper()
		status, _ := a.v8(t, token, "get_status", args)
		return status["me"].(map[string]any)
	}
	unbound := me(personal, nil)
	require.NotContains(t, unbound, "session_id")
	require.NotContains(t, unbound, "session")
	omniHello(t, a, personal, map[string]any{"session_id": sessionOne, "label": "Personal pane", "agent_protocol": "v7", "hidden": true})
	for _, args := range []map[string]any{{"scope": "me", "session_id": sessionOne}, nil} {
		bound := me(personal, args)
		require.Equal(t, sessionOne, bound["session_id"])
		require.Equal(t, sessionOne[:8], bound["session"])
	}
	require.NotContains(t, me(other, nil), "session_id")
	require.Equal(t, "forbidden", a.v8Error(t, other, "get_status", map[string]any{"session_id": sessionOne})["code"])

	// An existing implicit session is also a binding; status itself doesn't create one.
	a.v8(t, other, "read_inbox", nil)
	implicit := me(other, nil)
	id, ok := implicit["session_id"].(string)
	require.True(t, ok)
	require.Len(t, id, 36)
	require.Equal(t, id[:8], implicit["session"])
}

// startHeldV8 runs a held MCP call while the test drives its desktop or inbox side.
func (a *omniTestAPI) startHeldV8(t *testing.T, token string, params map[string]any) (*httptest.ResponseRecorder, <-chan struct{}) {
	t.Helper()
	raw, err := json.Marshal(omniRPCBody("tools/call", params))
	require.NoError(t, err)
	req := httptest.NewRequest("POST", "https://mainframe.example/api/omni/mcp", bytes.NewReader(raw))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.mux.ServeHTTP(rec, req)
	}()
	t.Cleanup(func() { <-done })

	return rec, done
}

func TestOmniV8SessionStartLegacyDesktop(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	caller := uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": caller, "label": "Caller session"})
	omniHello(t, a, pi, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Old desktop", "features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	f := a.v8Error(t, pi, "start_session", map[string]any{"project": "mainframe", "worktree": true})
	require.Equal(t, "unsupported_feature", f["code"])
	require.Contains(t, f["hint"], "Update mm")
	require.Empty(t, omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"])

	// The caller is the origin, but the frozen App must get no new keys.
	out, wait := a.heldCall(t, pi, caller, "start_session", map[string]any{"project": "mainframe", "prompt": "run tests"})
	var items []any
	require.Eventually(t, func() bool {
		items = omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"].([]any)
		return len(items) == 1
	}, 3*time.Second, 50*time.Millisecond)
	id := items[0].(map[string]any)["id"].(string)
	require.Equal(t, map[string]any{"project_id": "mainframe", "prompt": "run tests", "harness": "pi"}, items[0].(map[string]any)["args"])
	child := omniHello(t, a, pi, map[string]any{"session_id": uuid.NewString(), "label": "Started session", "open_command_id": id})
	require.Equal(t, caller, child["session"].(map[string]any)["origin_session_id"])
	require.Equal(t, 204, a.request("POST", operatorCommands+"/"+id+"/result", pi, map[string]any{"ok": true}).Code)
	require.Equal(t, id, omniToolPayload(t, <-out)["command_id"])
	wait()
}

func TestOmniV8StartRetryReusesCommand(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	caller := uuid.NewString()
	omniHello(t, a, token, map[string]any{"session_id": caller, "label": "Retry caller"})
	omniHello(t, a, token, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Retry desktop", "features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	opens := func() int {
		n, err := a.app.CountRecords("mm_device_commands", dbx.HashExp{"kind": "open"})
		require.NoError(t, err)
		return int(n)
	}
	for i, explicit := range []bool{false, true} {
		args := map[string]any{"project": "mainframe", "prompt": "Retry test"}
		if explicit {
			args["request_id"] = uuid.NewString()
		}
		first, waitFirst := a.heldCall(t, token, caller, "start_session", args)
		require.Eventually(t, func() bool { return opens() == i+1 }, 3*time.Second, 50*time.Millisecond)
		second, waitSecond := a.heldCall(t, token, caller, "start_session", args)
		time.Sleep(200 * time.Millisecond)
		require.Equal(t, i+1, opens(), "a retry reuses the command")
		rows, err := a.app.FindRecordsByFilter("mm_device_commands", "kind = 'open'", "-created", 1, 0)
		require.NoError(t, err)
		require.Len(t, omniJSON(t, a.request("GET", operatorCommands, token, nil), 200)["items"], 1, "the device polls it once")
		omniHello(t, a, token, map[string]any{"session_id": uuid.NewString(), "label": "Started session", "open_command_id": rows[0].Id})
		require.Equal(t, 204, a.request("POST", operatorCommands+"/"+rows[0].Id+"/result", token, map[string]any{"ok": true}).Code)
		require.Equal(t, omniToolPayload(t, <-first)["command_id"], omniToolPayload(t, <-second)["command_id"])
		waitFirst()
		waitSecond()
	}
}

func TestOmniV8AcceptsForwardedCaller(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "hello", map[string]any{"session_id": sessionOne, "harness": "pi", "label": "Caller session", "project_id": "mainframe"})
	a.v8(t, token, "search_workspace", map[string]any{"session_id": sessionOne, "query": "nothing"})
	a.v8(t, token, "list_projects", map[string]any{"session_id": sessionOne})
	a.v8(t, token, "read_session", map[string]any{"session_id": sessionOne, "session": sessionOne})
	a.tool(t, token, "list_sessions", map[string]any{"session_id": sessionOne})
	a.v8(t, token, "stop_session", map[string]any{"session_id": sessionOne, "session": sessionOne})
}

func TestOmniV8StatusFromUnscopedHello(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	hello := a.guardedTool(t, token, "hello", map[string]any{"session_id": sessionOne, "harness": "codex", "label": "Unmapped caller", "agent_protocol": "v7"})
	require.NotContains(t, hello["result"].(map[string]any), "isError", hello)
	require.Empty(t, omniToolPayload(t, hello)["session"].(map[string]any)["project_id"])
	payload, _ := a.v8(t, token, "get_status", map[string]any{"session_id": sessionOne})
	require.Equal(t, sessionOne, payload["me"].(map[string]any)["session_id"])
}

func TestOmniHelloOverlapsExcludeUnscopedSessions(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	// Check the no-query guarantee as well as the response; an empty project
	// may be stored as NULL, which can mask the unsafe lookup in a fixture.
	db := a.app.ConcurrentDB().(*dbx.DB)
	original := db.QueryLogFunc
	var overlapQueries atomic.Int32
	db.QueryLogFunc = func(ctx context.Context, elapsed time.Duration, query string, rows *sql.Rows, err error) {
		if strings.Contains(query, "mm_agents") && strings.Contains(query, "project") && strings.Contains(query, "idle") && strings.Contains(query, "hidden") && strings.Contains(query, "ORDER BY") {
			overlapQueries.Add(1)
		}
		if original != nil {
			original(ctx, elapsed, query, rows, err)
		}
	}
	defer func() { db.QueryLogFunc = original }()

	hello := func(id, label, project string) []any {
		t.Helper()
		args := map[string]any{"session_id": id, "harness": "pi", "label": label, "branch": "main", "paths": []string{"same.go"}}
		if project != "" {
			args["project_id"] = project
		}
		return a.tool(t, token, "hello", args)["session"].(map[string]any)["overlaps"].([]any)
	}
	require.Empty(t, hello(sessionOne, "Unscoped first", ""))
	require.Empty(t, hello(sessionTwo, "Unscoped second", ""))
	// The legacy "unscoped" value means no project too (directory contract).
	legacyA, legacyB := "01000000-0000-4000-8000-00000000000a", "01000000-0000-4000-8000-00000000000b"
	require.Empty(t, hello(legacyA, "Legacy unscoped first", "unscoped"))
	require.Empty(t, hello(legacyB, "Legacy unscoped second", "unscoped"))
	require.Zero(t, overlapQueries.Load(), "unscoped hello must not query for overlaps")
	scopedID := "01000000-0000-4000-8000-000000000008"
	require.Empty(t, hello(scopedID, "Scoped first", "mainframe"))
	scopedOther := "01000000-0000-4000-8000-000000000009"
	overlaps := hello(scopedOther, "Scoped second", "mainframe")
	require.Len(t, overlaps, 1)
	require.Positive(t, overlapQueries.Load(), "query probe should observe scoped overlap lookups")
	require.Equal(t, scopedID, overlaps[0].(map[string]any)["session_id"])
	require.Empty(t, hello(sessionOne, "Unscoped first", ""))
}
