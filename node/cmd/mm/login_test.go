package main

import (
	"bytes"
	"context"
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
	printSignedIn(&out, st)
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
	printStatus(&out, st, false)
	if strings.Contains(out.String(), " <g@example.com>") {
		t.Fatalf("status shows empty name: %q", out.String())
	}
}

// The CLI never turns a still-pending daemon sign-in into a failure.
func TestWaitLoginNeverInventsFailure(t *testing.T) {
	pending := func() (engine.StatusView, error) {
		return engine.StatusView{Login: engine.LoginStatus{State: "pending"}}, nil
	}
	if _, err := waitLogin(t.Context(), pending, time.Millisecond, 20*time.Millisecond); err != errLoginStillPending {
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
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := waitLogin(gone, pending, time.Hour, time.Hour); err != context.Canceled {
		t.Error("a person cannot leave", err)
	}
	if _, err := waitLogin(t.Context(), later, time.Millisecond, time.Minute); err != nil {
		t.Fatal(err)
	}
}

// On a server the browser runs on another computer: it needs the port.
func TestAnnounceOverSSH(t *testing.T) {
	url := "https://mm.test/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A41234%2Fcallback&state=x"
	for _, ssh := range []string{"", "10.0.0.1 1 10.0.0.2 22"} {
		t.Setenv("SSH_CONNECTION", ssh)
		var out strings.Builder
		announce(&out, url, ssh == "")
		if !strings.Contains(out.String(), url) || strings.Contains(out.String(), "ssh -N -L 41234:127.0.0.1:41234") != (ssh != "") {
			t.Errorf("SSH_CONNECTION=%q: %s", ssh, out.String())
		}
	}
}

func TestTunnelOnVM(t *testing.T) {
	t.Setenv("SUDO_USER", "admin")
	t.Setenv("SSH_CONNECTION", "10.0.0.1 1000 10.0.0.2 2222")
	var out strings.Builder
	tunnel(&out, "https://example.org/?redirect_uri=http%3A%2F%2F127.0.0.1%3A41234%2Fcallback")
	if !strings.Contains(out.String(), "ssh -N -L 41234:127.0.0.1:41234 -p 2222 admin@10.0.0.2") {
		t.Fatal(out.String())
	}
}
