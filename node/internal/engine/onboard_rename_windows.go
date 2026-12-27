package engine

import (
	"errors"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

func onboardRename(from, to string) error {
	src, err := syscall.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	dst, err := syscall.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	// MoveFileW cannot move directories across volumes or replace an existing destination.
	return syscall.MoveFile(src, dst)
}

func onboardIdentity(path string) ([2]uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return [2]uint64{}, err
	}
	defer f.Close()
	var i syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &i); err != nil {
		return [2]uint64{}, err
	}
	return [2]uint64{uint64(i.VolumeSerialNumber), uint64(i.FileIndexHigh)<<32 | uint64(i.FileIndexLow)}, nil
}

var finalOnboardPath = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFinalPathNameByHandleW")

func onboardVolume(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// VOLUME_NAME_GUID identifies mounted volumes even if the drive letter
	// agrees. FILE_NAME_OPENED avoids resolving the on-disk name component.
	const volumeGUID, fileNameOpened = 1, 8
	var buf [256]uint16
	for b := buf[:]; ; {
		n, _, callErr := finalOnboardPath.Call(f.Fd(), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), volumeGUID|fileNameOpened)
		runtime.KeepAlive(b)
		if n == 0 {
			return "", callErr
		}
		if n >= uintptr(len(b)) {
			b = make([]uint16, n+1)
			continue
		}
		volume, _, ok := strings.Cut(syscall.UTF16ToString(b[:n]), `}`)
		if !ok || !strings.HasPrefix(strings.ToLower(volume), `\\?\volume{`) {
			return "", errors.New("cannot identify onboarding volume")
		}
		return volume + "}", nil
	}
}

func onboardRenameReason(err error) string {
	const notSameDevice, sharingViolation, lockViolation = syscall.Errno(17), syscall.Errno(32), syscall.Errno(33)
	switch {
	case errors.Is(err, notSameDevice):
		return crossVolume
	case errors.Is(err, sharingViolation), errors.Is(err, lockViolation), errors.Is(err, syscall.ERROR_ACCESS_DENIED):
		return "folder_in_use"
	default:
		return ""
	}
}

func pinnedOnboardRename(from, to string, expected [2]uint64, override func(string, string) error, _ func(string, string)) (onboardRenameResult, error) {
	id, err := onboardIdentity(from)
	if err != nil || id != expected {
		return onboardRenameResult{outcome: onboardNotRenamed}, changedDuringMove
	}
	if override == nil {
		override = onboardRename
	}
	if err := override(from, to); err != nil {
		return onboardRenameResult{outcome: onboardNotRenamed}, err
	}
	id, err = onboardIdentity(to)
	if err != nil || id != expected {
		return onboardRenameResult{outcome: onboardRenamed}, changedDuringMove
	}
	return onboardRenameResult{outcome: onboardRenamed}, nil
}
