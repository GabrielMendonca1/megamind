package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

// contractTools is the hub subset of contract/mcp-tools.json as a hub lists
// it, filtered like a hub filters it for the caller.
func contractTools(t *testing.T, readonly, spaces bool) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../contract/mcp-tools.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Tools []struct {
			Name        string         `json:"name"`
			Group       string         `json:"group"`
			Serves      []string       `json:"serves"`
			MMProps     []string       `json:"mm_props"`
			Feature     string         `json:"feature"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
			Annotations map[string]any `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatal(err)
	}
	out := []map[string]any{}
	for _, tool := range catalog.Tools {
		if !slices.Contains(tool.Serves, "company") || (readonly && tool.Group != "read") || (tool.Feature == "spaces" && !spaces) {
			continue
		}
		props := tool.InputSchema["properties"].(map[string]any)
		for _, p := range tool.MMProps {
			delete(props, p)
		}
		out = append(out, map[string]any{"name": tool.Name, "description": tool.Description, "inputSchema": tool.InputSchema, "annotations": tool.Annotations})
	}
	return out
}

// brokerCases are valid arguments for every tool the broker can list. The
// matrix fails when tools/list advertises a tool without a case.
var brokerCases = map[string]map[string]any{
	"empresas":          {},
	"get_status":        {},
	"list_sessions":     {},
	"read_session":      {"session": "abc123"},
	"read_inbox":        {},
	"wait_for":          {"ids": []string{"abcdefghijklmno"}, "timeout_s": 0},
	"search_workspace":  {"query": "login"},
	"list_projects":     {},
	"read_board":        {"project": "site"},
	"send_message":      {"to": "@ana", "body": "oi"},
	"attachment_upload": {"name": "a.txt", "mime": "text/plain", "size": 1, "sha256": "ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb", "offset": 0, "chunk_base64": "YQ=="},
	"reply_request":     {"id": "abcdefghijklmno", "status": "done", "result": "ok"},
	"delegate_task":     {"to": "@ana", "title": "t", "body": "b"},
	"start_session":     {"project": "site"},
	"steer_session":     {"session": "abc123", "input": "go"},
	"stop_session":      {"session": "abc123"},
	"post_note":         {"kind": "note", "text": "x"},
	"list_spaces":       {},
	"read_space":        {"space": "abcdefghijklmno"},
	awaitToolName:       {"timeout_s": 1},
}

func TestBrokerToolMatrix(t *testing.T) {
	for _, mode := range []struct {
		name             string
		readonly, spaces bool
	}{{"default", false, false}, {"readonly role", true, false}, {"spaces on", false, true}} {
		t.Run(mode.name, func(t *testing.T) {
			arca := makeHub(t, "arca")
			arca.access = "fixture-token"
			arca.catalogTools = contractTools(t, mode.readonly, mode.spaces)
			t.Setenv("BROKER_COMPANIES_JSON", func() string { raw, _ := json.Marshal([]company{arca.company}); return string(raw) }())
			t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
			t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
			t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
			c, err := loadConfig()
			if err != nil {
				t.Fatal(err)
			}
			b, err := newBroker(c)
			if err != nil {
				t.Fatal(err)
			}
			defer b.db.Close()
			handler := b.handler()
			token := seedRemoteGrant(t, b, arca.company, "")
			rpc := func(method string, params any) json.RawMessage {
				t.Helper()
				raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
				req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("MCP status %d", w.Code)
				}
				return jsonAs[struct{ Result json.RawMessage }](t, w.Body.Bytes()).Result
			}
			init := jsonAs[struct{ Instructions string }](t, rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"}))
			list := jsonAs[struct {
				Tools []struct {
					Name        string
					Description string
					InputSchema map[string]any
					Annotations map[string]any
				}
			}](t, rpc("tools/list", map[string]any{}))
			names := []string{}
			for _, tool := range list.Tools {
				names = append(names, tool.Name)
				if len(tool.Description) >= 250 && tool.Name != "vm_exec" {
					t.Errorf("%s: description has %d characters", tool.Name, len(tool.Description))
				}
				for _, k := range []string{"readOnlyHint", "destructiveHint", "openWorldHint"} {
					if _, ok := tool.Annotations[k].(bool); !ok {
						t.Errorf("%s: no %s", tool.Name, k)
					}
				}
				raw, _ := json.Marshal(tool.InputSchema)
				if strings.Contains(string(raw), "oneOf") || strings.Contains(string(raw), `"session_id"`) || strings.Contains(string(raw), `"claim"`) {
					t.Errorf("%s: schema %s", tool.Name, raw)
				}
			}
			if slices.Contains(names, "claim_area") || slices.Contains(names, "set_space_work") {
				t.Fatalf("lists a tool the connector cannot serve: %v", names)
			}
			if mode.readonly && slices.Contains(names, "send_message") || !mode.readonly && !slices.Contains(names, "stop_session") || mode.spaces != slices.Contains(names, "list_spaces") {
				t.Fatalf("%s: %v", mode.name, names)
			}
			if !strings.Contains(init.Instructions, "get_status") || len(init.Instructions) >= 600 {
				t.Fatalf("instructions: %q", init.Instructions)
			}
			type result struct {
				IsError bool
				Content []struct{ Text string }
			}
			for _, name := range names {
				if name == awaitToolName || name == "empresas" {
					continue
				}
				before := arca.catalogCalls
				out := jsonAs[result](t, rpc("tools/call", map[string]any{"name": name, "arguments": map[string]any{"bogus": 1}}))
				if !out.IsError || !strings.Contains(out.Content[0].Text, "bogus") || arca.catalogCalls != before {
					t.Errorf("%s: unknown argument reached the hub or passed: %+v", name, out)
				}
			}
			for _, name := range names {
				args, ok := brokerCases[name]
				if !ok {
					t.Fatalf("tools/list advertises %s, which no test case covers", name)
				}
				out := jsonAs[result](t, rpc("tools/call", map[string]any{"name": name, "arguments": args}))
				if out.IsError || len(out.Content) != 1 || len(out.Content[0].Text) > maxAnswer+100 {
					t.Errorf("%s is listed but failed: %+v", name, out)
				}
			}
		})
	}
}
