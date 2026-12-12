package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupCommandOnlyWritesSelectedTemporaryHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MEGAMIND_HOME", filepath.Join(home, "state"))
	codex := filepath.Join(home, "custom-codex")
	t.Setenv("CODEX_HOME", codex)
	const warning = "Close Claude Code, Codex, Gemini and Antigravity before applying; they rewrite these files while running."
	var out bytes.Buffer
	if err := run([]string{"setup", "--client", "codex", "--dry-run"}, &out); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(codex, "config.toml")
	if !strings.Contains(out.String(), path) || !strings.Contains(out.String(), "created") || !strings.Contains(out.String(), "@@ megamind @@") || strings.Contains(out.String(), warning) {
		t.Fatalf("dry run: %s", out.String())
	}
	if _, err := os.Stat(codex); !os.IsNotExist(err) {
		t.Fatalf("dry run created config directory: %v", err)
	}
	out.Reset()
	if err := run([]string{"setup", "--client", "codex"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), warning+"\n") || strings.Count(out.String(), warning) != 1 {
		t.Fatalf("apply did not start with one warning: %s", out.String())
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(file), exe) || !strings.Contains(string(file), `args = ["mcp", "--harness", "codex"]`) {
		t.Fatalf("configured command: %s", file)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); !os.IsNotExist(err) {
		t.Fatalf("unselected file exists: %v", err)
	}
	out.Reset()
	if err := run([]string{"setup", "--client", "pi"}, &out); err != nil || !strings.Contains(out.String(), "cannot find mm") {
		t.Fatalf("pi check: %s (%v)", out.String(), err)
	}
}

func TestSetupPiReportsDaemonFeaturesWithoutEditing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "state")
	t.Setenv("MEGAMIND_HOME", root)
	endpoint := filepath.Join(root, "mm", "api.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/status" || r.Header.Get("Authorization") != "Bearer fake-bearer" {
			t.Error("unexpected probe")
			w.WriteHeader(400)
			return
		}
		_, _ = w.Write([]byte(`{"features":["mcp_v1"]}`))
	}))
	defer srv.Close()
	if err := os.MkdirAll(filepath.Dir(endpoint), 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{"url": srv.URL, "token": "fake-bearer"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(endpoint, raw, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"setup", "--client", "pi"}, &out); err != nil || !strings.Contains(out.String(), "the Agent finds mm (features: mcp_v1)") {
		t.Fatalf("%s (%v)", out.String(), err)
	}
	current, err := os.ReadFile(endpoint)
	if err != nil || !bytes.Equal(current, raw) {
		t.Fatal("Pi changed api.json")
	}
}
