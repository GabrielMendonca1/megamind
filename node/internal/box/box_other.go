//go:build !darwin && (!linux || (!amd64 && !arm64))

package box

import (
	"fmt"
	"os/exec"
	"runtime"
)

func check(bool) error {
	return fmt.Errorf("box isolation is not supported on %s/%s", runtime.GOOS, runtime.GOARCH)
}

func confine(Policy, []string, []string) error { return Supported() }

func prepare(*exec.Cmd, bool) {}
