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

// v8 calls one tool on the v8 wire (2025-06-18) and returns structuredContent
// and the text block; a tool error fails the test.
func (a *omniTestAPI) v8(t *testing.T, token, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	res := a.rpcV8(t, token, "2025-06-18", "tools/call", map[string]any{"name": name, "arguments": args})
	result := res["result"].(map[string]any)
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	require.NotContains(t, result, "isError", text)
	return result["structuredContent"].(map[string]any), text
}

func (a *omniTestAPI) v8Error(t *testing.T, token, name string, args map[string]any) map[string]any {
	t.Helper()
	res := a.rpcV8(t, token, "2025-06-18", "tools/call", map[string]any{"name": name, "arguments": args})
	result := res["result"].(map[string]any)
	require.Equal(t, true, result["isError"], result)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &payload))
	return payload["error"].(map[string]any)
}

func TestOmniV8Surface(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)

	init := a.rpcV8(t, token, "", "initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"}})["result"].(map[string]any)
	require.Equal(t, "2025-11-25", init["protocolVersion"])
	caps := init["capabilities"].(map[string]any)["omni"].(map[string]any)
	require.EqualValues(t, 6, caps["core"])
	require.Equal(t, true, caps["surface_v8"])
	old := a.rpcV8(t, token, "", "initialize", map[string]any{"protocolVersion": "2024-11-05"})["result"].(map[string]any)
	require.Equal(t, "2025-03-26", old["protocolVersion"], "an unknown revision gets the legacy one")

	list := a.rpcV8(t, token, "2025-06-18", "tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any)
	names := []string{}
	for _, raw := range list {
		tool := raw.(map[string]any)
		names = append(names, tool["name"].(string))
		require.NotEmpty(t, tool["title"])
		require.NotEmpty(t, tool["outputSchema"])
		require.Contains(t, tool["annotations"], "readOnlyHint")
		require.LessOrEqual(t, len(strings.Fields(tool["description"].(string))), 75, tool["name"])
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if tool["name"] == "session_start" {
			require.Contains(t, props, "origin_session_id")
			require.Contains(t, props, "origin_session")
		}
		for arg, schema := range props {
			require.NotEmpty(t, schema.(map[string]any)["description"], "%s.%s", tool["name"], arg)
		}
	}
	require.Equal(t, []string{"status", "inbox", "send", "reply", "delegate", "await", "session_read", "session_start", "session_steer", "session_stop", "handoff", "search", "projects", "task"}, names)
	raw, _ := json.Marshal(list)
	model := []map[string]any{}
	for _, tool := range list {
		m := tool.(map[string]any)
		model = append(model, map[string]any{"name": m["name"], "description": m["description"], "input_schema": m["inputSchema"]})
	}
	modelRaw, _ := json.Marshal(model)
	t.Logf("v8 tools/list: %d tools, %d bytes on the wire, %d bytes model-facing (~%d tokens)", len(list), len(raw), len(modelRaw), len(modelRaw)/4)
	require.Less(t, len(modelRaw), 12000, "model-facing tools/list budget (about 3,000 tokens)")

	runtime := a.rpcV8(t, token, "2025-06-18", "tools/list", map[string]any{}, "X-Megamind-Runtime", "1")["result"].(map[string]any)["tools"].([]any)
	runtimeNames := []string{}
	for _, raw := range runtime[len(list):] {
		runtimeNames = append(runtimeNames, raw.(map[string]any)["name"].(string))
	}
	require.Equal(t, []string{"bye", "hello", "time_report"}, runtimeNames)

	// Stateless revision: discover, per-request _meta, resultType.
	disc := a.rpcV8(t, token, "", "server/discover", map[string]any{})["result"].(map[string]any)
	require.Contains(t, disc["supportedVersions"], "2026-07-28")
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28"}
	stateless := a.rpcV8(t, token, "", "tools/call", map[string]any{"name": "status", "arguments": map[string]any{}, "_meta": meta})["result"].(map[string]any)
	require.Equal(t, "complete", stateless["resultType"])
	require.NotNil(t, stateless["structuredContent"])
	bad := a.rpcV8(t, token, "", "tools/list", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": "1900-01-01"}})
	require.EqualValues(t, -32022, bad["error"].(map[string]any)["code"])

	// Unknown tools stay a JSON-RPC error, now with the nearest names.
	unknown := a.rpcV8(t, token, "2025-06-18", "tools/call", map[string]any{"name": "statuss", "arguments": map[string]any{}})["error"].(map[string]any)
	require.EqualValues(t, -32602, unknown["code"])
	require.Contains(t, unknown["data"].(map[string]any)["candidates"], "status")

	// Field-level errors: v8 wire at top level, legacy wire inside detail.
	f := a.v8Error(t, token, "send", map[string]any{"to": "#omni"})
	require.Equal(t, "invalid_request", f["code"])
	require.Equal(t, "body", f["field"])
	require.NotEmpty(t, f["expected"])
	require.NotEmpty(t, f["hint"])
	f = a.v8Error(t, token, "status", map[string]any{"scope": "me", "projectid": "x"})
	require.Equal(t, "projectid", f["field"])
	require.Equal(t, "Did you mean project_id?", f["hint"])
	legacy := a.toolFailure(t, token, "send", map[string]any{"session_id": sessionOne, "to": "#omni"})
	require.Equal(t, "invalid_request", legacy["code"])
	require.Equal(t, "body", legacy["detail"].(map[string]any)["field"])
	require.NotContains(t, legacy, "field")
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
	miss := a.v8Error(t, owner, "delegate", map[string]any{"to": "Partner workr", "title": "Fix", "body": "Do it"})
	require.Equal(t, "not_found", miss["code"])
	require.Equal(t, "to", miss["field"])
	require.Contains(t, miss["candidates"], "Partner worker")

	// E3: delegate without a session id (implicit caller), the worker replies,
	// await returns the result in one held call.
	out, text := a.v8(t, owner, "delegate", map[string]any{"to": "Partner worker", "title": "Fix login", "body": "Please fix"})
	id := out["id"].(string)
	require.Equal(t, "sent", out["state"])
	require.Contains(t, text, id)
	go func() {
		time.Sleep(300 * time.Millisecond)
		a.tool(t, partner, "reply", map[string]any{"session_id": worker, "id": id, "status": "accepted"})
		a.tool(t, partner, "reply", map[string]any{"session_id": worker, "id": id, "status": "done", "result": "fixed in abc123"})
	}()
	ready, text := a.v8(t, owner, "await", map[string]any{"ids": []any{id}, "timeout_s": 10})
	require.Len(t, ready["ready"], 1, text)
	require.Equal(t, "fixed in abc123", ready["ready"].([]any)[0].(map[string]any)["result"])

	// The implicit caller is not a listed session anywhere.
	who := a.tool(t, owner, "who", map[string]any{})
	sessions := omniPersonByHandle(t, who, "omni-user")["sessions"].([]any)
	require.Len(t, sessions, 1)

	// E1: status me names the working session and the delegation.
	status, text := a.v8(t, owner, "status", map[string]any{})
	require.Len(t, status["sessions"], 1)
	require.Contains(t, text, "Owner main")
	require.Contains(t, text, "fix the login")
	require.Contains(t, text, "fixed in abc123")

	// An ask for me shows up under asks_for_me.
	a.tool(t, partner, "request_create", map[string]any{"from_session": worker, "to": "@omni-user", "title": "Review PR", "body": "Can you review?", "request_id": uuid.NewString()})
	status, text = a.v8(t, owner, "status", map[string]any{})
	require.Contains(t, text, "Review PR")

	// E7: search finds the reply.
	hits, _ := a.v8(t, owner, "search", map[string]any{"query": "abc123"})
	require.NotEmpty(t, hits["hits"])

	// session_read summary of another person's session; steer is refused.
	read, _ := a.v8(t, owner, "session_read", map[string]any{"session": worker[:8]})
	require.Equal(t, "Partner worker", read["session"].(map[string]any)["label"])
	refused := a.v8Error(t, owner, "session_steer", map[string]any{"session": worker[:8], "input": "stop"})
	require.Equal(t, "not_your_session", refused["code"])
	refused = a.v8Error(t, owner, "session_stop", map[string]any{"session": worker})
	require.Equal(t, "not_your_session", refused["code"])

	// E6: handoff to @partner records branch/paths and the receiver sees it.
	h, _ := a.v8(t, owner, "handoff", map[string]any{"to": "@partner", "summary": "Login half done", "branch": "fix/login", "paths": []any{"server/auth.go"}})
	require.NotEmpty(t, h["ask_id"])
	open, err := a.app.FindRecordById("mm_requests", h["ask_id"].(string))
	require.NoError(t, err)
	require.Contains(t, open.GetString("body"), "fix/login")
	require.Contains(t, open.GetString("body"), "server/auth.go")
}

func TestOmniV8DeviceTokenControl(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, device := a.enroll(t)
	desktop := "e3333333-3333-4333-8333-333333333333"
	omniHello(t, a, pi, map[string]any{"session_id": desktop, "harness": "desktop", "label": "Owner desktop", "features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	mine := uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": mine, "label": "Owner pi session"})

	// A device credential acting as its owner opens, steers, reads and stops
	// its own sessions: the same capability as a granted connector.
	started, text := a.v8(t, pi, "session_start", map[string]any{"project_id": "mainframe", "prompt": "run tests", "wait_s": 0})
	require.Equal(t, "queued", started["state"], text)
	command, err := a.app.FindRecordById("mm_device_commands", started["command_id"].(string))
	require.NoError(t, err)
	require.Equal(t, device, command.GetString("device"))
	require.Empty(t, command.GetString("oauth_client_id"))

	steer, _ := a.v8(t, pi, "session_steer", map[string]any{"session": "Owner pi session", "input": "also lint"})
	require.Equal(t, true, steer["delivered"])
	inbox := a.tool(t, pi, "read", map[string]any{"session_id": mine})
	items := inbox["items"].([]any)
	require.NotEmpty(t, items)
	last := items[len(items)-1].(map[string]any)
	require.Equal(t, "also lint", last["body"])
	require.Equal(t, a.user.Id, last["from_owner_id"])

	stop, _ := a.v8(t, pi, "session_stop", map[string]any{"session": mine[:8]})
	require.Equal(t, true, stop["closed"])
	again, _ := a.v8(t, pi, "session_stop", map[string]any{"session": mine})
	require.Equal(t, true, again["already"])

	// Controls queued by a device credential say so.
	alive := uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": alive, "label": "Transcript pi"})
	tr, _ := a.v8(t, pi, "session_read", map[string]any{"session": alive, "view": "transcript", "wait_s": 0})
	require.NotNil(t, tr["pending"])
	controls := a.tool(t, pi, "read", map[string]any{"session_id": alive})["items"].([]any)
	var control map[string]any
	for _, raw := range controls {
		if item := raw.(map[string]any); item["kind"] == "control" {
			control = item
		}
	}
	require.NotNil(t, control)
	require.Equal(t, "device", control["from_via"])

	// Legacy names follow the same rule and keep their legacy codes.
	opened := a.tool(t, pi, "session_open", map[string]any{"harness": "pi", "cwd": "/repo/x"})
	require.NotEmpty(t, opened["command_id"])

	// Another person cannot reach these sessions, and the device opt-out
	// removes session control from this credential.
	_, _, other := omniChatPartner(t, a, "v8-other@example.com", "other", "Other laptop")
	f := a.v8Error(t, other, "session_stop", map[string]any{"session": alive})
	require.Equal(t, "not_your_session", f["code"])
	require.Equal(t, "forbidden", a.toolError(t, other, "session_close", map[string]any{"session_id": alive}))
	// The opt-out is set from a browser login only, by the device's owner.
	require.Equal(t, 401, a.request("PUT", "/api/omni/devices/"+device+"/operator", pi, map[string]any{"enabled": false}).Code)
	otherUser, err := a.app.FindFirstRecordByFilter("users", "email = 'v8-other@example.com'")
	require.NoError(t, err)
	otherBrowser, err := otherUser.NewAuthToken()
	require.NoError(t, err)
	require.Equal(t, 404, a.request("PUT", "/api/omni/devices/"+device+"/operator", otherBrowser, map[string]any{"enabled": false}).Code)
	require.Equal(t, map[string]any{"id": device, "operator": false}, omniJSON(t, a.request("PUT", "/api/omni/devices/"+device+"/operator", a.token, map[string]any{"enabled": false}), 200))
	f = a.v8Error(t, pi, "session_stop", map[string]any{"session": alive})
	require.Equal(t, "forbidden", f["code"])
	require.Contains(t, f["hint"], "turned off")

	// An OAuth connector without a grant is narrowed: scope_missing.
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	f = a.v8Error(t, duet, "session_stop", map[string]any{"session": alive})
	require.Equal(t, "scope_missing", f["code"])
	require.Equal(t, "forbidden", a.toolError(t, duet, "session_close", map[string]any{"session_id": alive}))

	// Audit covers device credentials too.
	audits, err := a.app.FindRecordsByFilter("mm_operator_audit", "actor = {:a} && action = 'session_start'", "", 10, 0, dbx.Params{"a": a.user.Id})
	require.NoError(t, err)
	require.NotEmpty(t, audits)
}

func TestOmniV8BoardAndClaims(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, partner := omniChatPartner(t, a, "claims-partner@example.com", "partner", "Partner laptop")
	sa, sb := uuid.NewString(), uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": sa, "label": "Agent A session", "project_id": "mainframe"})
	omniHello(t, a, partner, map[string]any{"session_id": sb, "label": "Agent B session", "project_id": "mainframe"})

	claimed, text := a.v8(t, owner, "task", map[string]any{"op": "claim", "session_id": sa, "task": "api-change", "areas": []any{"server/"}})
	require.Len(t, claimed["claims"], 1, text)

	// B's exclusive claim inside A's directory is refused with area_claimed
	// naming A, and A is told through its inbox.
	f := a.v8Error(t, partner, "task", map[string]any{"op": "claim", "session_id": sb, "task": "handler", "areas": []any{"server/api.go"}})
	require.Equal(t, "area_claimed", f["code"])
	require.Equal(t, "areas", f["field"])
	require.Contains(t, f["candidates"].([]any)[0], "server/")
	notices := a.tool(t, owner, "read", map[string]any{"session_id": sa})["items"].([]any)
	require.NotEmpty(t, notices)
	require.Contains(t, notices[len(notices)-1].(map[string]any)["body"], "overlap in mainframe")

	// Glob outside the claim is fine; a shared claim beside a shared claim is
	// allowed and both sides hear of it.
	_, _ = a.v8(t, partner, "task", map[string]any{"op": "claim", "session_id": sb, "task": "web", "areas": []any{"web/**/*.ts"}, "mode": "shared"})
	both, _ := a.v8(t, owner, "task", map[string]any{"op": "claim", "session_id": sa, "task": "web2", "areas": []any{"web/src/"}, "mode": "shared"})
	require.Len(t, both["overlaps"], 1)
	notices = a.tool(t, partner, "read", map[string]any{"session_id": sb})["items"].([]any)
	require.NotEmpty(t, notices)

	// Board: hub-written claim entries plus a decision; status project shows
	// board, claims and overlaps.
	_, _ = a.v8(t, owner, "task", map[string]any{"op": "note", "session_id": sa, "kind": "decision", "text": "We use postgres for the queue"})
	status, text := a.v8(t, owner, "status", map[string]any{"scope": "project", "project_id": "mainframe"})
	require.NotEmpty(t, status["board"])
	require.Contains(t, text, "DECISION: We use postgres")
	require.Contains(t, text, "CLAIM")
	require.Contains(t, text, "Overlaps:")
	hits, _ := a.v8(t, partner, "search", map[string]any{"query": "postgres", "in": "board"})
	require.Len(t, hits["hits"], 1)

	// done posts and releases the task's claims; stale claims need takeover.
	done, _ := a.v8(t, owner, "task", map[string]any{"op": "done", "session_id": sa, "task": "api-change", "text": "API change merged"})
	require.EqualValues(t, 1, done["released"])
	_, _ = a.v8(t, partner, "task", map[string]any{"op": "claim", "session_id": sb, "task": "handler", "areas": []any{"server/api.go"}})
	_, err := a.app.DB().NewQuery("UPDATE mm_agents SET last_seen = {:old} WHERE session_id = {:s}").Bind(dbx.Params{"old": time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), "s": sb}).Execute()
	require.NoError(t, err)
	f = a.v8Error(t, owner, "task", map[string]any{"op": "claim", "session_id": sa, "task": "again", "areas": []any{"server/api.go#Handler"}})
	require.Equal(t, "claim_stale", f["code"])
	_, _ = a.v8(t, owner, "task", map[string]any{"op": "claim", "session_id": sa, "task": "again", "areas": []any{"server/api.go#Handler"}, "takeover": true})

	// hello overlaps are prefix aware now.
	hello := omniHello(t, a, owner, map[string]any{"session_id": sa, "label": "Agent A session", "project_id": "mainframe", "paths": []any{"server/"}})
	_ = hello
	peer := omniHello(t, a, partner, map[string]any{"session_id": sb, "label": "Agent B session", "project_id": "mainframe", "paths": []any{"server/api.go"}})
	session := peer["session"].(map[string]any)
	require.Len(t, session["overlaps"], 1)
}

func TestOmniV8SessionStartWorktreeAndOrigin(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	caller, origin := uuid.NewString(), uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "My desktop", "features": []any{"operator_open_project", "operator_open_worktree", "operator_open_origin"}, "mapped_projects": []any{"mainframe"}})
	omniHello(t, a, pi, map[string]any{"session_id": caller, "label": "Caller session"})
	omniHello(t, a, pi, map[string]any{"session_id": origin, "label": "Origin session"})
	_, _, foreignToken := omniChatPartner(t, a, "foreign-origin@example.com", "foreign-origin", "Foreign desktop")
	foreign := uuid.NewString()
	omniHello(t, a, foreignToken, map[string]any{"session_id": foreign, "label": "Foreign origin"})
	err := a.v8Error(t, pi, "session_start", map[string]any{"project_id": "mainframe", "origin_session_id": foreign})
	require.Equal(t, "forbidden", err["code"])
	require.Empty(t, omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"])

	conflict := a.v8Error(t, pi, "session_start", map[string]any{"project_id": "mainframe", "origin_session_id": caller, "origin_session": origin})
	require.Equal(t, "invalid_request", conflict["code"])
	require.Contains(t, conflict["hint"], "same UUID")

	for _, wt := range []any{false, map[string]any{"branch": "fix/../bad"}, map[string]any{"branch": "x.lock/nested"}, map[string]any{"base": "-bad"}, map[string]any{"path": "/tmp"}} {
		res := a.rpcV8(t, pi, "2025-06-18", "tools/call", map[string]any{"name": "session_start", "arguments": map[string]any{"project_id": "mainframe", "worktree": wt}})
		require.Equal(t, true, res["result"].(map[string]any)["isError"], "%v", wt)
	}
	for _, tc := range []struct {
		worktree any
		explicit bool
	}{{map[string]any{"branch": "fix/login", "base": "main"}, true}, {true, false}} {
		args := map[string]any{"project_id": "mainframe", "prompt": "run tests", "worktree": tc.worktree, "session_id": caller, "wait_s": 0}
		want := caller
		if tc.explicit {
			args["origin_session_id"] = origin
			args["origin_session"] = origin
			want = origin
		}
		started, _ := a.v8(t, pi, "session_start", args)
		id := started["command_id"].(string)
		queued := omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"].([]any)
		require.Len(t, queued, 1)
		item := queued[0].(map[string]any)
		require.Equal(t, id, item["id"])
		require.Equal(t, map[string]any{"harness": "pi", "project_id": "mainframe", "prompt": "run tests", "worktree": tc.worktree, "origin_session_id": want}, item["args"])
		launched := uuid.NewString()
		hello := omniHello(t, a, pi, map[string]any{"session_id": launched, "label": "Launched session", "open_command_id": id})
		require.Equal(t, want, hello["session"].(map[string]any)["origin_session_id"])
		// A heartbeat need not keep sending the binding to retain the origin.
		hello = omniHello(t, a, pi, map[string]any{"session_id": launched, "label": "Launched session"})
		require.Equal(t, want, hello["session"].(map[string]any)["origin_session_id"])
		status, _ := a.v8(t, pi, "status", map[string]any{"scope": "me"})
		var found map[string]any
		for _, session := range status["sessions"].([]any) {
			if item := session.(map[string]any); item["ref"] == launched[:8] {
				found = item
			}
		}
		require.Equal(t, want, found["origin_session_id"])
		read, _ := a.v8(t, pi, "session_read", map[string]any{"session": launched})
		require.Equal(t, want, read["session"].(map[string]any)["origin_session_id"])
		await, _ := a.v8(t, pi, "await", map[string]any{"ids": []string{id}, "session_id": want, "timeout_s": 0})
		ready := await["ready"].([]any)[0].(map[string]any)
		require.Equal(t, launched, ready["session_id"])
		require.Equal(t, want, ready["session_item"].(map[string]any)["origin_session_id"])
	}
}

func TestOmniV8StatusCallerSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	personal, _ := a.enrollLabeled(t, "Gabriel personal")
	other, _ := a.enrollLabeled(t, "Gabriel other device")
	me := func(token string, args map[string]any) map[string]any {
		t.Helper()
		status, _ := a.v8(t, token, "status", args)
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
	require.Equal(t, "forbidden", a.v8Error(t, other, "status", map[string]any{"session_id": sessionOne})["code"])

	// An existing implicit session is also a binding; status itself doesn't create one.
	a.v8(t, other, "inbox", nil)
	implicit := me(other, nil)
	id, ok := implicit["session_id"].(string)
	require.True(t, ok)
	require.Len(t, id, 36)
	require.Equal(t, id[:8], implicit["session"])
}

func TestOmniV8SteerBusySessionFromOwnedPane(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hidden bool
	}{{"visible", false}, {"hidden", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
			t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
			a := newOmniTestAPI(t)
			sender, _ := a.enrollLabeled(t, "Gabriel device A")
			receiver, _ := a.enrollLabeled(t, "Gabriel device B")
			source := map[string]any{"session_id": sessionOne, "label": "Gabriel pane A", "agent_protocol": "v7"}
			if tc.hidden {
				source["hidden"] = true
			}
			omniHello(t, a, sender, source)
			omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Gabriel busy B", "agent_protocol": "v7", "idle": false})

			mode := "queue"
			if tc.hidden {
				mode = "interrupt"
			}
			args := map[string]any{"session_id": sessionOne, "session": sessionTwo, "input": "also lint", "mode": mode}
			require.Equal(t, "forbidden", a.v8Error(t, receiver, "session_steer", args)["code"])
			steer, _ := a.v8(t, sender, "session_steer", args)
			require.Equal(t, true, steer["delivered"])
			require.Equal(t, "working", steer["state"])
			id := steer["id"].(string)
			wait := map[string]any{"ids": []string{id}, "timeout_s": 0}
			pending, _ := a.v8(t, sender, "await", wait)
			require.Equal(t, []any{id}, pending["pending"])
			require.Equal(t, []any{map[string]any{"id": id, "kind": "steer", "state": "delivered"}}, pending["pending_steers"])
			require.Equal(t, "not_found", a.v8Error(t, receiver, "await", wait)["code"])
			page := a.tool(t, receiver, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
			items := page["items"].([]any)
			require.Len(t, items, 1)
			item := items[0].(map[string]any)
			require.Equal(t, steer["id"], item["id"])
			require.Equal(t, "also lint", item["body"])
			require.Equal(t, map[string]any{"mode": mode}, item["steer"])
			pending, _ = a.v8(t, sender, "await", wait)
			require.Equal(t, []any{id}, pending["pending"], "reading a receipt page is not an ack")
			a.tool(t, receiver, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": page["cursor"]})
			ready, text := a.v8(t, sender, "await", wait)
			require.Empty(t, ready["pending"])
			require.Equal(t, []any{map[string]any{"id": id, "kind": "steer", "state": "read"}}, ready["ready"])
			require.Equal(t, "READY "+id+" steer [read]", text)
			require.Equal(t, a.user.Id, item["from_owner_id"])
			require.Equal(t, "device", item["from_via"])
			require.Equal(t, true, item["from_self"])
			if tc.hidden {
				raw, err := json.Marshal(item)
				require.NoError(t, err)
				require.NotContains(t, string(raw), sessionOne)
			} else {
				require.Equal(t, sessionOne, item["from"].(map[string]any)["session_id"])
			}
		})
	}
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

func TestOmniV8SessionStartWaitsForChildOfHiddenCaller(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	caller, child := uuid.NewString(), uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "My desktop", "features": []any{"operator_open_project", "operator_open_worktree", "operator_open_origin"}, "mapped_projects": []any{"mainframe"}})
	require.Contains(t, omniHello(t, a, pi, map[string]any{"session_id": caller, "label": "Personal pane", "agent_protocol": "v7", "hidden": true})["features"], "hidden_sessions")

	// The runtime supplies session_id alongside the model-visible tool args.
	params := map[string]any{"name": "session_start", "arguments": map[string]any{
		"project_id": "mainframe", "prompt": "run tests", "worktree": true, "session_id": caller,
	}}
	rec, done := a.startHeldV8(t, pi, params)

	var command map[string]any
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && command == nil; {
		items := omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"].([]any)
		if len(items) > 0 {
			command = items[0].(map[string]any)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	require.NotNil(t, command, "waiting call must make the command available to mm")
	id := command["id"].(string)
	require.Equal(t, caller, command["args"].(map[string]any)["origin_session_id"])
	// mm reports the launch, but the held call still needs the child's hello.
	require.Equal(t, 204, a.request("POST", operatorCommands+"/"+id+"/result", pi, map[string]any{"ok": true}).Code)
	select {
	case <-done:
		t.Fatal("session_start returned before child hello")
	default:
	}
	omniHello(t, a, pi, map[string]any{"session_id": child, "label": "Started session", "agent_protocol": "v7", "open_command_id": id})
	<-done
	result := omniJSON(t, rec, 200)["result"].(map[string]any)
	require.NotContains(t, result, "isError", result)
	payload := result["structuredContent"].(map[string]any)
	require.Equal(t, id, payload["command_id"])
	require.Equal(t, "started", payload["state"])
	require.Subset(t, payload["session"], map[string]any{"session_id": child, "origin_session_id": caller})
	require.Contains(t, result["content"].([]any)[0].(map[string]any)["text"], "session: "+child)
	_, text := a.v8(t, pi, "await", map[string]any{"ids": []string{id}, "timeout_s": 0})
	require.Equal(t, "READY "+id+" open [done] session "+child+" origin "+caller, text)
}

func TestOmniV8SessionStartLegacyDesktop(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	caller := uuid.NewString()
	omniHello(t, a, pi, map[string]any{"session_id": caller, "label": "Caller session"})
	omniHello(t, a, pi, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Old desktop", "features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	f := a.v8Error(t, pi, "session_start", map[string]any{"project_id": "mainframe", "worktree": true})
	require.Equal(t, "unsupported_feature", f["code"])
	require.Contains(t, f["hint"], "Update mm")
	require.Empty(t, omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"])

	// The v0.6.15 alias is accepted, but the frozen App must get no new keys.
	started, _ := a.v8(t, pi, "session_start", map[string]any{"project_id": "mainframe", "origin_session": caller, "prompt": "run tests", "wait_s": 0})
	id := started["command_id"].(string)
	items := omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"].([]any)
	require.Len(t, items, 1)
	require.Equal(t, id, items[0].(map[string]any)["id"])
	require.Equal(t, map[string]any{"project_id": "mainframe", "prompt": "run tests", "harness": "pi"}, items[0].(map[string]any)["args"])
	child := omniHello(t, a, pi, map[string]any{"session_id": uuid.NewString(), "label": "Started session", "open_command_id": id})
	require.Equal(t, caller, child["session"].(map[string]any)["origin_session_id"])
}

func TestOmniV8AwaitInboxIgnoresBacklog(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	source, target := uuid.NewString(), uuid.NewString()
	omniHello(t, a, token, map[string]any{"session_id": source, "label": "Sender pane"})
	omniHello(t, a, token, map[string]any{"session_id": target, "label": "Waiting pane"})
	since := time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
	a.v8(t, token, "send", map[string]any{"session_id": source, "to": target, "body": "Already waiting"})

	start := time.Now()
	out, text := a.v8(t, token, "await", map[string]any{"session_id": target, "inbox": true, "timeout_s": 1})
	require.GreaterOrEqual(t, time.Since(start), time.Second, "the backlog must not wake await")
	require.EqualValues(t, 1, out["inbox"])
	require.Equal(t, false, out["inbox_new"])
	require.Equal(t, "inbox: 1 unread", text)

	out, text = a.v8(t, token, "await", map[string]any{"session_id": target, "inbox": true, "since": since, "timeout_s": 0})
	require.EqualValues(t, 1, out["inbox"])
	require.Equal(t, true, out["inbox_new"])
	require.Equal(t, "inbox: 1 unread (new items)", text)

	rec, done := a.startHeldV8(t, token, map[string]any{"name": "await", "arguments": map[string]any{
		"session_id": target, "inbox": true, "timeout_s": 4,
	}})
	select {
	case <-done:
		t.Fatal("await returned before new inbox activity")
	case <-time.After(200 * time.Millisecond):
	}
	a.v8(t, token, "delegate", map[string]any{"session_id": source, "to": target, "title": "New ask", "body": "Please read"})
	<-done
	result := omniJSON(t, rec, 200)["result"].(map[string]any)
	require.NotContains(t, result, "isError")
	out = result["structuredContent"].(map[string]any)
	require.Equal(t, true, out["inbox_new"], "a new ask must wake await even though it is not counted as a message")
	require.EqualValues(t, 1, out["inbox"])

}

func TestOmniV8StatusNamesCompany(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	t.Setenv("MEGAMIND_NAME", "ARCA")
	for _, scope := range []string{"me", "company"} {
		out, text := a.v8(t, token, "status", map[string]any{"scope": scope})
		require.Equal(t, "ARCA", out["company"])
		require.True(t, strings.HasPrefix(text, "Company: ARCA"), text)
	}
}

func TestOmniV8AwaitFailsControlsWhenSessionCloses(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	for _, how := range []string{"bye", "bye with close queued", "stop", "stale presence"} {
		t.Run(how, func(t *testing.T) {
			session := uuid.NewString()
			omniHello(t, a, token, map[string]any{"session_id": session, "label": "Control target", "harness": "pi"})
			transcript := a.tool(t, token, "session_transcript", map[string]any{"session_id": session})["command_id"].(string)
			await := func(id string) (map[string]any, string) {
				return a.v8(t, token, "await", map[string]any{"ids": []string{id}, "timeout_s": 0})
			}
			pending, _ := await(transcript)
			require.Equal(t, []any{transcript}, pending["pending"])
			ids := []string{transcript}
			var closeID string
			if how == "stop" || how == "bye with close queued" {
				stop, _ := a.v8(t, token, "session_stop", map[string]any{"session": session})
				closeID = stop["command_id"].(string)
				ids = append(ids, closeID)
				pending, _ := await(closeID)
				require.Equal(t, []any{closeID}, pending["pending"], "the close command must not fail itself when queued")
			}

			switch how {
			case "bye", "bye with close queued":
				a.tool(t, token, "bye", map[string]any{"session_id": session, "summary": "The session exited"})
				// A later hello must not revive a command from before the bye.
				omniHello(t, a, token, map[string]any{"session_id": session, "label": "Control target", "harness": "pi"})
			case "stop":
				ready, _ := await(transcript)
				require.Empty(t, ready["pending"], "session_stop has already closed presence")
				a.tool(t, token, "command_result", map[string]any{"session_id": session, "command_id": closeID, "ok": true})
			case "stale presence":
				_, err := a.app.DB().Update("mm_agents", dbx.Params{"last_seen": "2000-01-01 00:00:00.000Z"}, dbx.HashExp{"session_id": session}).Execute()
				require.NoError(t, err)
			}
			ready, text := await(transcript)
			require.Empty(t, ready["pending"])
			require.Contains(t, text, "READY "+transcript+" transcript [failed]")
			require.Contains(t, text, "error: session_closed")
			for _, id := range ids {
				status := a.tool(t, token, "operator_command_status", map[string]any{"command_id": id})
				if id == closeID && how == "stop" {
					require.Equal(t, "done", status["status"])
					continue
				}
				if id == closeID {
					// The session ended: that is what the close asked for.
					require.Equal(t, "done", status["status"])
					require.Equal(t, map[string]any{"ok": true, "closed": true}, status["result"])
					continue
				}
				require.Equal(t, "failed", status["status"])
				require.Equal(t, map[string]any{"ok": false, "error_code": "session_closed"}, status["result"])
			}
		})
	}
}

func TestOmniV8StartRetryReusesCommand(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Retry desktop", "features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	for _, explicit := range []bool{false, true} {
		args := map[string]any{"project_id": "mainframe", "prompt": "Retry test", "wait_s": 0}
		if explicit {
			args["request_id"] = uuid.NewString()
		}
		first, _ := a.v8(t, token, "session_start", args)
		args["wait_s"] = 1 // waiting is not part of the launch identity
		second, _ := a.v8(t, token, "session_start", args)
		require.Equal(t, first["command_id"], second["command_id"])
	}
}

func TestOmniV8HeldCallsOverDeviceCapReturnPending(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	session := uuid.NewString()
	omniHello(t, a, token, map[string]any{"session_id": session, "label": "Waiting pane"})
	id := a.tool(t, token, "session_transcript", map[string]any{"session_id": session})["command_id"].(string)
	args := map[string]any{"ids": []string{id}, "timeout_s": 3}
	for range 4 {
		a.startHeldV8(t, token, map[string]any{"name": "await", "arguments": args})
	}
	time.Sleep(200 * time.Millisecond)
	for range 2 {
		start := time.Now()
		out, text := a.v8(t, token, "await", args)
		require.Less(t, time.Since(start), time.Second)
		require.Equal(t, []any{id}, out["pending"])
		require.NotEmpty(t, out["hint"])
		require.Contains(t, text, "hint:")
	}
}

func TestOmniV8AcceptsForwardedCaller(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "hello", map[string]any{"session_id": sessionOne, "harness": "pi", "label": "Caller session", "project_id": "mainframe"})
	a.v8(t, token, "search", map[string]any{"session_id": sessionOne, "query": "nothing"})
	a.v8(t, token, "projects", map[string]any{"session_id": sessionOne})
	a.v8(t, token, "session_read", map[string]any{"session_id": sessionOne, "session": sessionOne})
	a.tool(t, token, "who", map[string]any{"session_id": sessionOne})
	a.v8(t, token, "session_stop", map[string]any{"session_id": sessionOne, "session": sessionOne})
}

func TestOmniV8StatusFromUnscopedHello(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	hello := a.guardedTool(t, token, "hello", map[string]any{"session_id": sessionOne, "harness": "codex", "label": "Unmapped caller", "agent_protocol": "v7"})
	require.NotContains(t, hello["result"].(map[string]any), "isError", hello)
	require.Empty(t, omniToolPayload(t, hello)["session"].(map[string]any)["project_id"])
	payload, _ := a.v8(t, token, "status", map[string]any{"session_id": sessionOne})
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
