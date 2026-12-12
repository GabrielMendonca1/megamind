//go:build windows

package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/paths"
)

func TestWindowsHeadlessClosesPIDReportedByAgent(t *testing.T) {
	root := t.TempDir()
	shim, script := writeNpmShim(t, root)
	// Stand in for node.exe with a real process that reports its own PID.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "node.exe"), exe, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEGAMIND_AGENT_COMMAND", shim)
	t.Setenv("MEGAMIND_AGENT_ARGS", "")
	t.Setenv("MM_TEST_NODE_SCRIPT", script)
	h := &Headless{Layout: paths.New(root)}
	t.Cleanup(h.Close)
	handle, err := h.Start(Launch{CommandID: "npm", Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	waitFor(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(h.Layout.Logs(), "agent-npm.log"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return pid > 0
	})
	if handle != fmt.Sprintf("headless:%d", pid) {
		t.Fatalf("launch handle %q differs from Agent pid %d", handle, pid)
	}
	if err := (&Headless{Layout: h.Layout}).Stop(context.Background(), pid, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		_, err := os.Stat(filepath.Join(h.Layout.State, "hosts", "npm.json"))
		return os.IsNotExist(err)
	})
}
