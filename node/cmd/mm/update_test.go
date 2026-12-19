package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/update"
)

// A version that keeps failing to start gives the previous binary back on
// its next start, before it opens anything.
func TestStartRollsBackAfterFailedStarts(t *testing.T) {
	dir := t.TempDir()
	layout := paths.New(filepath.Join(dir, "home"))
	if err := os.MkdirAll(layout.State, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "mm")
	prev := update.Previous(exe, update.IsWindows)
	os.WriteFile(exe, []byte("bad"), 0o755)
	os.WriteFile(prev, []byte("good"), 0o755)
	m := update.Marker{From: "0.3.7", To: engine.Version, Exe: exe, Previous: prev, Starts: update.MaxStarts}
	if err := update.WriteMarker(markerPath(layout), m); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	u := &updater{layout: layout, logf: func(f string, a ...any) { logs.WriteString(f) }}
	if back := u.atStart(); back != exe {
		t.Fatalf("no rollback: %q (%s)", back, logs.String())
	}
	if got, _ := os.ReadFile(exe); string(got) != "good" {
		t.Fatalf("binary after rollback: %q", got)
	}
	if got := update.ReadMarker(markerPath(layout)); got.Pending() || got.Bad != engine.Version {
		t.Fatalf("marker after rollback: %+v", got)
	}
	// The previous version starting next has nothing to do.
	if back := u.atStart(); back != "" {
		t.Fatalf("second start: %q", back)
	}
}

// Under the limit the new version just runs, one start counted.
func TestStartCountsProbation(t *testing.T) {
	layout := paths.New(t.TempDir())
	os.MkdirAll(layout.State, 0o700)
	update.WriteMarker(markerPath(layout), update.Marker{From: "0.3.7", To: engine.Version, Exe: "/nowhere/mm", Previous: "/nowhere/mm.previous"})
	u := &updater{layout: layout, logf: t.Logf}
	if back := u.atStart(); back != "" || !u.probation.Pending() || update.ReadMarker(markerPath(layout)).Starts != 1 {
		t.Fatalf("first start: %q %+v", back, update.ReadMarker(markerPath(layout)))
	}
}

func TestMinVersionChecksAtOnceAndThrottles(t *testing.T) {
	old := engine.Version
	engine.Version = "0.3.7"
	t.Cleanup(func() { engine.Version = old })
	u := &updater{kick: make(chan struct{}, 1), logf: t.Logf, cfg: update.Config{Timing: update.Timing{Every: time.Hour}}}
	u.minVersion("0.3.7")
	u.minVersion("0.3.0")
	if len(u.kick) != 0 {
		t.Fatal("kicked for a minimum this mm meets")
	}
	u.minVersion("0.4.0")
	if len(u.kick) != 1 {
		t.Fatal("no immediate check below the minimum")
	}
	<-u.kick
	u.minVersion("0.4.0")
	if len(u.kick) != 0 {
		t.Fatal("a second answer within the interval checked again")
	}
	u.minVersion("garbage")
	if len(u.kick) != 0 {
		t.Fatal("an invalid minimum triggered a check")
	}
}

func TestUpdateCommandOnDevBuild(t *testing.T) {
	t.Setenv("MEGAMIND_HOME", t.TempDir())
	var out bytes.Buffer
	err := run([]string{"update", "--check"}, &out)
	if err == nil || !strings.Contains(err.Error(), "does not update itself") {
		t.Fatalf("dev build: %v %q", err, out.String())
	}
	if err := run([]string{"update", "now"}, &out); err == nil {
		t.Fatal("accepted an argument")
	}
}
