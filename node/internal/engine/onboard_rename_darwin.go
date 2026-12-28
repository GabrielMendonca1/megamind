package engine

import (
	"syscall"
	"unsafe"
)

// lint:testonly the program renames through folders it holds open; tests stand in for it with paths
func onboardRename(from, to string) error { return onboardRenameat(-2, from, -2, to) }

func onboardRenameat(srcDir int, from string, dstDir int, to string) error {
	src, err := syscall.BytePtrFromString(from)
	if err != nil {
		return err
	}
	dst, err := syscall.BytePtrFromString(to)
	if err != nil {
		return err
	}
	// renameatx_np(AT_FDCWD, from, AT_FDCWD, to, RENAME_EXCL).
	const call, exclusive = 488, 0x00000004
	_, _, errno := syscall.Syscall6(call, uintptr(srcDir), uintptr(unsafe.Pointer(src)), uintptr(dstDir), uintptr(unsafe.Pointer(dst)), exclusive, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// Darwin's openat is not exported by the Go syscall package.
func onboardOpenat(dir int, name string) (int, error) {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	const openat = 463
	fd, _, errno := syscall.Syscall6(openat, uintptr(dir), uintptr(unsafe.Pointer(p)), onboardDirFlags, 0, 0, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

// Darwin's fstatat64 is not exported by the Go syscall package.
func onboardFstatat(dir int, name string, st *syscall.Stat_t) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	const fstatat64, noFollow = 470, 0x20
	_, _, errno := syscall.Syscall6(fstatat64, uintptr(dir), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(st)), noFollow, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
