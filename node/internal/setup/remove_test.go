package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Connecting and then removing gives the same file as removing alone (the
// fixtures already hold an old megamind entry): every other server, hook and
// setting stays, ours goes.
func TestRemoveUndoesSetup(t *testing.T) {
	for _, tc := range []struct{ client, format, path string }{
		{"claude-code", "json", ".claude.json"}, {"codex", "toml", ".codex/config.toml"}, {"gemini", "json", ".gemini/settings.json"}, {"antigravity", "json", ".gemini/antigravity/mcp_config.json"},
	} {
		t.Run(tc.client, func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, tc.path)
			before := fixture(t, tc.client+".before."+tc.format)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, before, 0600); err != nil {
				t.Fatal(err)
			}
			opt := Options{Home: home, Command: macMM, Hooks: true}
			direct := t.TempDir()
			_ = os.MkdirAll(filepath.Dir(filepath.Join(direct, tc.path)), 0700)
			_ = os.WriteFile(filepath.Join(direct, tc.path), before, 0600)
			if _, err := (Options{Home: direct, Command: macMM, Hooks: true}).Remove(tc.client); err != nil {
				t.Fatal(err)
			}
			want, _ := os.ReadFile(filepath.Join(direct, tc.path))
			if _, err := opt.Run(tc.client, false); err != nil {
				t.Fatal(err)
			}
			results, err := opt.Remove(tc.client)
			if err != nil {
				t.Fatal(err)
			}
			if results[0].Action != "removed" || results[0].Backup == "" {
				t.Fatalf("mcp result %+v", results[0])
			}
			got, _ := os.ReadFile(file)
			if tc.client != "gemini" && len(before) > 0 && !bytes.Equal(got, want) {
				t.Fatalf("not restored:\n%s\nwant\n%s", got, want)
			}
			if len(before) > 0 && len(bytes.TrimSpace(got)) < 10 {
				t.Fatalf("user settings lost:\n%s", got)
			}
			if bytes.Contains(got, []byte("megamind")) || bytes.Contains(got, []byte(" deliver ")) {
				t.Fatalf("megamind left in %s:\n%s", tc.path, got)
			}
			for _, r := range results[1:] {
				data, _ := os.ReadFile(r.File)
				if r.Action != "removed" || bytes.Contains(data, []byte(" deliver ")) {
					t.Fatalf("hooks %+v:\n%s", r, data)
				}
			}
			// Nothing of ours left: a second removal changes nothing.
			again, err := opt.Remove(tc.client)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range again {
				if r.Action != "unchanged" {
					t.Fatalf("second removal %+v", r)
				}
			}
		})
	}
}

func TestRemoveKeepsOtherHooksAndMuseServers(t *testing.T) {
	home := t.TempDir()
	muse := filepath.Join(home, ".config", "muse", "settings.json")
	if err := os.MkdirAll(filepath.Dir(muse), 0700); err != nil {
		t.Fatal(err)
	}
	other := `{
  "schema_version": 1,
  "mcp_servers": {
    "other": {"transport": "stdio", "command": "other"}
  },
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "say done"}]}]
  }
}
`
	if err := os.WriteFile(muse, []byte(other), 0600); err != nil {
		t.Fatal(err)
	}
	opt := Options{Home: home, Command: macMM, Hooks: true}
	if _, err := opt.Run("muse", false); err != nil {
		t.Fatal(err)
	}
	if _, err := opt.Remove("muse"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(muse)
	for _, want := range []string{`"other"`, "say done", `"schema_version": 1`} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("lost %s:\n%s", want, got)
		}
	}
	if strings.Contains(string(got), "megamind") || strings.Contains(string(got), " deliver ") {
		t.Fatalf("megamind left:\n%s", got)
	}
}

func TestRemoveMissingFilesIsNoop(t *testing.T) {
	opt := Options{Home: t.TempDir(), Command: macMM, Hooks: true}
	for _, client := range []string{"claude-code", "codex", "gemini", "antigravity", "muse", "pi"} {
		results, err := opt.Remove(client)
		if err != nil {
			t.Fatal(client, err)
		}
		for _, r := range results {
			if r.Action != "unchanged" || r.Backup != "" {
				t.Fatalf("%s: %+v", client, r)
			}
		}
	}
}

func TestRemoveJSONMemberLayouts(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"mcpServers":{"megamind":{"command":"mm"}}}`, `{"mcpServers":{}}`},
		{`{"mcpServers":{"megamind":{"command":"mm"},"b":1}}`, `{"mcpServers":{"b":1}}`},
		{`{"mcpServers":{"a":1, "megamind":{"command":"mm"}}}`, `{"mcpServers":{"a":1}}`},
		{"{\n  \"mcpServers\": {\n    \"a\": 1,\n    \"megamind\": {}\n  }\n}\n", "{\n  \"mcpServers\": {\n    \"a\": 1\n  }\n}\n"},
		{`{"other":true}`, `{"other":true}`},
	} {
		c, err := removeJSONServer([]byte(tc.in), "mcpServers")
		if err != nil || string(c.data) != tc.want {
			t.Fatalf("%s: got %q, %v; want %q", tc.in, c.data, err, tc.want)
		}
	}
}
