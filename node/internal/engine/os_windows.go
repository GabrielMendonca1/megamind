//go:build windows

package engine

import (
	"os/exec"
	"syscall"
)

const detachedProcess = 0x00000008

// Detach makes cmd outlive this process.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess}
}

// OpenBrowser opens url with the default handler, without a shell.
func OpenBrowser(url string) error {
	return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Start()
}
