package account

import (
	"archive/tar"
	"compress/gzip"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func extract(t *testing.T, archive, to string) (names []string) {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zipped, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	for r := tar.NewReader(zipped); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		put(t, filepath.Join(to, h.Name), string(body))
	}
}

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// A backup of a server in use, extracted into an empty folder, is that server.
func TestBackupComesBack(t *testing.T) {
	f := newFixture(t)
	f.s.Backups = filepath.Join(f.s.Data, "backups")
	ana := f.signIn(t, "ana@example.com")
	f.company(t, "acme", ana, nil)
	f.s.OpenCompanies()
	// A row that is still only in the write-ahead log.
	acme, err := sql.Open("sqlite", "file:"+filepath.Join(f.s.companyDir("acme"), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer acme.Close()
	if _, err := acme.Exec(`CREATE TABLE proof(word TEXT); INSERT INTO proof VALUES('kept')`); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.s.companyDir("acme"), "storage", "c", "r", "notes.db"), "an attachment, not a database")
	put(t, filepath.Join(f.s.companyDir("acme"), "skills", "s", "SKILL.md"), "a skill")
	put(t, filepath.Join(f.s.companyDir("acme"), "backups", "before.zip"), "of the admin page")
	put(t, filepath.Join(f.s.Data, "mm", "latest"), "1.0.0")

	if _, err := f.s.Backup(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(1)
	path, err := f.s.Backup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("a backup has the server's secret and must be private: %v %v", info, err)
	}
	to := t.TempDir()
	for _, name := range extract(t, path, to) {
		if strings.HasPrefix(name, "mm/") || strings.Contains(name, "backups/") || strings.HasSuffix(name, "-wal") {
			t.Errorf("%s is in the backup", name)
		}
	}
	key := f.s.seed
	c := f.s.Config
	c.Data, c.Backups = to, ""
	account := f.accountOf(ana).ID
	f.open(t, c)
	f.s.OpenCompanies()
	if string(f.s.seed) != string(key) || f.accountOf(ana).ID != account || f.s.company("acme") == nil {
		t.Fatal("the server that came back is another one")
	}
	back, err := sql.Open("sqlite", "file:"+filepath.Join(f.s.companyDir("acme"), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	var word string
	if err := back.QueryRow(`SELECT word FROM proof`).Scan(&word); err != nil || word != "kept" {
		t.Fatalf("the last row was lost: %q %v", word, err)
	}
	for name, want := range map[string]string{"storage/c/r/notes.db": "an attachment, not a database", "skills/s/SKILL.md": "a skill"} {
		if got, err := os.ReadFile(filepath.Join(f.s.companyDir("acme"), name)); err != nil || string(got) != want {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
}

// One a day, also over a restart; the last week stays.
func TestBackupEveryDay(t *testing.T) {
	f := newFixture(t)
	if f.s.dueBackup(t.Context()) != nil {
		t.Fatal("a backup without a folder")
	}
	f.s.Backups = t.TempDir()
	put(t, filepath.Join(f.s.Backups, "notes.txt"), "not ours")
	run := func() int {
		due := f.s.dueBackup(t.Context())
		for _, w := range due {
			w.run()
		}
		return len(due)
	}
	first := time.Unix(f.clock.Load(), 0).UTC().Format(backupName)
	for day := range 10 {
		if day == 5 {
			f.restart(t)
		}
		if run() != 1 {
			t.Fatalf("day %d: no backup", day)
		}
		f.clock.Add(int64(23 * time.Hour / time.Second))
		if run() != 0 {
			t.Fatalf("day %d: a second backup", day)
		}
		f.clock.Add(int64(time.Hour / time.Second))
	}
	names, _ := f.s.backupsMade()
	if len(names) != backupKeep && len(names) != backupKeep+1 || names[0] == first {
		t.Fatalf("kept %v", names)
	}
	if _, err := os.Stat(filepath.Join(f.s.Backups, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	// A server that was off for a month keeps what it has.
	f.clock.Add(int64(30 * backupEvery / time.Second))
	run()
	if names, _ := f.s.backupsMade(); len(names) != backupKeep {
		t.Fatalf("after a month: %v", names)
	}
}

// A damaged database gives no backup, deletes none, and is tried again.
func TestBackupOfDamagedDatabase(t *testing.T) {
	f := newFixture(t)
	f.s.Backups = t.TempDir()
	if _, err := f.s.Backup(t.Context()); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(f.s.Data, "companies", "acme", "data.db"), strings.Repeat("not a database ", 1000))
	f.clock.Add(int64(backupEvery / time.Second))
	due := f.s.dueBackup(t.Context())
	if len(due) != 1 {
		t.Fatal("no backup due")
	}
	due[0].run()
	entries, _ := os.ReadDir(f.s.Backups)
	if len(entries) != 1 {
		t.Fatalf("a failed backup left %v", entries)
	}
	if f.s.dueBackup(t.Context()) != nil {
		t.Fatal("tried again at once")
	}
	f.clock.Add(int64(backupRetry / time.Second))
	if len(f.s.dueBackup(t.Context())) != 1 {
		t.Fatal("not tried again")
	}
}
