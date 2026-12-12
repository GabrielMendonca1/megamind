//go:build !windows

package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/paths"
)

func TestHeadlessStopWrappedAgent(t *testing.T) {
	t.Run("same group", func(t *testing.T) { testHeadlessStopWrappedAgent(t, false) })
	t.Run("escaped group", func(t *testing.T) { testHeadlessStopWrappedAgent(t, true) })
}

func testHeadlessStopWrappedAgent(t *testing.T, escaped bool) {
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEGAMIND_AGENT_COMMAND", exe)
	t.Setenv("MEGAMIND_AGENT_ARGS", "-test.run=^TestHeadlessProcessHelper$")
	t.Setenv("MM_TEST_PROCESS", "wrapper")
	if escaped {
		t.Setenv("MM_TEST_ESCAPE_GROUP", "1")
	}
	layout := paths.New(root)
	launcher := &Headless{Layout: layout}
	t.Cleanup(launcher.Close)
	launch := Launch{CommandID: "wrapped", Cwd: root}
	handle, err := launcher.Start(launch)
	if err != nil {
		t.Fatal(err)
	}
	var wrapper, child int
	if _, err := fmt.Sscanf(handle, "headless:%d", &wrapper); err != nil {
		t.Fatal(err)
	}
	var reportedBirth string
	waitFor(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(layout.Logs(), "agent-wrapped.log"))
		_, err := fmt.Sscanf(string(data), "%d %s", &child, &reportedBirth)
		return err == nil && strings.Contains(string(data), "\n")
	})
	state := func(pid int) string {
		out, _ := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		return strings.TrimSpace(string(out))
	}
	alive := func(pid int) bool {
		s := state(pid)
		return s != "" && !strings.HasPrefix(s, "Z")
	}
	t.Cleanup(func() {
		if alive(child) {
			if p, err := os.FindProcess(child); err == nil {
				_ = p.Kill()
			}
		}
	})
	birth, err := time.Parse(time.RFC3339Nano, reportedBirth)
	if err != nil || child <= 0 || child == wrapper {
		t.Fatalf("expected child identity, got pid=%d birth=%q err=%v", child, reportedBirth, err)
	}
	// Only the existing, detached host owns the processes after adoption.
	restarted := &Headless{Layout: layout}
	if got, err := restarted.Start(launch); err != nil || got != handle {
		t.Fatalf("adopted handle = %q, %v; want %q", got, err, handle)
	}
	if err := restarted.Stop(context.Background(), os.Getpid(), birth); err != ErrNotLaunched {
		t.Fatalf("Stop(unrelated pid) = %v", err)
	}
	if err := restarted.Stop(context.Background(), child, birth.Add(-time.Minute)); err != ErrNotLaunched {
		t.Fatalf("Stop(child, wrong birth) = %v", err)
	}
	if !alive(wrapper) || !alive(child) {
		t.Fatal("refused stops must leave both processes alive")
	}
	if escaped {
		if err := restarted.Stop(context.Background(), child, birth); err != ErrNotLaunched {
			t.Fatalf("Stop(escaped child) = %v, want ErrNotLaunched", err)
		}
		if !alive(wrapper) || !alive(child) {
			t.Fatal("refusing an escaped child must leave both processes alive")
		}
		return
	}
	result := make(chan error, 1)
	go func() { result <- restarted.Stop(context.Background(), child, birth) }()
	// TERM exits the wrapper but not the child. The wrapper must remain an
	// unreaped zombie during that interval, reserving the PGID for SIGKILL.
	pinned := false
	waitFor(t, func() bool {
		pinned = pinned || strings.HasPrefix(state(wrapper), "Z")
		return pinned || !alive(child)
	})
	if err := <-result; err != nil {
		t.Fatalf("Stop(child, reported birth) = %v", err)
	}
	if !pinned {
		t.Error("did not observe the group leader pinned during escalation")
	}
	if alive(child) {
		t.Error("Stop reported success before the child exited")
	}
	waitFor(t, func() bool { return state(wrapper) == "" })
}
