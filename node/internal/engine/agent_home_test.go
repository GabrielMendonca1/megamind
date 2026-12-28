package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"megamind/node/internal/paths"
)

// last is the value a program sees: the last of a name wins.
func last(env []string, name string) (value string, found bool) {
	for _, v := range env {
		if k, rest, _ := strings.Cut(v, "="); k == name {
			value, found = rest, true
		}
	}
	return value, found
}

// The Agent reads its accounts, skills and sessions from the home it is
// given. mm with a root of its own (a persona) must never give it the
// person's, in either name a system has for it; mm at home changes nothing.
func TestAgentGetsTheHomeOfItsRoot(t *testing.T) {
	person, persona := t.TempDir(), t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE"} {
		t.Setenv(name, person)
	}
	own, err := os.UserHomeDir()
	must(t, err)
	for home, want := range map[string]string{persona: persona, person: own} {
		h := &Headless{Layout: paths.New(filepath.Join(home, ".config", "megamind"))}
		for _, l := range []Launch{{CommandID: "abc", Operator: true}, {CommandID: "abc"}} {
			env := h.agentEnv(l)
			seen := 0
			for _, name := range []string{"HOME", "USERPROFILE"} {
				if got, ok := last(env, name); ok {
					seen++
					if got != want {
						t.Errorf("root in %s: %s=%s, want %s", home, name, got, want)
					}
				}
			}
			if seen == 0 {
				t.Errorf("root in %s: no home at all", home)
			}
		}
	}
}
