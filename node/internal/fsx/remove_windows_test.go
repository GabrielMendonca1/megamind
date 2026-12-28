package fsx

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Somebody who reads the file for a moment does not keep it on the disk.
func TestRemoveWaitsForAReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "company.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(200 * time.Millisecond); _ = reader.Close() }()
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
