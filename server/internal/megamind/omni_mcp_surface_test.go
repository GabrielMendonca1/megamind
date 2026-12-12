//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// The legacy MCP surface (protocol 2025-03-26, old tool names) is frozen by
// golden files: tools/list as served, and the JSON shape (key paths and
// types, not values) of one sample answer per old tool. The v8 surface is
// added beside it; these files must not change when it is.
//
// MEGAMIND_GOLDEN_UPDATE=1 rewrites the files.

func omniShape(v any, path string, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			out[path] = "object"
		}
		for k, child := range x {
			omniShape(child, path+"."+k, out)
		}
	case []any:
		if len(x) == 0 {
			out[path] = "array"
			return
		}
		for _, child := range x {
			omniShape(child, path+"[]", out)
		}
	case string:
		out[path] = "string"
	case float64:
		out[path] = "number"
	case bool:
		out[path] = "boolean"
	case nil:
		if _, ok := out[path]; !ok {
			out[path] = "null"
		}
	}
}

func omniShapeLines(v any) string {
	shape := map[string]string{}
	omniShape(v, "$", shape)
	keys := make([]string, 0, len(shape))
	for k := range shape {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %s\n", k, shape[k])
	}
	return b.String()
}

func omniGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "mcp_legacy", name)
	if os.Getenv("MEGAMIND_GOLDEN_UPDATE") == "1" {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "missing golden %s (run with MEGAMIND_GOLDEN_UPDATE=1)", path)
	require.Equal(t, string(want), got, "legacy MCP shape changed: %s", name)
}

func (a *omniTestAPI) legacyList(t *testing.T, token string) []any {
	t.Helper()
	req := omniRPCBody("tools/list", map[string]any{})
	res := omniJSON(t, a.request("POST", "/api/omni/mcp", token, req), 200)
	return res["result"].(map[string]any)["tools"].([]any)
}

func TestOmniMCPLegacyGolden(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, partner := omniChatPartner(t, a, "golden-partner@example.com", "partner", "Partner laptop")

	tools := a.legacyList(t, owner)
	listing, err := json.MarshalIndent(tools, "", " ")
	require.NoError(t, err)
	omniGolden(t, "tools_list.json", string(listing)+"\n")
	t.Logf("legacy tools/list: %d tools, %d bytes", len(tools), len(listing))

	mine, theirs := uuid.NewString(), uuid.NewString()
	shapes := map[string]any{}
	shapes["hello"] = omniHello(t, a, owner, map[string]any{"session_id": mine, "label": "Golden owner", "last_input_at": nil, "branch": "main", "paths": []any{"server/a.go"}})
	omniHello(t, a, partner, map[string]any{"session_id": theirs, "label": "Golden partner", "last_input_at": nil, "paths": []any{"server/a.go"}})
	shapes["who"] = a.tool(t, owner, "who", map[string]any{})
	shapes["who_project"] = a.tool(t, owner, "who", map[string]any{"project_id": "mainframe"})
	shapes["send_channel"] = a.tool(t, owner, "send", map[string]any{"session_id": mine, "to": "#omni", "body": "golden channel", "request_id": uuid.NewString()})
	shapes["send_session"] = a.tool(t, owner, "send", map[string]any{"session_id": mine, "to": theirs, "body": "golden direct", "request_id": uuid.NewString()})
	asked := a.tool(t, owner, "send", map[string]any{"session_id": mine, "to": theirs, "body": "golden ask", "request_id": uuid.NewString(), "ask": map[string]any{"title": "Golden ask"}})
	shapes["send_ask"] = asked
	shapes["read_partner"] = a.tool(t, partner, "read", map[string]any{"session_id": theirs})
	shapes["read_cursor"] = a.tool(t, partner, "read", map[string]any{"session_id": theirs, "cursor": ""})
	shapes["read_with"] = a.tool(t, owner, "read", map[string]any{"session_id": mine, "with": "#omni"})
	request := a.tool(t, owner, "request_create", map[string]any{"from_session": mine, "to": theirs, "title": "Golden request", "body": "Do it", "request_id": uuid.NewString()})
	shapes["request_create"] = request
	a.tool(t, partner, "reply", map[string]any{"session_id": theirs, "id": request["id"], "status": "accepted"})
	shapes["reply"] = a.tool(t, partner, "reply", map[string]any{"session_id": theirs, "id": request["id"], "status": "done", "result": "golden result"})
	shapes["requests_list"] = a.tool(t, owner, "requests_list", map[string]any{"session_id": mine, "box": "outbox"})
	shapes["handoff"] = a.tool(t, owner, "handoff", map[string]any{"session_id": mine, "summary": "golden handoff", "branch": "main", "paths": []any{"server/a.go"}})
	shapes["projects_list"] = a.tool(t, owner, "projects_list", map[string]any{})
	shapes["priorities_list"] = a.tool(t, owner, "priorities_list", map[string]any{})
	shapes["list_agents"] = a.tool(t, owner, "list_agents", map[string]any{})
	shapes["chat_members"] = a.tool(t, owner, "chat_members", map[string]any{})
	shapes["inbox"] = a.tool(t, owner, "inbox", map[string]any{"session_id": mine})
	shapes["chat_read"] = a.tool(t, owner, "chat_read", map[string]any{"session_id": mine})
	shapes["can"] = a.tool(t, owner, "can", map[string]any{"session_id": mine, "action": "deploy"})
	shapes["register_agent"] = a.tool(t, owner, "register_agent", map[string]any{"session_id": mine, "project_id": "mainframe", "harness": "pi", "label": "Golden owner"})
	shapes["bye"] = a.tool(t, partner, "bye", map[string]any{"session_id": theirs, "summary": "golden bye"})
	for name, payload := range shapes {
		omniGolden(t, "shape_"+name+".txt", omniShapeLines(payload))
	}

	// Error envelopes of the legacy names keep their codes.
	bad := a.toolFailure(t, owner, "send", map[string]any{"session_id": mine, "to": "#omni"})
	require.Equal(t, "invalid_request", bad["code"])
	_, err = a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": mine})
	require.NoError(t, err)
}
