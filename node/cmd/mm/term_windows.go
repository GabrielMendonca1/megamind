package main

import (
	"errors"
	"os"
)

// On Windows mm work prints once.
func termSize(*os.File) (width, height int, ok bool) { return 0, 0, false }

func termRaw() (func(), error) { return nil, errors.New("not on Windows") }
