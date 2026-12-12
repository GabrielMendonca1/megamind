//go:build !windows

package engine

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

func onboardIdentity(path string) ([2]uint64, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return [2]uint64{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() {
		return [2]uint64{}, errors.New("cannot identify onboarding directory")
	}
	return [2]uint64{uint64(st.Dev), st.Ino}, nil
}

func onboardVolume(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("cannot identify onboarding volume")
	}
	return strconv.FormatUint(uint64(st.Dev), 10), nil
}

func onboardRenameReason(err error) string {
	if errors.Is(err, syscall.EXDEV) {
		return crossVolume
	}
	return ""
}
