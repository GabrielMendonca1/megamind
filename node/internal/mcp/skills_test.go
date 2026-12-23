package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// mm asks the server, naming the companies this computer is registered in, and
// passes the answer on. The joining and the refusals are tested there
// (server/internal/account, TestAgentSkills).
func TestSkillsComeFromTheServer(t *testing.T) {
	var asked []string
	answer, failure := Reply{}, error(nil)
	s := Server{Companies: func() []string { return []string{"red", "blue"} }, Skills: func(_ context.Context, method, uri string, companies []string) (Reply, error) {
		if !slices.Equal(companies, []string{"blue", "red"}) {
			t.Errorf("companies %v", companies)
		}
		asked = append(asked, method+" "+uri)
		return answer, failure
	}}
	call := func(method, params string) Reply {
		return s.dispatch(t.Context(), caller{}, request{Method: method, Params: json.RawMessage(params)})
	}
	const uri = "skill://red/sample/SKILL.md"
	answer = success(object{"resultType": "complete", "contents": []object{{"uri": uri, "text": "x"}}})
	got := call("resources/read", `{"uri":"`+uri+`"}`)
	for _, want := range []string{uri, `"text":"x"`, `"name":"mm"`} {
		if !strings.Contains(string(got.Result), want) {
			t.Fatalf("%s", got.Result)
		}
	}
	for _, method := range []string{"skills/list", "resources/list", "skills/get"} {
		call(method, `{}`)
	}
	if !slices.Equal(asked, []string{"resources/read " + uri, "skills/list ", "resources/list ", "skills/get "}) {
		t.Fatalf("%v", asked)
	}
	answer = rpcError(-32602, "Invalid params")
	if got := call("resources/read", `{"uri":"skill://absent/sample/SKILL.md"}`); !strings.Contains(string(got.Error), "-32602") {
		t.Fatalf("%s", got.Error)
	}
	failure = errors.New("offline")
	if got := call("skills/list", `{}`); !strings.Contains(string(got.Error), "-32603") || strings.Contains(string(got.Error), "offline") {
		t.Fatalf("%s", got.Error)
	}
	n := len(asked)
	if got := call("skills/list", `{"cursor":"x"}`); !strings.Contains(string(got.Error), "-32602") || len(asked) != n {
		t.Fatalf("%s", got.Error)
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
