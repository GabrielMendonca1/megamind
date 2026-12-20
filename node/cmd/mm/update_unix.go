//go:build !windows

package main

import (
	"os"
	"syscall"
)

// relaunch replaces this process with exe (same PID, arguments and
// environment), so launchd and any parent keep tracking the daemon.
func relaunch(u *updater, exe string) error {
	args := append([]string{exe}, os.Args[1:]...)
	return syscall.Exec(exe, args, os.Environ())
}
