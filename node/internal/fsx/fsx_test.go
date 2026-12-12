package fsx

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWriteFileIsAtomicAndPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := ProtectDir(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "f.json")
	for _, body := range []string{"one", "two"} {
		if err := WriteFile(path, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != body {
			t.Fatalf("got %q", got)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left: %v", entries)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Fatalf("file mode %v", info.Mode())
		}
		if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
			t.Fatalf("dir mode %v", info.Mode())
		}
		link := filepath.Join(dir, "link")
		_ = os.Symlink(path, link)
		if err := WriteFile(link, []byte("x")); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("wrote through a symlink: %v", err)
		}
		if err := ProtectDir(link); err == nil {
			t.Fatal("symlink accepted as a directory")
		}
	}
}

func TestLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	first, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	if err := first.Unlock(); err != nil {
		t.Fatal(err)
	}
	again, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = again.Unlock()
}
