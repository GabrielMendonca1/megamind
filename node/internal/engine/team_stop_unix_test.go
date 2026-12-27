//go:build !windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Stop ends what a command left in the background, and nothing that only has the
// number of one of its groups.
func TestTeamStopEndsTheBackground(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	begin := func(script string) (int, *exec.Cmd) {
		cmd := exec.Command("/bin/sh", "-c", script)
		groupAgent(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
		return cmd.Process.Pid, cmd
	}
	left, shell := begin("sleep 300 &")
	_ = shell.Wait()
	mine, _ := begin("sleep 300")
	other, _ := begin("sleep 300")
	now := time.Now().UnixMilli()
	groups := fmt.Sprintf("%d %d\n%d %d\n%d %d\nnot a line\n1 1\n", left, now, mine, now, other, now-3600_000)
	if err := os.WriteFile(filepath.Join(r.Dir, "groups"), []byte(groups), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, failed := c.e.TeamsStop(context.Background()); len(failed) > 0 && failed["@fixers"] != "" {
		t.Fatal(failed)
	}
	// lint:testclock the signal reaches the group; a longer wait would only hide a slow stop
	time.Sleep(200 * time.Millisecond)
	if syscall.Kill(-left, 0) == nil {
		t.Error("the background goes on")
	}
	if _, err := lookupProcess(context.Background(), mine); !errors.Is(err, os.ErrProcessDone) {
		t.Error("a command goes on", err)
	}
	if syscall.Kill(other, 0) != nil {
		t.Error("a process of somebody else was killed")
	}
}
