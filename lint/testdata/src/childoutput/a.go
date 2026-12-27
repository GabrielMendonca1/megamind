package childoutput

import (
	"os"
	"os/exec"
)

func lost() {
	cmd := exec.Command("x")
	_ = cmd.Start() // want `nobody sees what cmd says`
}

func kept() {
	cmd := exec.Command("x")
	cmd.Stderr = os.Stderr
	_ = cmd.Start()
	other := exec.Command("y")
	_ = other.Run()
	opener := exec.Command("z")
	// lint:childoutput it only opens a window
	_ = opener.Start()
}
