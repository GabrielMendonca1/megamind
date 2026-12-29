package main

import (
	"errors"
	"os"
	"syscall"
)

// On Windows mm work prints once.
func termSize(*os.File) (width, height int, ok bool) { return 0, 0, false }

func termRaw() (func(), error) { return nil, errors.New("not on Windows") }

func stdinTerminal() bool {
	var mode uint32
	err := syscall.GetConsoleMode(syscall.Handle(os.Stdin.Fd()), &mode)
	return err == nil
}
