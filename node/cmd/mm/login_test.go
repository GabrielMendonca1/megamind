package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/remote"
)

// After mm login the terminal shows a short summary, not the full status
// dump, and an account without a display name has no stray " <".
func TestLoginSummary(t *testing.T) {
	var out bytes.Buffer
	st := engine.StatusView{SignedIn: true, Companies: 3, Account: &remote.Identity{ID: "acc_x", Email: "g@example.com"},
		Streams: map[string]string{"omni": "sse", "arca": "sse", "lumen": "sse"}}
	if err := printSignedIn(&out, st); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"Signed in as g@example.com\n", "Companies: arca, lumen, omni\n", "Next: run mm onboard"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary %q lacks %q", got, want)
		}
	}
	for _, bad := range []string{" <", "Daemon:", "App subscribers"} {
		if strings.Contains(got, bad) {
			t.Fatalf("summary %q contains %q", got, bad)
		}
	}
	out.Reset()
	_ = printStatus(&out, st, false)
	if strings.Contains(out.String(), " <g@example.com>") {
		t.Fatalf("status shows empty name: %q", out.String())
	}
}

// The CLI never turns a still-pending daemon sign-in into a failure.
func TestWaitLoginNeverInventsFailure(t *testing.T) {
	pending := func() (engine.StatusView, error) {
		return engine.StatusView{Login: engine.LoginStatus{State: "pending"}}, nil
	}
	if _, err := waitLogin(pending, time.Millisecond, 20*time.Millisecond); err != errLoginStillPending {
		t.Fatalf("pending past the cap: %v", err)
	}
	n := 0
	later := func() (engine.StatusView, error) {
		n++
		if n < 5 {
			return pending()
		}
		return engine.StatusView{Login: engine.LoginStatus{State: "done"}}, nil
	}
	if _, err := waitLogin(later, time.Millisecond, time.Minute); err != nil {
		t.Fatal(err)
	}
}
