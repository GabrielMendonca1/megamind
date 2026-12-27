//go:build !windows

package engine

import (
	"os/exec"
	"runtime"
	"syscall"
)

// Detach makes cmd outlive this process. launchd cleans up the daemon's
// process group when the job exits.
func Detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// OpenBrowser opens url with the desktop's default handler.
func OpenBrowser(url string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	} else if _, err := exec.LookPath(name); err != nil {
		return nil // a server: the person opens the address mm login prints
	}
	return exec.Command(name, url).Start()
}
