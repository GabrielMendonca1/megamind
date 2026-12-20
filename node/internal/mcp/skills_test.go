package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSkillsCompanyRouting(t *testing.T) {
	const root = "skill://sample/SKILL.md"
	const ref = "skill://sample/references/note%20one.md"
	calls := 0
	s := Server{Companies: func() []string { return []string{"red", "blue"} }, Hub: func(ctx context.Context, c, m string, p any) (Reply, error) {
		calls++
		files := []object{}
		for _, u := range []string{root, ref} {
			text := c + u
			files = append(files, object{"uri": u, "digest": fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text))), "size": len(text)})
		}
		entry := object{"uri": root, "frontmatter": object{"name": "sample", "description": "Test"}, "resources": files}
		switch m {
		case "initialize":
			return success(object{"capabilities": mcpCapabilities()}), nil
		case "skills/list":
			return skillEnvelope("skills", []object{entry}), nil
		case "skills/get":
			if p.(object)["uri"] != root {
				t.Fatal(p)
			}
			return skillEnvelope("skill", entry), nil
		case "resources/read":
			u := p.(object)["uri"].(string)
			if u != root && u != ref {
				t.Fatal(u)
			}
			return skillEnvelope("contents", []object{{"uri": u, "text": c + u}}), nil
		}
		t.Fatal(m)
		return Reply{}, nil
	}}
	call := func(m, u string) Reply {
		return s.dispatch(t.Context(), caller{}, request{Method: m, Params: raw(object{"uri": u})})
	}
	var page struct{ Skills []routedSkill }
	if err := json.Unmarshal(call("skills/list", "").Result, &page); err != nil || len(page.Skills) != 2 {
		t.Fatal(err, page)
	}
	for _, e := range page.Skills {
		if e.URI != "skill://"+e.Company+"/sample/SKILL.md" {
			t.Fatal(e.URI)
		}
		var v struct{ Skill routedSkill }
		if json.Unmarshal(call("skills/get", e.URI).Result, &v) != nil || string(raw(v.Skill)) != string(raw(e)) {
			t.Fatal(v)
		}
		for _, f := range e.Resources {
			var v struct{ Contents []struct{ URI, Text string } }
			if err := json.Unmarshal(call("resources/read", f.URI).Result, &v); err != nil {
				t.Fatal(err)
			}
			item := v.Contents[0]
			if item.URI != f.URI || len(item.Text) != f.Size || fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(item.Text))) != f.Digest {
				t.Fatal(f)
			}
		}
	}
	prev := calls
	for _, bad := range []string{"absent/sample/SKILL.md", "red/../sample/SKILL.md", "red/sample/%2e%2e/other/SKILL.md", "red/sample/references%2fabc"} {
		if !strings.Contains(string(call("resources/read", "skill://"+bad).Error), "-32602") || calls != prev {
			t.Fatal(bad)
		}
	}
}

func TestSkillsStdioOverHTTP(t *testing.T) {
	s := Server{Companies: func() []string { return nil }}
	mux := http.NewServeMux()
	mux.Handle("POST /mcp", &s)
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			ID string `json:"session_id"`
		}
		if json.NewDecoder(r.Body).Decode(&v) != nil {
			t.Error("invalid session")
		}
		fmt.Fprintf(w, `{"session_id":%q}`, v.ID)
	})
	mux.HandleFunc("DELETE /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	d := httptest.NewServer(mux)
	defer d.Close()
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","id":2,"method":"skills/list","params":{}}
`
	var out strings.Builder
	if err := RunStdio(t.Context(), Endpoint{URL: d.URL, Token: "test-token"}, Session{Harness: "codex"}, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	for _, expect := range []string{`"resources":{}`, `"io.modelcontextprotocol/skills":{}`, `"skills":[]`} {
		if !strings.Contains(out.String(), expect) {
			t.Fatal(out.String())
		}
	}
}
