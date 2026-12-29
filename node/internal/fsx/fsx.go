// Package fsx holds the small file-system rules every mm writer follows:
// private directories, atomic 0600 files and one cross-process lock.
package fsx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ErrUnsafe reports a path that exists but is not a plain directory or file.
var ErrUnsafe = errors.New("unsafe Megamind path")

// ProtectDir creates path (and parents) and restricts it to the current user:
// mode 0700 on Unix, an owner-only ACL on Windows. A symlink is refused.
func ProtectDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s", ErrUnsafe, path)
	}
	return restrict(path)
}

// WriteFile atomically replaces path with data, mode 0600: temp file in the
// same directory, fsync, rename. An existing non-regular file is refused.
func WriteFile(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrUnsafe, path)
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil && !isWindows {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	ok = true
	syncDir(dir)
	return nil
}

// Remove deletes path; a missing file is not an error. Windows refuses while
// somebody reads the file, which takes a moment: it is tried for a second.
func Remove(path string) error {
	for wait := 10 * time.Millisecond; ; wait *= 2 {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err == nil || !inUse(err) || wait > 640*time.Millisecond {
			return err
		}
		time.Sleep(wait)
	}
}
