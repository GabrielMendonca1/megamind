package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// mm registers in Muse Code's settings.json (mcp_servers + hooks), keeping
// other servers and hooks, and the second run changes nothing.
func TestMuseSettings(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, ".config", "muse", "settings.json")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	before := `{
  "schema_version": 1,
  "model": "muse-1",
  "mcp_servers": {
    "signet": {"transport": "stdio", "command": "signet-mcp", "args": [], "mode": "optional"}
  },
  "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "other", "timeout": 5}]}]}
}
`
	if err := os.WriteFile(file, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	opt := Options{Home: home, Command: macMM, Hooks: true}
	if _, err := opt.Run("muse", false); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(file)
	var got struct {
		Schema  int                       `json:"schema_version"`
		Model   string                    `json:"model"`
		Servers map[string]map[string]any `json:"mcp_servers"`
		Hooks   map[string][]any          `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	mm := got.Servers["megamind"]
	if got.Schema != 1 || got.Model != "muse-1" || got.Servers["signet"] == nil || mm["transport"] != "stdio" || mm["command"] != macMM || strings.Join(toStrings(mm["args"]), " ") != "mcp --harness muse" {
		t.Fatalf("settings: %s", raw)
	}
	if runtime.GOOS != "windows" {
		if len(got.Hooks["Stop"]) != 2 || len(got.Hooks["SessionStart"]) != 1 || !strings.Contains(string(raw), "deliver --harness muse --event prompt") {
			t.Fatalf("hooks: %s", raw)
		}
	}
	results, err := opt.Run("muse", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Action != "unchanged" {
			t.Fatalf("second run: %+v", results)
		}
	}
	// A new file gets schema_version 1.
	fresh := Options{Home: t.TempDir(), Command: macMM}
	if _, err := fresh.Run("muse", false); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(filepath.Join(fresh.Home, ".config", "muse", "settings.json"))
	if !strings.Contains(string(raw), `"schema_version": 1`) || !strings.Contains(string(raw), `"mcp_servers"`) {
		t.Fatalf("fresh: %s", raw)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}
