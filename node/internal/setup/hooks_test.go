package setup

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEditHooksKeepsOthersAndIsIdempotent(t *testing.T) {
	claude, _ := clientNamed("claude-code")
	specs := claude.hooks
	before := []byte("{\n  \"model\": \"x\",\n  \"hooks\": {\n    \"Stop\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"other\"}]}]\n  }\n}\n")
	c, err := editHooks(before, "/Users/a b/mm", "claude-code", specs)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Model string
		Hooks map[string][]struct{ Hooks []map[string]any }
	}
	if err := json.Unmarshal(c.data, &doc); err != nil || doc.Model != "x" {
		t.Fatalf("%s %v", c.data, err)
	}
	if len(doc.Hooks["Stop"]) != 3 || doc.Hooks["Stop"][0].Hooks[0]["command"] != "other" {
		t.Fatalf("stop hooks %+v", doc.Hooks["Stop"])
	}
	if cmd := doc.Hooks["Stop"][2].Hooks[0]; cmd["asyncRewake"] != true || !strings.HasPrefix(cmd["command"].(string), "'/Users/a b/mm' deliver --harness claude-code --event wait") {
		t.Fatalf("waiter %+v", cmd)
	}
	if !strings.HasPrefix(string(c.data), "{\n  \"model\": \"x\",\n  \"hooks\": {") {
		t.Fatalf("prefix changed: %s", c.data)
	}
	again, err := editHooks(c.data, "/Users/a b/mm", "claude-code", specs)
	if err != nil || string(again.data) != string(c.data) || !again.replaced {
		t.Fatalf("not idempotent: %s", again.data)
	}
	moved, _ := editHooks(c.data, "/opt/mm", "claude-code", specs)
	if strings.Contains(string(moved.data), "a b/mm") {
		t.Fatal("old mm hooks kept")
	}
}

func TestEditHooksEmptyFile(t *testing.T) {
	codex, _ := clientNamed("codex")
	specs := codex.hooks
	c, err := editHooks(nil, "/usr/local/bin/mm", "codex", specs)
	if err != nil || !json.Valid(c.data) || !strings.Contains(string(c.data), "--event prompt") {
		t.Fatalf("%s %v", c.data, err)
	}
}
