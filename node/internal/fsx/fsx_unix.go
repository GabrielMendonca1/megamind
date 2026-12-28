//go:build !windows

package fsx

import (
	"errors"
	"os"
	"syscall"
)

const isWindows = false

func inUse(error) bool { return false }

func restrict(path string) error { return os.Chmod(path, 0o700) }

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// ErrLocked means another mm process holds the lock.
var ErrLocked = errors.New("another mm process holds the state lock")

// Lock is an exclusive advisory lock held for the life of a file handle.
type Lock struct{ f *os.File }

// TryLock takes the lock at path without waiting.
func TryLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return &Lock{f}, nil
}

// Unlock releases the lock.
func (l *Lock) Unlock() error { return l.f.Close() }
