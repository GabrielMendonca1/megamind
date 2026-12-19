package update

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Previous is where the replaced binary is kept, the name the installers
// use: mm.previous, or mm.previous.exe on Windows.
func Previous(exe string, windows bool) string {
	if windows {
		return strings.TrimSuffix(exe, filepath.Ext(exe)) + ".previous.exe"
	}
	return exe + ".previous"
}

// IsWindows selects the Windows file rules for this process.
var IsWindows = runtime.GOOS == "windows"

func asideName(dir string, windows bool) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	name := ".mm-old-" + hex.EncodeToString(b[:])
	if windows {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

// Swap installs staged (a verified file in exe's directory) as exe and keeps
// the old binary as Previous(exe). Readers see the old or the new binary,
// never a partial one.
//
// Elsewhere the old binary is linked (or copied) to the previous name and
// staged replaces exe with one rename. Windows cannot replace or delete a
// running image but can rename it: exe moves aside to the previous name and
// staged takes its place; an old previous still in use (an Agent host runs
// it) moves to a .mm-old-* name that Cleanup removes on a later start.
func Swap(exe, staged string, windows bool) (string, error) {
	prev := Previous(exe, windows)
	dir := filepath.Dir(exe)
	if !windows {
		tmp := filepath.Join(dir, ".mm-prev-"+strings.TrimPrefix(filepath.Base(asideName(dir, false)), ".mm-old-"))
		if err := os.Link(exe, tmp); err != nil {
			if err := copyFile(exe, tmp); err != nil {
				return "", err
			}
		}
		if err := os.Rename(tmp, prev); err != nil {
			os.Remove(tmp)
			return "", err
		}
		if err := os.Rename(staged, exe); err != nil {
			return "", err
		}
		return prev, nil
	}
	if err := os.Remove(prev); err != nil && !errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(prev, asideName(dir, true)); err != nil {
			return "", err
		}
	}
	if err := os.Rename(exe, prev); err != nil {
		return "", err
	}
	if err := os.Rename(staged, exe); err != nil {
		if rerr := os.Rename(prev, exe); rerr != nil {
			return "", fmt.Errorf("%w (and restoring %s: %v)", err, exe, rerr)
		}
		return "", err
	}
	return prev, nil
}

// Restore puts prev back as exe (a failed update). The bad binary may be the
// running process: on Windows it moves aside first.
func Restore(exe, prev string, windows bool) error {
	if _, err := os.Stat(prev); err != nil {
		return err
	}
	if windows {
		if err := os.Rename(exe, asideName(filepath.Dir(exe), true)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Rename(prev, exe)
}

// Cleanup removes what earlier updates left next to exe: binaries moved
// aside (once nothing runs them) and abandoned downloads. Errors are ignored;
// a file still in use is tried again on the next start.
func Cleanup(exe string) {
	dir := filepath.Dir(exe)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		old := strings.HasPrefix(name, ".mm-old-") || strings.HasPrefix(name, ".mm-prev-")
		if !old && strings.HasPrefix(name, ".mm-update-") {
			info, err := e.Info()
			old = err == nil && time.Since(info.ModTime()) > time.Hour
		}
		if old {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

// Marker is state/update.json: an installed update on probation, and the
// version that failed (never installed again).
type Marker struct {
	From     string    `json:"from,omitempty"`
	To       string    `json:"to,omitempty"`
	Exe      string    `json:"exe,omitempty"`
	Previous string    `json:"previous,omitempty"`
	Starts   int       `json:"starts,omitempty"`
	At       time.Time `json:"at,omitzero"`
	Bad      string    `json:"bad,omitempty"`
}

// Pending reports an update waiting for its first healthy start.
func (m Marker) Pending() bool { return m.To != "" }

// ReadMarker returns the marker, or a zero one.
func ReadMarker(path string) Marker {
	var m Marker
	raw, err := os.ReadFile(path)
	if err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	return m
}

// MaxStarts is how many starts a new version gets to pass its health check
// before the previous binary comes back.
const MaxStarts = 3

// Probation decides what a starting daemon of version current does with the
// marker: run (and later commit), or roll back to the previous binary.
func Probation(m Marker, current string) (next Marker, rollback bool) {
	if !m.Pending() {
		return m, false
	}
	if m.To != current {
		// The swap did not happen, or the previous binary already came back.
		return Marker{Bad: m.Bad}, false
	}
	m.Starts++
	if m.Starts > MaxStarts {
		return Marker{Bad: m.To}, true
	}
	return m, false
}

// Activity is what a restart would interrupt.
type Activity struct {
	// Deliveries handed to a session and not yet acknowledged (lease alive).
	Deliveries int
	// OutboxSending is held replies being sent to a hub right now.
	OutboxSending int
	// Commands is hub device commands being executed.
	Commands int
	// Requests is local API calls that change something, still running.
	Requests int
	// Login is a browser sign-in waiting for its callback.
	Login bool
}

// SafeToRestart reports whether the daemon may restart now, or why not.
// Everything else survives a restart: held outbox items and local inboxes
// are on disk, Agent hosts are separate processes, clients reconnect.
func SafeToRestart(a Activity) (bool, string) {
	var why []string
	add := func(n int, what string) {
		if n > 0 {
			why = append(why, fmt.Sprintf("%d %s", n, what))
		}
	}
	add(a.Deliveries, "delivery in flight")
	add(a.OutboxSending, "outbox item being sent")
	add(a.Commands, "hub command running")
	add(a.Requests, "local request running")
	if a.Login {
		why = append(why, "sign-in in progress")
	}
	if len(why) > 0 {
		return false, strings.Join(why, ", ")
	}
	return true, ""
}
