//go:build testing

package megamind_test

import "testing"

func TestHubSendsMinMM(t *testing.T) {
	t.Setenv("MEGAMIND_MM_MIN_VERSION", "0.4.0")
	a := newOmniTestAPI(t)
	if got := a.request("GET", "/api/health", "", nil).Header().Get("Megamind-Min-Mm"); got != "0.4.0" {
		t.Fatalf("Megamind-Min-Mm %q", got)
	}
	t.Setenv("MEGAMIND_MM_MIN_VERSION", "")
	if got := a.request("GET", "/api/health", "", nil).Header().Get("Megamind-Min-Mm"); got != "" {
		t.Fatalf("unset minimum still sent: %q", got)
	}
}
