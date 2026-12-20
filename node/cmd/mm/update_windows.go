//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"megamind/node/internal/update"
)

const (
	detachedProcess        = 0x00000008
	createNewProcessGroup  = 0x00000200
	createBreakawayFromJob = 0x01000000
)

func spawn(exe string) (*exec.Cmd, error) {
	for _, flags := range []uint32{detachedProcess | createNewProcessGroup | createBreakawayFromJob, detachedProcess | createNewProcessGroup} {
		cmd := exec.Command(exe, os.Args[1:]...)
		if os.Stderr != nil { // the same log, if this daemon has one (not under wscript)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags, HideWindow: true}
		if err := cmd.Start(); err == nil {
			return cmd, nil
		} else if flags&createBreakawayFromJob == 0 {
			return nil, err
		}
		// The job of a scheduled task may refuse breakaway; start inside it.
	}
	return nil, errors.New("unreachable")
}

// relaunch starts exe as a new detached daemon: Windows has no exec. While
// the new version is on probation this process stays to watch it, and puts
// the previous binary back if it exits or hangs before it commits.
func relaunch(u *updater, exe string) error {
	cmd, err := spawn(exe)
	if err != nil {
		return err
	}
	path := markerPath(u.layout)
	if !update.ReadMarker(path).Pending() {
		return nil
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	deadline := time.After(u.cfg.Timing.Probation + 2*time.Minute)
	for {
		select {
		case <-exited:
		case <-deadline:
			_ = cmd.Process.Kill()
			<-exited
		case <-time.After(time.Second):
			if !update.ReadMarker(path).Pending() {
				return nil // committed, or it rolled back by itself
			}
			continue
		}
		m := update.ReadMarker(path)
		if !m.Pending() {
			return nil
		}
		u.logf("mm: update: %s stopped before its health check; back to %s", m.To, m.From)
		if err := update.Restore(m.Exe, m.Previous, true); err != nil {
			return err
		}
		_ = update.WriteMarker(path, update.Marker{Bad: m.To})
		_, err := spawn(m.Exe)
		return err
	}
}
