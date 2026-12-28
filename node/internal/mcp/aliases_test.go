package mcp

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The alias table: old names only (never a current one), each onto a
// current tool, and the same target as the hub's table where both serve the
// old name (server/internal/megamind/mcp_tools.go omniMCPAliases).
func TestAliasTable(t *testing.T) {
	hub, err := os.ReadFile("../../../server/internal/megamind/mcp_tools.go")
	if err != nil {
		t.Fatal(err)
	}
	hubTargets := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\t"(\w+)":\s+omniMCPTo\("(\w+)"`).FindAllStringSubmatch(string(hub), -1) {
		hubTargets[m[1]] = m[2]
	}
	if len(hubTargets) < 10 {
		t.Fatalf("hub table not found: %v", hubTargets)
	}
	samples := map[string]map[string]any{"task": {"op": "claim"}, "await": {"ids": []string{"x"}}, "acknowledge": {"cursor": "c"}}
	for name, a := range aliases {
		if definition(name) != nil {
			t.Errorf("%s is a current tool name, not an alias", name)
		}
		args := map[string]json.RawMessage{}
		for k, v := range samples[name] {
			args[k] = raw(v)
		}
		lc := a.to(args)
		if lc.refusal.Result != nil || lc.local != nil {
			continue // removed, or a local route with no current tool
		}
		if definition(lc.name) == nil {
			t.Errorf("%s maps to %s, not a catalog tool", name, lc.name)
		}
		if want, ok := hubTargets[name]; ok && want != lc.name {
			t.Errorf("%s: mm maps to %s, the hub to %s", name, lc.name, want)
		}
	}
}

// space_work with one field clears the other; set_space_work asks for both.
func TestOldSpaceWorkTakesEitherField(t *testing.T) {
	for in, want := range map[string]string{
		`{"goal":"ship"}`: `{"goal":"ship","tasks":[]}`,
		`{"tasks":[{"title":"docs","state":"done"}]}`: `{"goal":"","tasks":[{"title":"docs","state":"done"}]}`,
		`{}`: `{"goal":"","tasks":[]}`,
	} {
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(in), &args); err != nil {
			t.Fatal(err)
		}
		call := aliases["space_work"].to(args)
		if got, _ := json.Marshal(call.args); call.name != "set_space_work" || string(got) != want {
			t.Errorf("%s became %s %s", in, call.name, got)
		}
	}
}

// The arguments of the tools mm served before the one tool tree (mm 0.5.0).
// The list is closed: those clients do not change any more.
var oldArguments = map[string]string{
	"local_send": "to_session_id body reply_to ask", "local_read": "cursor wait_s", "local_transcript": "to_session_id max_chars",
	"local_close": "target_session_id", "spaces_list": "project", "space_read": "space_id since",
	"status": "scope project_id", "who": "project_id", "send": "to body reply_to ask project_id", "reply": "id status result",
	"delegate": "to title body project_id", "await": "ids timeout_s", "search": "query in project_id",
	"session_read": "session view", "session_steer": "session input mode", "session_stop": "session summary",
	"session_start": "cwd project_id prompt harness worktree", "board": "project_id", "projects": "project_id",
	"inbox": "cursor", "read": "with cursor", "acknowledge": "cursor", "space_work": "goal tasks", "space_work_list": "space_id",
	"task claim": "task areas mode takeover project_id", "task release": "task project_id", "task done": "task text project_id",
	"task note": "kind text task project_id",
}

// Every argument an old client sends reaches the current tool, under a name
// that its schema has. One that is lost changes what the call does, silently.
func TestOldArgumentsArrive(t *testing.T) {
	seen := map[string]bool{}
	for call, names := range oldArguments {
		name, op, _ := strings.Cut(call, " ")
		seen[name] = true
		for _, argument := range strings.Fields(names) {
			value := raw("canary")
			switch argument {
			case "ask", "worktree":
				value = raw(true)
			case "wait_s", "timeout_s", "max_chars":
				value = raw(777)
			}
			args := map[string]json.RawMessage{argument: value}
			if op != "" {
				args["op"] = raw(op)
			}
			lc := aliases[name].to(args)
			tool := properties(lc.name)
			arrived := false
			for now, got := range lc.args {
				if string(got) != string(value) {
					continue
				}
				arrived = true
				if !tool[now] {
					t.Errorf("%s: %s arrives as %s, which %s does not have", call, argument, now, lc.name)
				}
			}
			if !arrived {
				t.Errorf("%s: %s is lost on the way to %s", call, argument, lc.name)
			}
		}
	}
	for name, a := range aliases {
		lc := a.to(map[string]json.RawMessage{})
		if !seen[name] && lc.name != "" && name != "local_list" && name != "session_info" {
			t.Errorf("%s is not in oldArguments", name)
		}
	}
}

func properties(name string) map[string]bool {
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	raw, _ := json.Marshal(definition(name).InputSchema)
	_ = json.Unmarshal(raw, &schema)
	out := map[string]bool{}
	for argument := range schema.Properties {
		out[argument] = true
	}
	return out
}
