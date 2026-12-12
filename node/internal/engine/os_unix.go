//go:build !windows

package engine

import (
	"os/exec"
	"runtime"
	"syscall"
)

// launchd cleans up the daemon's process group when the job exits.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// OpenBrowser opens url with the desktop's default handler.
func OpenBrowser(url string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, url).Start()
}
