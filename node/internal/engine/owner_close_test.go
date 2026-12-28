package engine

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"megamind/node/internal/mcp"
)

// The owner's close ends the Agent also when mm did not open it, and never a
// process that only has its number.
func TestOwnerCloseEndsTheirAgentAndNoOther(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("not supported there: says so")
	}
	_, h := signedIn(t, "lumen")
	exe, err := os.Executable()
	must(t, err)
	start := func() (*exec.Cmd, <-chan struct{}) {
		cmd := exec.Command(exe, "-test.run=^TestHeadlessProcessHelper$")
		cmd.Env = append(os.Environ(), "MM_TEST_PROCESS=agent")
		_, err := cmd.StdinPipe() // it lives until this closes
		must(t, err)
		must(t, cmd.Start())
		ended := make(chan struct{})
		go func() { _ = cmd.Wait(); close(ended) }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
		return cmd, ended
	}
	session := func(pid int) *localSessionState {
		id := mcp.NewUUID()
		h.open(t, SessionOpen{ID: id, Harness: "pi", Cwd: t.TempDir(), PID: pid, Label: "in another terminal"})
		h.e.sessions.mu.Lock()
		defer h.e.sessions.mu.Unlock()
		return h.e.sessions.all[id]
	}

	cmd, ended := start()
	if out, code := h.e.personalStop(context.Background(), session(cmd.Process.Pid)); code != "" {
		t.Fatalf("close: %v %s", out, code)
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("closed, and its Agent still runs")
	}

	cmd, ended = start()
	s := session(cmd.Process.Pid)
	h.e.sessions.mu.Lock()
	s.birth = s.knownBirth().Add(-time.Hour) // the process of the session was an older one
	h.e.sessions.mu.Unlock()
	_, _ = h.e.personalStop(context.Background(), s)
	select {
	case <-ended:
		t.Fatal("ended a process that is not the session's")
	case <-time.After(300 * time.Millisecond):
	}
}
