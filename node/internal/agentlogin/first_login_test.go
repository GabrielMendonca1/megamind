package agentlogin

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The first login of a provider is the one in use, without another step; a
// later one leaves the choice as it is.
func TestFirstLoginIsInUse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Agent of this test is a shell script")
	}
	home := t.TempDir()
	dir := filepath.Join(home, ".agent")
	bin := filepath.Join(home, ".local", "bin")
	for _, d := range []string{dir, bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	// An Agent whose sign-in writes the login, and that takes one in use when told.
	put(t, bin, "agent", `#!/bin/sh
printf '{"anthropic":{"type":"oauth","access":"fake-%s","refresh":"fake"}}' "$$" > "$PI_CODING_AGENT_DIR/auth.json"
`)
	if err := os.Chmod(filepath.Join(bin, "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := runAgent
	t.Cleanup(func() { runAgent = run })
	runAgent = func(_ context.Context, _, _, line string) error {
		words := strings.Fields(line) // /accounts use anthropic NAME
		var saved map[string]any
		if err := json.Unmarshal([]byte(get(t, dir, "accounts.json")), &saved); err != nil {
			return err
		}
		saved["active"] = map[string]string{claude: words[3]}
		login := saved["accounts"].(map[string]any)[claude].(map[string]any)[words[3]]
		accounts, _ := json.Marshal(saved)
		auth, _ := json.Marshal(map[string]any{claude: login})
		put(t, dir, "accounts.json", string(accounts))
		put(t, dir, "auth.json", string(auth))
		return nil
	}
	for _, name := range []string{"first", "second"} {
		var out bytes.Buffer
		if err := Run([]string{"login", claude, name}, &out); err != nil {
			t.Fatal(err)
		}
		p, err := loadProfile(dir)
		if err != nil {
			t.Fatal(err)
		}
		if p.Active[claude] != "first" {
			t.Fatalf("after the login %s, %q is in use", name, p.Active[claude])
		}
		if used := strings.Contains(out.String(), "uses it"); used != (name == "first") {
			t.Errorf("login %s says: %s", name, out.String())
		}
	}
}
