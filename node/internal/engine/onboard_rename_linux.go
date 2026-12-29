//go:build linux && (amd64 || arm64)

package engine

import (
	"runtime"
	"syscall"
	"unsafe"
)

// lint:testonly the program renames through folders it holds open; tests stand in for it with paths
func onboardRename(from, to string) error { return onboardRenameat(-100, from, -100, to) }

func onboardRenameat(srcDir int, from string, dstDir int, to string) error {
	src, err := syscall.BytePtrFromString(from)
	if err != nil {
		return err
	}
	dst, err := syscall.BytePtrFromString(to)
	if err != nil {
		return err
	}
	// renameat2(AT_FDCWD, from, AT_FDCWD, to, RENAME_NOREPLACE).
	call := uintptr(316) // amd64
	if runtime.GOARCH == "arm64" {
		call = 276
	}
	const noReplace = 1
	_, _, errno := syscall.Syscall6(call, uintptr(srcDir), uintptr(unsafe.Pointer(src)), uintptr(dstDir), uintptr(unsafe.Pointer(dst)), noReplace, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func onboardOpenat(dir int, name string) (int, error) {
	return syscall.Openat(dir, name, onboardDirFlags, 0)
}

func onboardFstatat(dir int, name string, st *syscall.Stat_t) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	call := uintptr(262) // newfstatat on amd64
	if runtime.GOARCH == "arm64" {
		call = 79
	} // fstatat on arm64
	const noFollow = 0x100
	_, _, errno := syscall.Syscall6(call, uintptr(dir), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(st)), noFollow, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
