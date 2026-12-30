package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"megamind/node/internal/engine"
)

func TestChannelsStayOnThisComputer(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "MEGAMIND_HOME", "PATH"} {
		t.Setenv(name, home)
	}
	t.Setenv("MEGAMIND_ACCOUNT", "")
	personTerminal(t, true)
	var out bytes.Buffer
	must(t, run([]string{"channels"}, &out))
	if !strings.Contains(out.String(), "WhatsApp: not connected") {
		t.Fatal(out.String())
	}
	t.Setenv("MEGAMIND_ACCOUNT", "another")
	if err := run([]string{"channels"}, &out); !errors.Is(err, engine.ErrAccountChanged) {
		t.Fatal(err)
	}
}

func TestChannelsGmailDesktopFile(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "MEGAMIND_HOME", "PATH"} {
		t.Setenv(name, home)
	}
	t.Setenv("MEGAMIND_ACCOUNT", "")
	t.Setenv("MEGAMIND_VAULT", "file")
	var out bytes.Buffer
	must(t, run([]string{"channels", "--help"}, &out))
	if !strings.Contains(out.String(), "mm channels connect gmail --client FILE") {
		t.Fatal(out.String())
	}
	personTerminal(t, true)
	if err := run([]string{"channels", "connect", "gmail", "--client", home}, &out); err == nil || !strings.Contains(err.Error(), "Google desktop app") {
		t.Fatal(err)
	}
}

// An Agent runs commands too, and what it prints is in its transcript. The list
// has the number and name of every chat, also of other projects.
func TestChannelsAreNotForAnAgentsShell(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "MEGAMIND_HOME", "PATH"} {
		t.Setenv(name, home)
	}
	t.Setenv("MEGAMIND_ACCOUNT", "")
	t.Setenv("MEGAMIND_VAULT", "file")
	dir := filepath.Join(home, "mm", "channels", "local", "whatsapp")
	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "allowed.json"), []byte(`[{"project":{"key":"site"},"chat":{"id":"5511991234567@s.whatsapp.net","name":"Private customer"}}]`), 0o600))
	const wacli = "#!/bin/sh\necho '{\"success\":true,\"data\":{\"authenticated\":true}}'\n"
	must(t, os.WriteFile(filepath.Join(home, "wacli"), []byte(wacli), 0o700))
	commands := [][]string{{"hive", "connect"}, {"channels"}, {"channels", "deny", "whatsapp", "Private customer"}, {"channels", "disconnect", "whatsapp"}, {"channels", "allow", "whatsapp", "x", "--project", "site"}}
	refused := func(why string) {
		t.Helper()
		for _, args := range commands {
			var out bytes.Buffer
			if err := run(args, &out); err == nil || !strings.Contains(err.Error(), "yourself in a terminal") || out.Len() > 0 {
				t.Errorf("%s, %v: %v, printed %q", why, args, err, out.String())
			}
		}
	}
	personTerminal(t, false)
	refused("no terminal")
	personTerminal(t, true)
	for _, mark := range []string{"PI_SESSION_ID", "CLAUDECODE", "GEMINI_CLI", "CODEX_THREAD_ID"} {
		t.Setenv(mark, "1")
		refused(mark) // some give their shell a terminal
		t.Setenv(mark, "")
	}
	if runtime.GOOS == "windows" {
		return // the wacli above is a shell script
	}
	var out bytes.Buffer
	must(t, run([]string{"channels"}, &out))
	if !strings.Contains(out.String(), "Private customer") {
		t.Fatal(out.String())
	}
}

// personTerminal says whether a person's terminal is there, and no Agent.
func personTerminal(t *testing.T, there bool) {
	t.Helper()
	was := inputTerminal
	inputTerminal = func() bool { return there }
	t.Cleanup(func() { inputTerminal = was })
	for _, mark := range agentShells {
		t.Setenv(mark, "")
	}
}
