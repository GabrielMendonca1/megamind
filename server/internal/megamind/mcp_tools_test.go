//go:build testing

package megamind_test

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// The hub's catalog copy is the contract's (contract/sync.sh).
func TestMCPCatalogMatchesContract(t *testing.T) {
	contract, err := os.ReadFile("../../../contract/mcp-tools.json")
	require.NoError(t, err)
	copy, err := os.ReadFile("mcp_catalog.json")
	require.NoError(t, err)
	require.Equal(t, string(contract), string(copy), "run contract/sync.sh")
}

// hubCall posts one MCP request the way a model's client does (no full
// format) with an optional query and _meta.
func (a *omniTestAPI) hubCall(t *testing.T, token, query, method string, params any) map[string]any {
	t.Helper()
	return omniJSON(t, a.request("POST", "/api/omni/mcp"+query, token, omniRPCBody(method, params), "MCP-Protocol-Version", "2025-06-18"), 200)
}

func hubText(t *testing.T, res map[string]any) (string, bool) {
	t.Helper()
	result := res["result"].(map[string]any)
	isError, _ := result["isError"].(bool)
	return result["content"].([]any)[0].(map[string]any)["text"].(string), isError
}

// rows counts the records a tool call could write.
func (a *omniTestAPI) rows(t *testing.T) int {
	t.Helper()
	n := 0
	for _, c := range []string{"items", "mm_device_commands", "mm_operator_audit", "mm_agents"} {
		var count int
		require.NoError(t, a.app.DB().NewQuery("SELECT count(*) FROM "+c).Row(&count))
		n += count
	}
	return n
}

func TestMCPToolMatrix(t *testing.T) {
	type mode struct {
		name, query string
		readonly    bool
		spaces      bool
	}
	modes := []mode{
		{name: "default"},
		{name: "readonly role", readonly: true},
		{name: "spaces on", spaces: true},
		{name: "read_only=true", query: "?read_only=true"},
		{name: "toolsets=board,sessions", query: "?toolsets=board,sessions"},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			if m.spaces {
				t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
			}
			omniProjectsFile(t, omniProjectsSample)
			a := newOmniTestAPI(t)
			owner, _ := a.enroll(t)
			me, other := uuid.NewString(), uuid.NewString()
			desktop := uuid.NewString()
			omniHello(t, a, owner, map[string]any{"session_id": desktop, "harness": "desktop", "label": "Owner desktop", "features": []any{"operator_open_project", "teams_v1", "workers_v1"}, "mapped_projects": []any{"mainframe"}})
			omniHello(t, a, owner, map[string]any{"session_id": me, "label": "Matrix caller"})
			omniHello(t, a, owner, map[string]any{"session_id": other, "label": "Matrix helper"})
			space := ""
			if m.spaces {
				projects, err := a.app.FindCollectionByNameOrId("mm_projects")
				require.NoError(t, err)
				if _, err := a.app.FindFirstRecordByFilter("mm_projects", "key = 'mainframe'"); err != nil {
					p := core.NewRecord(projects)
					p.Set("key", "mainframe")
					p.Set("title", "mainframe")
					require.NoError(t, a.app.Save(p))
				}
				space = omniJSON(t, a.request("POST", "/api/omni/person/spaces", owner, map[string]any{"project": "mainframe", "name": "Matrix", "branch": "main"}), 200)["id"].(string)
				omniHello(t, a, owner, map[string]any{"session_id": me, "label": "Matrix caller", "space_id": space, "branch": "main"})
			}
			// A request from the helper to the caller, to answer in one call.
			ask := a.tool(t, owner, "delegate_task", map[string]any{"session_id": other, "to": me, "title": "Sum", "body": "2+2"})
			workers := map[string]any{"project": "mainframe", "goal": "Find it", "workers": []any{map[string]any{"title": "Look", "brief": "Look", "access": "read", "model": "openai/worker"}}}
			work := map[string]any{}
			for k, v := range workers {
				work[k] = v
			}
			work["session_id"] = me
			task := a.tool(t, owner, "start_workers", work)["task"]
			caller, token := me, owner
			if m.readonly {
				user, _, credential := omniChatPartner(t, a, "reader@example.com", "reader", "Reader laptop")
				user.Set("role", "readonly")
				require.NoError(t, a.app.Save(user))
				token, caller = credential, ""
			}
			meta := map[string]any{}
			if caller != "" {
				meta["megamind/session_id"] = caller
			}

			init := a.hubCall(t, token, m.query, "initialize", map[string]any{"protocolVersion": "2025-06-18"})["result"].(map[string]any)
			instructions := init["instructions"].(string)
			list := a.hubCall(t, token, m.query, "tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any)
			names := []string{}
			raw, _ := json.Marshal(list)
			require.LessOrEqual(t, len(list), 25)
			require.LessOrEqual(t, len(raw)/4, 6000, "tools/list tokens (bytes/4)")
			for _, item := range list {
				tool := item.(map[string]any)
				name := tool["name"].(string)
				names = append(names, name)
				require.Less(t, len(tool["description"].(string)), 250, name)
				annotations := tool["annotations"].(map[string]any)
				for _, k := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
					require.IsType(t, true, annotations[k], name+" "+k)
				}
				schema := tool["inputSchema"].(map[string]any)
				require.Equal(t, false, schema["additionalProperties"], name)
				require.Nil(t, schema["anyOf"], name)
				for prop := range schema["properties"].(map[string]any) {
					require.NotContains(t, []string{"session_id", "company", "where"}, prop, name)
				}
			}
			for _, word := range strings.FieldsFunc(instructions, func(r rune) bool { return r == ' ' || r == '.' || r == ';' || r == ',' }) {
				if strings.Contains(word, "_") && megamind.OmniCatalogTool(word) {
					require.Contains(t, names, word, "instructions name a hidden tool: %q", instructions)
				}
			}
			require.Less(t, len(instructions), 600)
			switch {
			case m.readonly || m.query == "?read_only=true":
				require.Equal(t, []string{"get_status", "list_sessions", "read_session", "read_inbox", "wait_for", "search_workspace", "list_projects", "read_board", "read_workers"}, names)
			case m.query == "?toolsets=board,sessions":
				require.Equal(t, []string{"list_sessions", "read_session", "read_board", "start_session", "steer_session", "stop_session", "claim_area", "release_area", "post_note"}, names)
			default:
				require.Contains(t, names, "stop_session")
				require.Equal(t, m.spaces, slices.Contains(names, "list_spaces"), names)
			}

			// Unknown and wrongly typed arguments fail naming the key, and
			// nothing is written.
			before := a.rows(t)
			for _, name := range names {
				for _, args := range []map[string]any{{"bogus_key": 1}, {"session_id": me}} {
					text, isError := hubText(t, a.hubCall(t, token, m.query, "tools/call", map[string]any{"name": name, "arguments": args, "_meta": meta}))
					require.True(t, isError, name)
					for key := range args {
						require.Contains(t, text, `"field":"`+key+`"`, name)
					}
				}
			}
			require.Equal(t, before, a.rows(t), "invalid calls wrote records")

			cases := map[string]map[string]any{
				"get_status":       {"scope": "project", "project": "mainframe"},
				"list_sessions":    {},
				"read_session":     {"session": other},
				"read_inbox":       {},
				"wait_for":         {"ids": []any{ask["id"]}, "timeout_s": 0},
				"search_workspace": {"query": "Matrix"},
				"list_projects":    {},
				"read_board":       {"project": "mainframe"},
				"send_message":     {"to": other, "body": "hello"},
				"reply_request":    {"id": ask["id"], "status": "done", "result": "4"},
				"delegate_task":    {"to": other, "title": "Check", "body": "Please"},
				"start_session":    {"project": "mainframe", "prompt": "run tests"},
				"steer_session":    {"session": other, "input": "go on"},
				"claim_area":       {"task": "login", "areas": []any{"server/"}, "project": "mainframe"},
				"release_area":     {"task": "login", "project": "mainframe"},
				"post_note":        {"kind": "note", "text": "noted", "project": "mainframe"},
				"read_workers":     {"task": task},
				"start_workers":    workers,
				"correct_workers":  {"task": task, "text": "In cents"},
				"end_workers":      {"task": task, "status": "cancelled"},
				"freeze_project":   {"project": "mainframe", "on": true, "reason": "Closing"},
				"list_spaces":      {},
				"read_space":       {"space": space},
				"set_space_work":   {"goal": "ship", "tasks": []any{map[string]any{"title": "tests", "state": "working"}}},
				"stop_session":     {"session": other},
			}
			// A readonly member has no session of its own: an id of a
			// colleague's delegation is not theirs to wait on.
			allowed := map[string]string{}
			if m.readonly {
				allowed["wait_for"] = "not_found"
			}
			order := slices.Clone(names)
			slices.SortStableFunc(order, func(a, b string) int {
				return map[bool]int{true: 1}[a == "stop_session"] - map[bool]int{true: 1}[b == "stop_session"]
			})
			for _, name := range order {
				args, ok := cases[name]
				require.True(t, ok, "tools/list advertises %s, which no test case covers", name)
				text, isError := hubText(t, a.hubCall(t, token, m.query, "tools/call", map[string]any{"name": name, "arguments": args, "_meta": meta}))
				if isError {
					var e struct{ Error struct{ Code string } }
					require.NoError(t, json.Unmarshal([]byte(text), &e))
					require.Equal(t, allowed[name], e.Error.Code, "%s is listed but failed: %s", name, text)
					continue
				}
				require.LessOrEqual(t, len(text), 16200, name)
				require.NotContains(t, text, ":null", name)
				require.NotContains(t, text, `:""`, name)
				require.NotContains(t, text, "collectionId", name)
			}
		})
	}
}

// Answers to a model are capped with a note; a whole payload is for runtimes.
func TestMCPAnswerCapAndFullFormat(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	me := uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": me, "label": "Cap caller"})
	for i := range 60 {
		a.tool(t, owner, "post_note", map[string]any{"session_id": me, "kind": "note", "text": strings.Repeat("long note ", 300) + time.Now().String(), "task": "t" + string(rune('a'+i%26))})
	}
	text, isError := hubText(t, a.hubCall(t, owner, "", "tools/call", map[string]any{"name": "read_board", "arguments": map[string]any{"project": "mainframe"}, "_meta": map[string]any{"megamind/session_id": me}}))
	require.False(t, isError, text)
	require.LessOrEqual(t, len(text), 16200)
	require.True(t, strings.Contains(text, `"truncated":"showing`) || strings.Contains(text, "…[+"), "no cut marker")
	full := a.tool(t, owner, "read_board", map[string]any{"session_id": me, "project": "mainframe"})
	b, _ := json.Marshal(full)
	require.Greater(t, len(b), 16000, "the full format is not capped")
}

// An old name is served by the alias table, never listed, and counted in
// /api/health.
// The ONE test of the alias table (omniMCPAliases): an older mm (0.5.0) or
// client calls the old names, with the session in the arguments; each call
// lands on the current tool, is counted per old name in /api/health, and is
// never listed. The flows an old mm runs: read with an empty cursor then
// acknowledge that cursor, send (to_session), request_create, reply.
func TestMCPAliasesAreCounted(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	me, other := uuid.NewString(), uuid.NewString()
	a.tool(t, owner, "register_agent", map[string]any{"session_id": me, "label": "Alias caller", "harness": "pi"})
	omniHello(t, a, owner, map[string]any{"session_id": other, "label": "Alias peer"})
	who := a.tool(t, owner, "who", map[string]any{"session_id": me})
	require.NotNil(t, who["people"])
	sent := a.tool(t, owner, "send", map[string]any{"session_id": other, "to": "@omni-user", "to_session": me, "body": "old send", "request_id": uuid.NewString()})
	require.Equal(t, me, sent["delivery"].(map[string]any)["session_id"])
	page := a.tool(t, owner, "read", map[string]any{"session_id": me, "cursor": ""})
	require.Len(t, page["items"], 1)
	require.Len(t, a.tool(t, owner, "read", map[string]any{"session_id": me, "cursor": ""})["items"], 1, "an old read never consumes")
	a.tool(t, owner, "acknowledge", map[string]any{"session_id": me, "cursor": page["cursor"]})
	require.Empty(t, a.tool(t, owner, "read", map[string]any{"session_id": me, "cursor": ""})["items"])
	created := a.tool(t, owner, "request_create", map[string]any{"from_session": other, "to": me, "title": "Old ask", "body": "Please", "request_id": uuid.NewString()})
	answered := a.tool(t, owner, "reply", map[string]any{"session_id": me, "id": created["id"], "status": "done", "result": "ok"})
	require.Equal(t, "done", answered["status"])
	// The old desktop ingress (human:true) is gone (its flag was off on every
	// hub); a draft is still scanned whole.
	t.Setenv("MEGAMIND_SECRET_VALUES", "synthetic-draft-secret")
	desktop := uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": desktop, "label": "Actual desktop", "harness": "desktop"})
	omniChatPartner(t, a, "draft-review@example.com", "draft-review", "Recipient laptop")
	human := map[string]any{"session_id": me, "to": "@draft-review", "project_id": "mainframe", "body": "Review fixture", "request_id": uuid.NewString(), "human": true, "hold_when_offline": true}
	require.Equal(t, "invalid_request", a.toolError(t, owner, "send", human))
	human["session_id"], human["ask"] = desktop, map[string]any{"title": "synthetic-draft-secret"}
	require.Equal(t, "secret_detected", a.toolError(t, owner, "send", human))
	unknown := a.hubCall(t, owner, "", "tools/call", map[string]any{"name": "local_send", "arguments": map[string]any{}})
	require.Equal(t, "unknown_tool", unknown["error"].(map[string]any)["data"].(map[string]any)["code"])
	names := omniJSON(t, a.request("GET", "/api/omni/health", "", nil), 200)["mcp_aliases"].(map[string]any)["names"].(map[string]any)
	for name, hits := range map[string]float64{"who": 1, "send": 3, "read": 3, "acknowledge": 1, "request_create": 1, "reply": 1, "register_agent": 1, "status": 0} {
		require.Equal(t, hits, names[name].(map[string]any)["hits"], name)
	}
	list := a.hubCall(t, owner, "", "tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any)
	for _, item := range list {
		_, isAlias := names[item.(map[string]any)["name"].(string)]
		require.False(t, isAlias, item.(map[string]any)["name"])
	}
}

// Every old name still answers, with the arguments an old client sent. The keys
// are what such a client reads.
func TestMCPEveryOldName(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	me, peer, spare, desktop := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for id, label := range map[string]string{me: "Old caller", peer: "Old peer session", spare: "Old spare session"} {
		omniHello(t, a, owner, map[string]any{"session_id": id, "label": label, "project_id": "mainframe"})
	}
	omniHello(t, a, owner, map[string]any{"session_id": desktop, "label": "Old desktop", "harness": "desktop", "features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	ask := func() any {
		return a.tool(t, owner, "delegate", map[string]any{"session_id": peer, "to": me, "title": "Old task", "body": uuid.NewString(), "ttl_hours": 2})["id"]
	}
	begun := a.tool(t, owner, "session_start", map[string]any{"session_id": me, "project_id": "mainframe", "prompt": "go", "wait_s": 0})
	ask()
	page := a.tool(t, owner, "inbox", map[string]any{"session_id": me, "limit": 5})
	calls := map[string]struct {
		args map[string]any
		keys []string // of the answer, or the code of the refusal
	}{
		"status": {map[string]any{"scope": "project", "project_id": "mainframe"}, []string{"project", "people", "board", "claims"}}, "requests_list": {nil, []string{"me", "sessions", "inbox", "delegations"}},
		"inbox": {map[string]any{"limit": 5}, []string{"items", "cursor"}}, "read": {map[string]any{"with": "#omni", "limit": 5, "since": "2020-01-01T00:00:00Z"}, []string{"items"}}, "chat_read": {map[string]any{"channel": "omni", "limit": 5}, []string{"items"}},
		"acknowledge": {map[string]any{"cursor": page["cursor"]}, []string{"items", "acknowledged", "intake"}}, "await": {map[string]any{"ids": []any{ask()}, "timeout_s": 0}, []string{"ready", "pending"}},
		"send": {map[string]any{"to": peer, "body": "Old question", "ask": map[string]any{"title": "Old", "ttl_hours": 3}}, []string{"id", "to", "woke", "held", "delivery"}}, "chat_post": {map[string]any{"to": "omni", "body": "Old post"}, []string{"id", "to", "woke"}},
		"reply": {map[string]any{"id": ask(), "status": "done", "result": "ok"}, []string{"status", "handoff_id"}}, "request_update": {map[string]any{"id": ask(), "status": "accepted"}, []string{"status", "handled_by_session"}},
		"delegate": {map[string]any{"to": peer, "title": "Old", "body": "Do it", "wait_s": 0}, []string{"id", "state", "to", "title"}}, "request_create": {map[string]any{"from_session": me, "to": peer, "title": "Old", "body": "Do it too"}, []string{"id", "state", "to", "title"}},
		"operator_command_status": {map[string]any{"command_id": begun["command_id"]}, []string{"ready", "pending"}}, "session_start": {map[string]any{"project_id": "mainframe", "title": "Old", "wait_s": 0, "worktree": false}, []string{"command_id", "await_id", "state"}},
		"session_open": {map[string]any{"project_id": "mainframe", "device": "aaaaaaaaaaaaaaa"}, []string{"no_desktop_online"}}, "session_read": {map[string]any{"session": peer, "view": "history", "limit": 2}, []string{"session", "items", "next_cursor"}},
		"session_transcript": {map[string]any{"session_id": desktop}, []string{"harness_unsupported"}}, "session_steer": {map[string]any{"session": peer, "input": "Go on"}, []string{"delivered", "id", "session", "state"}},
		"session_stop": {map[string]any{"session": peer, "summary": "Old end"}, []string{"closed", "command_id", "session"}}, "session_close": {map[string]any{"session_id": spare}, []string{"closed", "command_id", "session"}},
		"search": {map[string]any{"query": "Old", "limit": 2, "project_id": "mainframe"}, []string{"hits", "more"}}, "projects": {map[string]any{"project_id": "mainframe"}, []string{"project"}}, "projects_list": {nil, []string{"items"}}, "priorities_list": {nil, []string{"items"}},
		"who": {map[string]any{"project_id": "mainframe"}, []string{"people", "maintainers"}}, "list_agents": {nil, []string{"people"}}, "chat_members": {nil, []string{"people"}}, "board": {map[string]any{"project_id": "mainframe", "limit": 2}, []string{"board", "claims", "open", "taken"}},
		"task": {map[string]any{"op": "claim", "task": "old", "areas": []any{"old/"}, "project_id": "mainframe", "repo_key": "github.com/a/b"}, []string{"claims", "overlaps"}}, "spaces": {nil, []string{"items"}},
		"space_read": {map[string]any{"space_id": "aaaaaaaaaaaaaaa"}, []string{"not_found"}}, "space_work_list": {map[string]any{"space_id": "aaaaaaaaaaaaaaa"}, []string{"not_found"}}, "space_work": {map[string]any{"goal": "Only a goal"}, []string{"space_required"}},
		"register_agent": {map[string]any{"label": "Old caller", "harness": "pi"}, []string{"session", "you", "features"}},
	}
	names := omniJSON(t, a.request("GET", "/api/omni/health", "", nil), 200)["mcp_aliases"].(map[string]any)["names"].(map[string]any)
	for name := range names {
		require.Contains(t, calls, name)
	}
	for _, name := range slices.Sorted(maps.Keys(calls)) {
		c := calls[name]
		args := maps.Clone(c.args)
		if args == nil {
			args = map[string]any{}
		}
		if args["session_id"] == nil && args["from_session"] == nil {
			args["session_id"] = me
		}
		out := omniToolPayload(t, omniJSON(t, a.mcpCall(owner, name, args), 200))
		if f, refused := out["error"].(map[string]any); refused {
			require.Equal(t, c.keys, []string{f["code"].(string)}, "%s: %v", name, f)
			continue
		}
		for _, key := range c.keys {
			require.Contains(t, out, key, name)
		}
	}
	for op, args := range map[string]map[string]any{"note": {"kind": "note", "text": "Old note"}, "done": {"task": "old", "text": "Old done"}, "release": {"task": "old"}, "board": {}} {
		args["session_id"], args["op"], args["project_id"] = me, op, "mainframe"
		a.tool(t, owner, "task", args)
	}
}

// An old delegate call with wait_s returns the finished task; when the time
// runs out, or without wait_s, the task as it stands. handoff is gone.
func TestMCPOldDelegateWaits(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	asker, worker := uuid.NewString(), uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": asker, "label": "Asking session"})
	omniHello(t, a, owner, map[string]any{"session_id": worker, "label": "Working session"})
	delegate := func(title string, extra map[string]any) map[string]any {
		args := map[string]any{"session_id": asker, "to": worker, "title": title, "body": "Please"}
		maps.Copy(args, extra)
		return a.tool(t, owner, "delegate", args)
	}
	require.Equal(t, "sent", delegate("No wait", nil)["state"])
	started := time.Now()
	require.Equal(t, "sent", delegate("Nobody answers", map[string]any{"wait_s": 1})["state"])
	require.GreaterOrEqual(t, time.Since(started), time.Second)
	require.Equal(t, "invalid_request", a.toolError(t, owner, "delegate", map[string]any{"session_id": asker, "to": worker, "title": "Too long", "body": "Please", "wait_s": 51}))

	got := make(chan map[string]any, 1)
	go func() { got <- delegate("Answered", map[string]any{"wait_s": 20}) }()
	var id string
	require.Eventually(t, func() bool {
		r, err := a.app.FindFirstRecordByFilter("items", "kind = 'ask' && title = 'Answered'")
		if err == nil {
			id = r.Id
		}
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	a.tool(t, owner, "reply_request", map[string]any{"session_id": worker, "id": id, "status": "done", "result": "Fixed in abc123"})
	select {
	case done := <-got:
		require.Equal(t, id, done["id"])
		require.Equal(t, "done", done["state"])
		require.Equal(t, "Fixed in abc123", done["result"])
	case <-time.After(15 * time.Second):
		t.Fatal("the wait did not end with the answer")
	}

	gone := a.hubCall(t, owner, "", "tools/call", map[string]any{"name": "handoff", "arguments": map[string]any{"session_id": asker, "summary": "x"}})
	require.Equal(t, "unknown_tool", gone["error"].(map[string]any)["data"].(map[string]any)["code"])
}

// One call answers a request: sent -> done with a result; without one it
// is refused with the reason.
func TestMCPReplyRequestTakesOneCall(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	asker, answerer := uuid.NewString(), uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": asker, "label": "Asking session"})
	omniHello(t, a, owner, map[string]any{"session_id": answerer, "label": "Answering session"})
	ask := a.tool(t, owner, "send_message", map[string]any{"session_id": asker, "to": answerer, "body": "What is 2+2?", "ask": true})
	id, _ := ask["id"].(string)
	if id == "" {
		id = ask["request_id"].(string)
	}
	require.Equal(t, "conflict", a.toolError(t, owner, "reply_request", map[string]any{"session_id": answerer, "id": id, "status": "done"}))
	done := a.tool(t, owner, "reply_request", map[string]any{"session_id": answerer, "id": id, "status": "done", "result": "4"})
	require.Equal(t, "done", done["status"])
}
