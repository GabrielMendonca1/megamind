package setup

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// OSFS is the production adapter. Backups are private even when the source
// mode was broader, and files are replaced only after a complete write.
type OSFS struct {
	open func(string) (configReader, error)
}

type configReader interface {
	io.ReadCloser
	Stat() (fs.FileInfo, error)
}

type Snapshot struct {
	Data  []byte
	Mode  fs.FileMode
	Size  int64
	Mtime time.Time
}

func (fsys OSFS) Read(path string) (Snapshot, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Snapshot{}, err
	}
	if !info.Mode().IsRegular() {
		return Snapshot{}, errors.New("config is not a regular file")
	}
	open := fsys.open
	if open == nil {
		open = func(path string) (configReader, error) { return os.Open(path) }
	}
	f, err := open(path)
	if err != nil {
		return Snapshot{}, err
	}
	defer f.Close()
	const maxConfig = 32 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxConfig+1))
	if len(data) > maxConfig {
		return Snapshot{}, errors.New("config is too large")
	}
	if err != nil {
		return Snapshot{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return Snapshot{}, err
	}
	if !os.SameFile(info, after) || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) || int64(len(data)) != after.Size() {
		return Snapshot{}, errConflict
	}
	// The descriptor can still refer to the old file after a client saves
	// by rename. Recheck the pathname after reading the descriptor.
	current, err := os.Lstat(path)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(current, after) || current.Size() != after.Size() || !current.ModTime().Equal(after.ModTime()) {
		return Snapshot{}, errConflict
	}
	return Snapshot{data, info.Mode().Perm(), info.Size(), info.ModTime()}, nil
}
func (OSFS) MkdirAll(path string, mode fs.FileMode) error { return os.MkdirAll(path, mode) }
func (OSFS) Backup(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err = flush(f, data, 0600); err != nil {
		_ = os.Remove(path)
	}
	return err
}
func (OSFS) WriteAtomic(path string, data []byte, mode fs.FileMode, verify func() error) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".mm-setup-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = flush(f, data, mode); err != nil {
		return err
	}
	if err := verify(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func (OSFS) Remove(path string) error { return os.Remove(path) }

func flush(f *os.File, data []byte, mode fs.FileMode) (err error) {
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	return f.Sync()
}
