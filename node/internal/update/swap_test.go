package update

import (
	"os"
	"runtime"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Both file strategies run on every OS: the Windows one only renames, which
// is what a running Windows image allows.
func TestSwapAndRestore(t *testing.T) {
	for _, windows := range []bool{false, true} {
		dir := t.TempDir()
		exe := filepath.Join(dir, "mm")
		if windows {
			exe += ".exe"
		}
		write(t, exe, "v1")
		staged := filepath.Join(dir, ".mm-update-1")
		write(t, staged, "v2")
		prev, err := Swap(exe, staged, windows)
		if err != nil {
			t.Fatal(err)
		}
		if prev != Previous(exe, windows) || read(t, exe) != "v2" || read(t, prev) != "v1" {
			t.Fatalf("windows=%v: exe %q previous %q (%s)", windows, read(t, exe), read(t, prev), prev)
		}
		if _, err := os.Stat(staged); !os.IsNotExist(err) {
			t.Fatal("staged file still there")
		}
		if info, _ := os.Stat(exe); runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0 {
			t.Fatal("new binary is not executable")
		}
		// A second update keeps only the latest previous.
		staged = filepath.Join(dir, ".mm-update-2")
		write(t, staged, "v3")
		if _, err := Swap(exe, staged, windows); err != nil {
			t.Fatal(err)
		}
		if read(t, exe) != "v3" || read(t, prev) != "v2" {
			t.Fatalf("windows=%v second swap: %q %q", windows, read(t, exe), read(t, prev))
		}
		// Roll back: the previous binary is the binary again.
		if err := Restore(exe, prev, windows); err != nil {
			t.Fatal(err)
		}
		if read(t, exe) != "v2" {
			t.Fatalf("windows=%v rollback: %q", windows, read(t, exe))
		}
		if _, err := os.Stat(prev); !os.IsNotExist(err) {
			t.Fatal("previous still there after rollback")
		}
		if err := Restore(exe, prev, windows); err == nil {
			t.Fatal("restored without a previous binary")
		}
		if read(t, exe) != "v2" {
			t.Fatal("a failed restore changed the binary")
		}
		Cleanup(exe)
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".mm-") {
				t.Fatalf("windows=%v: %s left after cleanup", windows, e.Name())
			}
		}
	}
}

// A failed swap leaves the installed binary as it was.
func TestSwapFailureKeepsBinary(t *testing.T) {
	for _, windows := range []bool{false, true} {
		dir := t.TempDir()
		exe := filepath.Join(dir, "mm")
		write(t, exe, "v1")
		if _, err := Swap(exe, filepath.Join(dir, ".mm-update-missing"), windows); err == nil {
			t.Fatal("swapped a missing file")
		}
		if read(t, exe) != "v1" {
			t.Fatalf("windows=%v: binary changed by a failed swap", windows)
		}
	}
}

func TestCleanupKeepsFreshDownloads(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "mm")
	write(t, exe, "v1")
	fresh, stale, aside := filepath.Join(dir, ".mm-update-a"), filepath.Join(dir, ".mm-update-b"), filepath.Join(dir, ".mm-old-c.exe")
	for _, p := range []string{fresh, stale, aside} {
		write(t, p, "x")
	}
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(stale, old, old)
	Cleanup(exe)
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("removed a download in progress")
	}
	for _, p := range []string{stale, aside} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s not cleaned", p)
		}
	}
	if read(t, exe) != "v1" {
		t.Fatal("cleanup touched the binary")
	}
}

func TestProbation(t *testing.T) {
	pending := Marker{From: "0.3.7", To: "0.4.0", Exe: "/x/mm", Previous: "/x/mm.previous"}
	// The new version starts: one more start counted, it runs.
	m, back := Probation(pending, "0.4.0")
	if back || m.Starts != 1 || !m.Pending() {
		t.Fatalf("first start: %+v %v", m, back)
	}
	for range MaxStarts - 1 {
		m, back = Probation(m, "0.4.0")
	}
	if back || m.Starts != MaxStarts {
		t.Fatalf("start %d: %+v %v", MaxStarts, m, back)
	}
	// One start too many: back to the previous binary, never this version again.
	m, back = Probation(m, "0.4.0")
	if !back || m.Pending() || m.Bad != "0.4.0" {
		t.Fatalf("after %d starts: %+v %v", MaxStarts, m, back)
	}
	// The old version runs (the swap never happened or it was rolled back).
	m, back = Probation(pending, "0.3.7")
	if back || m.Pending() {
		t.Fatalf("old version: %+v %v", m, back)
	}
	// Nothing pending: nothing to do; a bad version is remembered.
	m, back = Probation(Marker{Bad: "0.4.0"}, "0.3.7")
	if back || m.Bad != "0.4.0" {
		t.Fatalf("idle: %+v %v", m, back)
	}
}

func TestMarkerRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	if ReadMarker(path) != (Marker{}) {
		t.Fatal("missing marker is not zero")
	}
	m := Marker{From: "0.3.7", To: "0.4.0", Exe: "/x/mm", Previous: "/x/mm.previous", Starts: 2, At: time.Now().UTC().Truncate(time.Second), Bad: "0.3.9"}
	if err := WriteMarker(path, m); err != nil {
		t.Fatal(err)
	}
	if got := ReadMarker(path); got != m {
		t.Fatalf("round trip %+v", got)
	}
	if err := WriteMarker(path, Marker{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("an empty marker stays on disk")
	}
}

func TestSafeToRestart(t *testing.T) {
	if ok, why := SafeToRestart(Activity{}); !ok || why != "" {
		t.Fatalf("idle: %v %q", ok, why)
	}
	for _, c := range []struct {
		a    Activity
		want string
	}{
		{Activity{Deliveries: 1}, "1 delivery in flight"},
		{Activity{OutboxSending: 2}, "2 outbox item being sent"},
		{Activity{Commands: 1}, "1 hub command running"},
		{Activity{Requests: 1}, "1 local request running"},
		{Activity{Login: true}, "sign-in in progress"},
		{Activity{Deliveries: 1, Login: true}, "1 delivery in flight, sign-in in progress"},
	} {
		ok, why := SafeToRestart(c.a)
		if ok || why != c.want {
			t.Errorf("%+v: %v %q, want %q", c.a, ok, why, c.want)
		}
	}
}
