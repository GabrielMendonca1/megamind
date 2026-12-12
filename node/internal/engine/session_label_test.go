package engine

import "testing"

// Sessions without a label are named by harness plus project or folder, so
// local lists are readable (Agent e2e 2026-12-05: every label was "pi").
func TestDefaultSessionLabel(t *testing.T) {
	for _, tc := range []struct{ harness, project, cwd, want string }{
		{"pi", "site", "/w/site/sub", "pi · site"},
		{"claude-code", "", "/Users/biel/Projects/megamind", "claude-code · megamind"},
		{"codex", "", "/", "codex"},
	} {
		if got := defaultSessionLabel(tc.harness, tc.project, tc.cwd); got != tc.want {
			t.Fatalf("%+v: got %q", tc, got)
		}
	}
}
