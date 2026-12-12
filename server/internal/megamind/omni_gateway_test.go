//go:build testing

package megamind_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/stretchr/testify/require"
)

// The gateway authenticates devices and browsers with disjoint credentials and
// serves a closed tool allowlist: nothing outside it is reachable.
func TestOmniGatewayAuthenticationAndAllowlist(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)

	// A PB user token is not a device credential and vice versa.
	omniJSON(t, a.request("POST", "/api/omni/mcp", a.token, omniRPCBody("ping", nil)), 401)
	omniJSON(t, a.request("POST", "/api/omni/mcp", "", omniRPCBody("ping", nil)), 401)
	omniJSON(t, a.request("GET", "/api/omni/events", a.token, nil), 401)
	super, err := beszelTests.CreateSuperuser(a.app, "omni-super@example.com", "password123")
	require.NoError(t, err)
	superToken, err := super.NewAuthToken()
	require.NoError(t, err)
	omniJSON(t, a.request("POST", "/api/omni/mcp", superToken, omniRPCBody("ping", nil)), 401)

	for _, body := range []string{`[]`, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, `{"jsonrpc":"1.0","id":1,"method":"ping"}`, `{"jsonrpc":"2.0","id":{},"method":"ping"}`} {
		result := omniJSON(t, a.request("POST", "/api/omni/mcp", token, body), 200)
		require.Equal(t, float64(-32600), result["error"].(map[string]any)["code"])
	}
	// resources/read serves skills (Skills over MCP); a read without a uri is invalid.
	result := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("resources/read", map[string]any{})), 200)
	require.Equal(t, float64(-32602), result["error"].(map[string]any)["code"])
	result = omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("prompts/list", map[string]any{})), 200)
	require.Equal(t, float64(-32601), result["error"].(map[string]any)["code"])

	// Removed v2/v3 tools are simply unknown now.
	for _, tool := range []string{"project_get", "project_put", "tasks_list", "task_get", "task_put", "task_create", "activity_list", "repo_report", "repos_list", "repos_unlinked", "write"} {
		result = omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniCall(tool, map[string]any{"id": "abc"})), 200)
		require.Equal(t, float64(-32602), result["error"].(map[string]any)["code"], tool)
	}
	// An unknown argument is rejected before any record is touched.
	require.Equal(t, "invalid_request", a.toolError(t, token, "projects_list", map[string]any{"principal": map[string]any{"role": "admin"}}))

	// The projects collection now has its own flag-gated list/create API.
	t.Setenv("MEGAMIND_PROJECTS_V1", "0")
	for _, method := range []string{"GET", "POST"} {
		body := omniJSON(t, a.request(method, "/api/omni/projects", a.token, nil), 501)
		require.Equal(t, "MEGAMIND_PROJECTS_V1", body["flag"])
	}
	require.Equal(t, 404, a.request("PUT", "/api/omni/projects", a.token, nil).Code)
	// The remaining REST surface of the Brain era is gone; the web reads PB collections.
	for _, path := range []string{"/api/omni/projects/one", "/api/omni/tasks", "/api/omni/activity", "/api/omni/agents", "/api/omni/repos", "/api/omni/repos/unlinked"} {
		require.Equal(t, 404, a.request("PUT", path, a.token, map[string]any{"title": "x"}).Code, path)
		require.Equal(t, 404, a.request("POST", path, a.token, map[string]any{"title": "x"}).Code, path)
		// GET falls through to the SPA catch-all and never returns records.
		require.NotContains(t, a.request("GET", path, a.token, nil).Body.String(), "items", path)
	}

	// initialize/tools-list are answered locally and advertise only the allowlist.
	init := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("initialize", map[string]any{"protocolVersion": "2025-03-26"})), 200)
	require.Equal(t, "2025-03-26", init["result"].(map[string]any)["protocolVersion"])
	// resources is declared for Skills over MCP (skill:// files only).
	require.Contains(t, init["result"].(map[string]any)["capabilities"], "resources")
	require.Equal(t, 202, a.request("POST", "/api/omni/mcp", token, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}).Code)
	t.Setenv("MEGAMIND_MCP_LEGACY_TOOLS", "")
	list := func() map[string]map[string]any {
		tools := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("tools/list", map[string]any{})), 200)["result"].(map[string]any)["tools"].([]any)
		schemas := map[string]map[string]any{}
		for _, tool := range tools {
			schema := tool.(map[string]any)
			schemas[schema["name"].(string)] = schema
		}
		return schemas
	}
	core := []string{"hello", "who", "send", "read", "reply", "bye"}
	// Legacy tools with no v6 equivalent stay listed by default.
	unique := []string{"request_create", "requests_list", "handoff", "projects_list", "priorities_list", "time_report"}
	// Hidden by default: a direct v6 substitute, or a no-op (server/MAP.md).
	substitutes := map[string]string{"register_agent": "hello", "list_agents": "who", "chat_members": "who",
		"send_message": "send", "chat_post": "send", "inbox": "read", "acknowledge": "read", "chat_read": "read", "request_update": "reply"}
	noOps := []string{"can", "approval_request"}
	defaults := list()
	require.ElementsMatch(t, append(slices.Clone(core), unique...), slices.Collect(maps.Keys(defaults)))
	for _, name := range append(slices.Clone(core), unique...) {
		require.NotContains(t, defaults[name]["description"], "[deprecated]", name)
	}
	// Hidden tools are still callable before the opt-in.
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway discovery"})
	a.tool(t, token, "can", map[string]any{"session_id": sessionOne, "action": "push"})
	a.tool(t, token, "approval_request", map[string]any{"session_id": sessionOne, "action": "push", "summary": "Legacy decision", "request_id": requestIDOne})
	require.Equal(t, "invalid_request", a.toolError(t, token, "send_message", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "body": "legacy", "request_id": requestIDOne, "to_session": sessionTwo}))
	t.Setenv("MEGAMIND_MCP_LEGACY_TOOLS", "1")
	all := list()
	require.Len(t, all, len(core)+len(unique)+len(substitutes)+len(noOps))
	// No capability is left without a listed tool: every tool hidden by default
	// is a no-op or has its substitute listed by default.
	for name := range all {
		if _, listed := defaults[name]; listed {
			continue
		}
		if slices.Contains(noOps, name) {
			require.Contains(t, all[name]["description"], "[deprecated]", name)
			continue
		}
		substitute, ok := substitutes[name]
		require.True(t, ok, "%s is hidden without a v6 substitute", name)
		require.Contains(t, defaults, substitute, name)
		require.Contains(t, all[name]["description"], "[deprecated]", name)
	}
	require.Contains(t, all["send_message"]["description"], "Use send.")
	properties := all["send_message"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	require.NotContains(t, properties, "to_session")

	// Oversized bodies are refused by the shared body limit.
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, strings.Repeat(" ", 513<<10)+`{}`), 400)

	// An owner without a usable role loses the device too.
	a.user.Set("role", "unknown")
	require.NoError(t, a.app.SaveNoValidate(a.user))
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("ping", map[string]any{})), 403)
}

func TestOmniHelloAcceptsGeminiAndAntigravity(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	for i, harness := range []string{"gemini", "antigravity"} {
		t.Run(harness, func(t *testing.T) {
			id := []string{"01000000-0000-4000-8000-000000000005", "01000000-0000-4000-8000-000000000006"}[i]
			reply := a.guardedTool(t, token, "hello", map[string]any{"session_id": id, "project_id": "mainframe", "label": harness + " session", "harness": harness, "agent_protocol": "v7"})
			require.NotContains(t, reply["result"].(map[string]any), "isError", reply)
			require.Equal(t, harness, omniToolPayload(t, reply)["session"].(map[string]any)["harness"])
		})
	}
}
