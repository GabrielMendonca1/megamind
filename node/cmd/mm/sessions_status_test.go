package main

import (
	"bytes"
	"strings"
	"testing"

	"megamind/node/internal/engine"
)

// mm status counts what the Desktop shows apart from the rest.
func TestStatusSplitsDesktopSessions(t *testing.T) {
	list := engine.LocalSessionList{Items: []engine.LocalSession{
		{ID: "a", Label: "pi · site", Visibility: engine.VisibilityDesk, Terminal: "t1", OpenedBy: "person", Activity: "working"},
		{ID: "b", Label: "review", Visibility: engine.VisibilityDesk, Terminal: "t2", OpenedBy: "session", Origin: "a", Depth: 1, Activity: "done"},
		{ID: "c", Label: "pi · toy", Visibility: engine.VisibilityOther, OpenedBy: "session", Origin: "a", Depth: 1, Activity: "idle"},
		{ID: "d", Label: "pi · iterm", Visibility: engine.VisibilityOther, OpenedBy: "person", Activity: "idle"},
		{ID: "e", Label: "pi · gone", Visibility: engine.VisibilityOther, OpenedBy: "session", Activity: "idle"},
	}}
	var out bytes.Buffer
	printSessions(&out, list)
	desk, outside, ok := strings.Cut(out.String(), "Outside the Desktop: 3 (0 in background, 3 in other terminals or apps)\n")
	if !ok || !strings.HasPrefix(desk, "In the Desktop: 2\n") || strings.Contains(out.String(), "5") {
		t.Fatalf("status:\n%s", out.String())
	}
	for _, want := range []string{"\n  pi · site ", "\n    review "} {
		if !strings.Contains(desk, want) {
			t.Errorf("Desktop group lacks %q:\n%s", want, desk)
		}
	}
	for _, want := range []string{"  pi · toy", "opened by session pi · site", "opened by you", "opened by an agent"} {
		if !strings.Contains(outside, want) {
			t.Errorf("outside group lacks %q:\n%s", want, outside)
		}
	}
	if strings.Contains(outside, "    pi") || strings.Contains(desk, "iterm") {
		t.Errorf("groups mixed:\n%s", out.String())
	}
}
