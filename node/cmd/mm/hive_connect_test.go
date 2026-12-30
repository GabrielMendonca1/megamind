package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"megamind/node/internal/channels"
	"megamind/node/internal/paths"
)

func TestHiveConnect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixtures")
	}
	home := t.TempDir()
	for _, k := range []string{"PATH", "HOME", "PI_CODING_AGENT_DIR"} {
		t.Setenv(k, home)
	}
	must(t, os.WriteFile(filepath.Join(home, "gh"), []byte(`#!/bin/sh
echo "$*" >> "$HOME/gh-log"
case "$2" in status) test -f "$HOME/gh-ok";; login) echo 'device code';; setup-git) >"$HOME/gh-ok";; esac
`), 0700))
	must(t, os.WriteFile(filepath.Join(home, "agent"), []byte(`#!/bin/sh
echo "$*" >> "$HOME/agent-log"
# Stop before changing accounts.
exit 1
`), 0700))
	must(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"anthropic":{"type":"oauth","access":"secret"}}`), 0600))
	var out bytes.Buffer
	c := channels.Client{Layout: paths.New(home)}
	must(t, channelsMenu(t.Context(), c, typed("git\r|claude\r|company\r|chatgpt\r|company\r|\x1b", &out), &out, true))
	for _, want := range []string{"GitHub     not connected", "Claude     connected", "ChatGPT    not connected", "WhatsApp   not connected", "Gmail      not connected", "device code", "GitHub     connected"} {
		if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "secret") {
			t.Fatal(out.String())
		}
	}
	for file, want := range map[string]string{"gh-log": "auth login --hostname github.com --git-protocol https --web\nauth setup-git", "agent-log": "auth login anthropic --no-browser\nauth login openai-codex --no-browser"} {
		got, err := os.ReadFile(filepath.Join(home, file))
		if err != nil || !strings.Contains(string(got), want) {
			t.Fatal(file, string(got), err)
		}
	}
}
