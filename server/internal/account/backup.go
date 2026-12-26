package account

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A backup is the data folder in one file, made while the server runs. To go
// back, extract it into an empty data folder.

const (
	backupEvery = 24 * time.Hour
	backupRetry = time.Hour
	backupKeep  = 7 // days, and never fewer files than this
	backupName  = "megamind-20060102T150405Z.tar.gz"
)

// backupsMade are the finished backups, oldest first.
func (s *Server) backupsMade() (names []string, newest time.Time) {
	entries, _ := os.ReadDir(s.Backups)
	for _, e := range entries {
		if at, err := time.Parse(backupName, e.Name()); err == nil {
			names, newest = append(names, e.Name()), at
		}
	}
	return names, newest
}

func (s *Server) dueBackup(ctx context.Context) []work {
	now := s.now()
	if s.Backups == "" || now.Unix() < s.backupAfter.Load() {
		return nil
	}
	if _, newest := s.backupsMade(); now.Before(newest.Add(backupEvery)) {
		return nil
	}
	return []work{{"backup", func() {
		if path, err := s.Backup(ctx); err == nil {
			log.Printf("backup: %s", path)
		} else if ctx.Err() == nil {
			s.backupAfter.Store(now.Add(backupRetry).Unix())
			log.Printf("BACKUP FAILED, trying again in %s: %v", backupRetry, err)
		}
	}}}
}

// Backup makes one now, checks its databases and deletes the old ones.
func (s *Server) Backup(ctx context.Context) (string, error) {
	if s.Backups == "" {
		return "", errors.New("backups are off (MEGAMIND_BACKUPS=off)")
	}
	if err := os.MkdirAll(s.Backups, 0o700); err != nil {
		return "", err
	}
	pending, err := os.MkdirTemp(s.Backups, ".pending-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(pending)
	made := filepath.Join(pending, "backup")
	if err := s.writeBackup(ctx, made, filepath.Join(pending, "copy.db")); err != nil {
		return "", err
	}
	path := filepath.Join(s.Backups, s.now().UTC().Format(backupName))
	if err := os.Rename(made, path); err != nil {
		return "", err
	}
	s.forgetBackups()
	return path, nil
}

func (s *Server) forgetBackups() {
	old := s.now().Add(-backupKeep * backupEvery)
	names, _ := s.backupsMade()
	for _, name := range names[:max(0, len(names)-backupKeep)] {
		if at, _ := time.Parse(backupName, name); at.Before(old) {
			os.Remove(filepath.Join(s.Backups, name))
		}
	}
	// What a server that was killed left behind.
	left, _ := filepath.Glob(filepath.Join(s.Backups, ".pending-*"))
	for _, dir := range left {
		if info, err := os.Stat(dir); err == nil && info.ModTime().Before(old) {
			os.RemoveAll(dir)
		}
	}
}

func (s *Server) writeBackup(ctx context.Context, path, scratch string) error {
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	zipped := gzip.NewWriter(out)
	archive := tar.NewWriter(zipped)

	databases, _, err := s.backupFiles()
	if err != nil {
		return err
	}
	// The databases first: a file that a row names is then in the copy too.
	for _, name := range databases {
		if err := copyDatabase(ctx, filepath.Join(s.Data, name), scratch); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if err := errors.Join(addFile(archive, name, scratch), os.Remove(scratch)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	_, files, err := s.backupFiles()
	if err != nil {
		return err
	}
	for _, name := range files {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Expired attachments go away meanwhile.
		if err := addFile(archive, name, filepath.Join(s.Data, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	for _, end := range []func() error{archive.Close, zipped.Close, out.Sync, out.Close} {
		if err := end(); err != nil {
			return err
		}
	}
	return nil
}

// backupFiles lists the data folder without what can be fetched again (mm/)
// and the backups themselves.
func (s *Server) backupFiles() (databases, files []string, err error) {
	is := func(pattern, name string) bool { ok, _ := filepath.Match(pattern, name); return ok }
	data, err := filepath.Abs(s.Data)
	if err != nil {
		return nil, nil, err
	}
	backups, err := filepath.Abs(s.Backups)
	if err != nil {
		return nil, nil, err
	}
	err = filepath.WalkDir(data, func(path string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		name, err := filepath.Rel(data, path)
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
			if path == backups || name == "mm" || is("companies/*/backups", name) {
				return fs.SkipDir
			}
		case !e.Type().IsRegular():
		case name == "server.db" || is("companies/*/*.db", name):
			databases = append(databases, name)
		case is("*.db-*", name) || is("companies/*/*.db-*", name): // inside the copy of the database
		default:
			files = append(files, name)
		}
		return nil
	})
	slices.Sort(databases)
	return databases, files, err
}

// copyDatabase makes a checked copy of a database in use.
func copyDatabase(ctx context.Context, from, to string) error {
	db, err := sql.Open("sqlite", "file:"+from+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, to); err != nil {
		return err
	}
	copied, err := sql.Open("sqlite", "file:"+to+"?mode=ro")
	if err != nil {
		return err
	}
	defer copied.Close()
	var state string
	if err := copied.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&state); err != nil {
		return err
	}
	if state != "ok" {
		return fmt.Errorf("the copy is damaged: %s", strings.TrimSpace(state))
	}
	return nil
}

func addFile(archive *tar.Writer, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := archive.WriteHeader(&tar.Header{Name: filepath.ToSlash(name), Mode: 0o600, Size: info.Size(), ModTime: info.ModTime()}); err != nil {
		return err
	}
	_, err = io.CopyN(archive, f, info.Size())
	return err
}
