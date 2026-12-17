//go:build !darwin

// Package localrun implements the local heavy-job slot.
package localrun

import (
	"errors"
	"io"
)

var errUnsupported = errors.New("mm run and mm top are only supported on macOS")

func Command([]string) (int, error) { return 1, errUnsupported }
func Top([]string, io.Writer) error { return errUnsupported }
