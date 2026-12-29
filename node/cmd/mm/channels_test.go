package main

import (
	"bytes"
	"errors"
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
	if err := run([]string{"channels", "connect", "gmail", "--client", home}, &out); err == nil || !strings.Contains(err.Error(), "Google desktop app") {
		t.Fatal(err)
	}
}
