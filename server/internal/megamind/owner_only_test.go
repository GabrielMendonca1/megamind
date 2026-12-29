//go:build testing

package megamind_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// What a session says about its person reaches that person alone: the note, the
// preview of the last prompt, the folder, and the prompt and answers of a task
// given with start_session. The test fills each with a canary and asks for
// everything a colleague can ask for. It covers every read tool of the catalog
// and every GET route of the package: a new one fails until it is listed here.
func TestOwnerOnlyFieldsReachNobodyElse(t *testing.T) {
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	a, owner, member, _, space, _ := spaceSessionsFixture(t)
	const canary = "zq9canary"
	desktop, session, task := uuid.NewString(), uuid.NewString(), uuid.NewString()
	omniHello(t, a, owner, map[string]any{"session_id": desktop, "harness": "desktop", "label": "Owner desktop",
		"features": []any{"operator_open_project", "session_results_v1"}, "mapped_projects": []any{"alpha"}})
	omniHello(t, a, owner, map[string]any{"session_id": session, "label": "Visible label", "project_id": "alpha", "space_id": space,
		"note": canary + " note", "cwd": "/Users/owner/" + canary, "last_prompt": canary + " prompt"})
	started := a.tool(t, owner, "start_session", map[string]any{"session_id": session, "project": "alpha", "prompt": canary + " task"})
	command, _ := started["command_id"].(string)
	require.NotEmpty(t, command, "%v", started)
	omniJSON(t, a.request("GET", operatorCommands, owner, nil), 200) // the desktop takes it
	omniHello(t, a, owner, map[string]any{"session_id": task, "label": "Child label", "project_id": "alpha", "open_command_id": command})

	reads := map[string][]map[string]any{
		"get_status":       {{"scope": "me"}, {"scope": "company"}, {"scope": "project", "project": "alpha"}},
		"list_sessions":    {{}, {"project": "alpha"}},
		"read_session":     {{"session": session, "view": "summary"}, {"session": session, "view": "history"}, {"session": task, "view": "history"}, {"session": session, "view": "transcript"}},
		"read_inbox":       {{}, {"with": session}},
		"wait_for":         {{"ids": []any{command}, "timeout_s": 0}},
		"search_workspace": {{"query": canary}, {"query": "Visible label"}, {"query": canary, "in": "sessions"}, {"query": canary, "in": "tasks"}},
		"list_projects":    {{}, {"project": "alpha"}},
		"read_board":       {{}, {"project": "alpha"}},
		"read_workers":     {{}, {"project": "alpha"}},
		"list_spaces":      {{}},
		"read_space":       {{"space": space}},
	}
	mate := uuid.NewString()
	omniHello(t, a, member, map[string]any{"session_id": mate, "label": "Colleague", "project_id": "alpha"})
	asked := 0
	for _, tool := range a.hubCall(t, member, "", "tools/list", map[string]any{})["result"].(map[string]any)["tools"].([]any) {
		tool := tool.(map[string]any)
		if readOnly, _ := tool["annotations"].(map[string]any)["readOnlyHint"].(bool); !readOnly {
			continue
		}
		name := tool["name"].(string)
		require.Contains(t, reads, name, "a new read tool: say here how a colleague would call it")
		for _, args := range reads[name] {
			args["session_id"] = mate
			body := a.mcpCall(member, name, args).Body.String()
			for _, line := range strings.Split(body, "\n") {
				require.NotContains(t, strings.ReplaceAll(line, `query \"`+canary, ""), canary, "%s %v shows what only the owner may read", name, args)
			}
			asked++
		}
	}
	require.GreaterOrEqual(t, asked, len(reads), "every read tool was asked")

	// The routes: what each needs to answer, or why a colleague's answer cannot
	// carry another person's session.
	const own = "answers with the caller's own rows, or with none of a session"
	routes := map[string]string{
		"/person/people": "/person/people", "/person/conversations": "/person/conversations",
		"/person/conversations/{with}/messages": "/person/conversations/omni-user/messages",
		"/person/work":                          "/person/work",
		"/person/spaces":                        "/person/spaces", "/person/spaces/{id}": "/person/spaces/" + space,
		"/board": "/board", "/teams": "/teams", "/projects": "/projects", "/projects/status": "/projects/status",
		"/chat/channels": "/chat/channels", "/me/mentions": "/me/mentions", "/me/requests": "/me/requests?box=all",
		"/sessions/{session_id}/history": "/sessions/" + session + "/history",
		"/board/{id}":                    own, "/ops": own, "/ops/activity": own, "/health": own, "/mcp": own, "/me/device-prefs": own,
		"/me/operator-grants": own, "/me/operator-audit": own, "/device/commands": own, "/events": own, "/authorize": own,
		"/chat/{message_id}/attachments/{name}": own, "/messages/{id}/attachments/{name}": own, "/requests/{id}/attachments/{name}": own,
		"/devices": own, "/devices/ssh-profile": own, "/devices/ssh-ca": own, "/owners/ssh-keys": own, "/{channel}/{file}": own,
	}
	for _, route := range getRoutes(t) {
		path, ok := routes[route]
		if !ok {
			path, ok = routes["/person"+route]
		}
		require.True(t, ok, "GET %s is new: say here how a colleague would call it", route)
		if path == own {
			continue
		}
		res := a.request("GET", "/api/omni"+path, member, nil)
		require.NotEqual(t, http.StatusNotFound, res.Code, route)
		require.NotContains(t, res.Body.String(), canary, "GET %s shows what only the owner may read", route)
	}

	// The owner still sees them.
	mine := a.mcpCall(owner, "list_sessions", map[string]any{"session_id": session}).Body.String()
	require.Contains(t, mine, canary+" note")
	require.Contains(t, a.request("GET", "/api/omni/sessions/"+session+"/history", owner, nil).Body.String(), canary+" prompt")
}

// getRoutes are the paths this package registers with GET, read from its syntax.
func getRoutes(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	var out []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				return true
			}
			if fn, ok := call.Fun.(*ast.SelectorExpr); !ok || fn.Sel.Name != "GET" {
				return true
			}
			if path, ok := call.Args[0].(*ast.BasicLit); ok {
				value, err := strconv.Unquote(path.Value)
				require.NoError(t, err)
				out = append(out, value)
			}
			return true
		})
	}
	require.Greater(t, len(out), 25)
	return out
}
