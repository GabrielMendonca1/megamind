//go:build !windows

package testclock

import (
	"os"
	"testing"
)

func TestModeHere(t *testing.T) {
	info, err := os.Stat("x")
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(err)
	}
}
