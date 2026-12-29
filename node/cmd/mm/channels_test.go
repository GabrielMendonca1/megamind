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
