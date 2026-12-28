//go:build windows

package fsx

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const isWindows = true

var (
	advapi32        = syscall.NewLazyDLL("advapi32.dll")
	convertSDDL     = advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	setFileSecurity = advapi32.NewProc("SetFileSecurityW")
)

const daclSecurityInformation = 0x00000004
const protectedDACLSecurityInformation = 0x80000000

// Replace the entire DACL, including explicit grants left on an existing
// directory. OI/CI propagate the sole user ACE to new files and directories.
func restrict(path string) error {
	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	sid, err := user.User.Sid.String()
	if err != nil {
		return err
	}
	sddl, err := syscall.UTF16PtrFromString("D:P(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return err
	}
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	var descriptor syscall.Handle
	ok, _, callErr := convertSDDL.Call(uintptr(unsafe.Pointer(sddl)), 1, uintptr(unsafe.Pointer(&descriptor)), 0)
	runtime.KeepAlive(sddl)
	runtime.KeepAlive(&descriptor)
	if ok == 0 {
		return fmt.Errorf("create private DACL: %w", callErr)
	}
	defer syscall.LocalFree(descriptor)
	ok, _, callErr = setFileSecurity.Call(uintptr(unsafe.Pointer(name)), daclSecurityInformation|protectedDACLSecurityInformation, uintptr(descriptor))
	runtime.KeepAlive(name)
	if ok == 0 {
		return fmt.Errorf("protect Megamind directory %q: %w", path, callErr)
	}
	return nil
}

func syncDir(string) {}

func inUse(err error) bool { return errors.Is(err, syscall.Errno(32)) } // ERROR_SHARING_VIOLATION

// ErrLocked means another mm process holds the lock.
var ErrLocked = errors.New("another mm process holds the state lock")

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	errLockViolation = syscall.Errno(33) // ERROR_LOCK_VIOLATION
)

const (
	lockfileExclusiveLock   = 0x2
	lockfileFailImmediately = 0x1
)

// Lock is an exclusive lock held for the life of a file handle.
type Lock struct{ f *os.File }

// TryLock takes the lock at path without waiting.
func TryLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	var ol syscall.Overlapped
	r, _, e := procLockFileEx.Call(f.Fd(), lockfileExclusiveLock|lockfileFailImmediately, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	runtime.KeepAlive(&ol)
	if r == 0 {
		_ = f.Close()
		if errors.Is(e, errLockViolation) {
			return nil, ErrLocked
		}
		return nil, e
	}
	return &Lock{f}, nil
}

// Unlock releases the lock.
func (l *Lock) Unlock() error { return l.f.Close() }
