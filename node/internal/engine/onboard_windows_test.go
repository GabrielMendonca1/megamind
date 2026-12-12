package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestOnboardWindowsProfileSkipsAndCase(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{
		{"id": "local", "repos": []string{"github.com/org/local"}},
		{"id": "ignored", "repos": []string{"github.com/org/ignored"}},
	}
	h := newHarness(t, s, accA)
	profile := h.e.opt.OnboardHome
	// Temp itself can be under the real user's AppData and contain a short
	// path (e.g. RUNNER~1). Exclusions are relative to this test profile.
	t.Setenv("USERPROFILE", profile)
	h.e.opt.OnboardHome = ""
	var extraRoots []string
	for _, p := range []string{"aPPdATA", "OneDrive - Company", filepath.Join("documents", "onedriveBackup"), "Library", ".Trash", "$Recycle.Bin"} {
		extraRoots = append(extraRoots, onboardRepo(t, filepath.Join(profile, p, "ignored"), "git@github.com:org/ignored"))
	}
	visible := onboardRepo(t, filepath.Join(profile, "Projects with spaces", "Local"), "git@github.com:org/local")
	if err := os.WriteFile(filepath.Join(visible, ".git", "config"), []byte("[remote \"origin\"]\r\n  url = git@github.com:org\\local\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Compare to the OS-resolved spelling, not t.TempDir's spelling.
	want, err := filepath.EvalSymlinks(visible)
	if err != nil {
		t.Fatal(err)
	}
	h.login()
	parent := filepath.Dir(visible)
	roots := append(extraRoots, strings.ToUpper(parent))
	// Exercise the actual Windows alias when short names are enabled.
	if short := windowsShortPath(t, parent); short != "" {
		roots = append(roots, short)
	}
	canonical, err := h.e.SetOnboardScanRoots(roots)
	if err != nil {
		t.Fatal(err)
	}
	if len(canonical) != len(extraRoots)+1 || !strings.EqualFold(canonical[len(extraRoots)], filepath.Dir(want)) {
		t.Fatalf("non-canonical or duplicate roots: %v (want %s)", canonical, filepath.Dir(want))
	}
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	c := p.Companies[0]
	if len(c.Matched) != 1 || !strings.EqualFold(c.Matched[0].Folder, want) || len(c.Matched[0].Alternatives) != 0 || len(c.Missing) != 1 || c.Missing[0].ProjectID != "ignored" {
		t.Fatalf("plan: %+v", c)
	}
}

func windowsShortPath(t *testing.T, path string) string {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 32768)
	n, err := syscall.GetShortPathName(p, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return "" // Short-name creation may be disabled on this volume.
	}
	return syscall.UTF16ToString(buf[:n])
}

func TestOnboardWindowsLockedMoveDoesNotBlockOtherMoves(t *testing.T) {
	for _, code := range []syscall.Errno{32, 5} {
		t.Run(code.Error(), func(t *testing.T) {
			s := newSite(t)
			s.Members[accA] = []string{"lumen"}
			s.Projects["lumen"] = []map[string]any{{"id": "locked", "repos": []string{"github.com/org/locked"}}, {"id": "open", "repos": []string{"github.com/org/open"}}}
			h := newHarness(t, s, accA)
			home, _ := filepath.EvalSymlinks(h.e.opt.OnboardHome)
			locked := onboardRepo(t, filepath.Join(home, "a", "locked"), "git@github.com:org/locked")
			open := onboardRepo(t, filepath.Join(home, "b", "open"), "git@github.com:org/open")
			h.e.opt.OnboardFS = onboardVolumeFixture{rename: func(from, to string) error {
				if samePath(from, locked) {
					return &os.LinkError{Op: "rename", Old: from, New: to, Err: code}
				}
				return onboardRename(from, to)
			}}
			h.login()
			ctx := context.Background()
			p, err := h.e.OnboardPlan(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			req := OnboardSelection{PlanID: p.ID, Accept: []string{"locked", "open"}, Layout: map[string]string{"lumen": "organize"}}
			out, err := h.e.OnboardApply(ctx, req)
			if err != nil || len(out.Moved) != 1 || !samePath(out.Moved[0].From, open) || len(out.Failed) != 1 || out.Failed[0].ProjectID != "locked" || !strings.Contains(out.Failed[0].Error, "folder_in_use: "+locked) {
				t.Fatalf("apply: %+v %v", out, err)
			}
			j, err := h.e.readOnboardJournal(p.ID)
			if err != nil || len(j.Moves) != 1 || !samePath(j.Moves[0].From, open) {
				t.Fatalf("journal: %+v %v", j, err)
			}
			if _, err := os.Stat(locked); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOnboardWindowsDriveLetters(t *testing.T) {
	f := onboardVolumeFixture{}
	cross, err := onboardCrossVolume(f, `C:\repo`, `D:\base\repo`)
	if err != nil || !cross {
		t.Fatalf("different drive letters: %v %v", cross, err)
	}
}
