package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
)

func TestOnboardConfirmationPreviewsMovesAndClonesAreOptIn(t *testing.T) {
	p := engine.OnboardPlan{ID: "test", Companies: []engine.OnboardCompany{{Slug: "arca", Name: "ARCA", Matched: []engine.OnboardMatch{{ProjectID: "one", Folder: "/code/team/one", By: "remote"}}, Layout: engine.OnboardLayout{Choices: []string{"keep", "organize"}, Moves: []engine.OnboardMove{{From: "/code/team/one", To: "/ARCA/team/one"}}}, Missing: []engine.OnboardMissing{{ProjectID: "two", CloneURL: "https://github.com/org/two", Target: "/ARCA/two"}}}}}
	var out bytes.Buffer
	selection, ok, err := confirmOnboard(p, false, strings.NewReader("Y\n"), &out)
	if err != nil || !ok || len(selection.Accept) != 1 || len(selection.Clone) != 0 || selection.Layout["arca"] != "organize" {
		t.Fatalf("selection: %+v %v %v", selection, ok, err)
	}
	text := out.String()
	move := strings.Index(text, `"/code/team/one" → "/ARCA/team/one"`)
	if move < 0 || strings.Index(text, "[Y/n") < move {
		t.Fatalf("no preview before approval: %s", text)
	}
	selection, ok, err = confirmOnboard(p, false, strings.NewReader("k arca/two\n"), &out)
	if err != nil || !ok || len(selection.Clone) != 1 || selection.Clone[0] != "arca/two" || selection.Layout["arca"] != "keep" {
		t.Fatalf("selection: %+v %v %v", selection, ok, err)
	}
	_, ok, err = confirmOnboard(p, false, strings.NewReader(""), &out)
	if ok || err != nil {
		t.Fatalf("EOF approved a plan: %v %v", ok, err)
	}
}

func TestOnboardScanRootFlagPersists(t *testing.T) {
	t.Setenv("MEGAMIND_VAULT", "file")
	layout := paths.New(t.TempDir())
	root := t.TempDir()
	var out bytes.Buffer
	if err := onboard(layout, []string{"--scan-root", root, "--json"}, strings.NewReader(""), &out, &out); err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(engine.Options{Layout: layout})
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.OnboardScanRoots(); len(got) != 1 || got[0] != canonical {
		t.Fatalf("persisted roots: %v", got)
	}
}

func TestOnboardDryRunWithoutDaemonDoesNotCreateRoot(t *testing.T) {
	t.Setenv("MEGAMIND_VAULT", "file")
	home := t.TempDir()
	root := filepath.Join(home, "new-root")
	var out bytes.Buffer
	err := onboard(paths.New(root), []string{"--dry-run"}, strings.NewReader("Y\n"), &out, &out)
	if err == nil || !strings.Contains(err.Error(), "running daemon") {
		t.Fatalf("dry-run without daemon: %v", err)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("changed filesystem: %v, %v", entries, err)
	}
}
