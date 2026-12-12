package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"runtime"
	"strings"
	"time"

	"megamind/node/internal/fsx"

	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func onboardRepo(t *testing.T, path, remote string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if remote != "" {
		if err := os.WriteFile(filepath.Join(path, ".git", "config"), []byte("[remote \"origin\"]\n url = \""+remote+"\" # origin\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestOnboardRemoteBeforeNameAndMappedFirst(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "site", "title": "Site", "repos": []string{"https://GitHub.com/Org/Site.git"}}}
	h := newHarness(t, s, accA)
	home, err := filepath.EvalSymlinks(h.e.opt.OnboardHome)
	if err != nil {
		t.Fatal(err)
	}
	onboardRepo(t, filepath.Join(home, "site"), "")
	a := onboardRepo(t, filepath.Join(home, "alpha"), "git@GitHub.com:ORG/SITE.git")
	b := onboardRepo(t, filepath.Join(home, "beta"), "https://github.com/org/site")
	h.login()
	p, err := h.e.OnboardPlan(context.Background(), "lumen")
	if err != nil {
		t.Fatal(err)
	}
	matched := p.Companies[0].Matched
	if len(matched) != 1 || matched[0].By != "remote" || matched[0].Folder != a || !reflect.DeepEqual(matched[0].Alternatives, []string{b}) {
		t.Fatalf("matched: %+v", matched)
	}
	if _, err := h.e.MapProject(accA, "lumen", "site", b); err != nil {
		t.Fatal(err)
	}
	p, err = h.e.OnboardPlan(context.Background(), "lumen")
	if err != nil {
		t.Fatal(err)
	}
	matched = p.Companies[0].Matched
	if len(matched) != 1 || matched[0].By != "already_mapped" || matched[0].Folder != b {
		t.Fatalf("matched: %+v", matched)
	}
}

func TestOnboardApplyListedMovesUndoAndStale(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"arca-test"}
	s.Projects["arca-test"] = []map[string]any{
		{"id": "one", "repos": []string{"github.com/org/one"}},
		{"id": "two", "repos": []string{"github.com/org/two"}},
		{"id": "three", "repos": []string{"github.com/org/three"}},
	}
	h := newHarness(t, s, accA)
	home, _ := filepath.EvalSymlinks(h.e.opt.OnboardHome)
	one := onboardRepo(t, filepath.Join(home, "ARCA", "clientes", "one"), "git@github.com:org/one")
	two := onboardRepo(t, filepath.Join(home, "code", "client", "two"), "git@github.com:org/two")
	three := onboardRepo(t, filepath.Join(home, "other", "group", "three"), "git@github.com:org/three")
	target := filepath.Join(home, "ARCA", "client", "two")
	h.login()
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	l := p.Companies[0].Layout
	expected := []OnboardMove{{From: two, To: target}, {From: three, To: filepath.Join(home, "ARCA", "group", "three")}}
	if !l.Spread || !reflect.DeepEqual(l.Moves, expected) {
		t.Fatalf("layout: %+v", l)
	}
	// The in-process caller cannot edit the approved pairs.
	l.Moves[0].To = filepath.Join(home, "unapproved")
	req := OnboardSelection{PlanID: p.ID, Accept: []string{"one", "two"}, Layout: map[string]string{"arca-test": "organize"}}
	res, err := h.e.OnboardApply(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Moved, expected[:1]) || len(res.Applied) != 2 || len(res.Failed) > 0 {
		t.Fatalf("apply: %+v", res)
	}
	again, err := h.e.OnboardApply(ctx, req)
	if err != nil || !reflect.DeepEqual(res, again) {
		t.Fatalf("replay: %+v %v", again, err)
	}
	for _, path := range []string{one, target, three, filepath.Join(h.e.opt.Layout.State, "onboard", p.ID+".json")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	// The durable journal can undo after restart and after editing the repo.
	if err := os.WriteFile(filepath.Join(target, "new-file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	h.e, err = New(h.e.opt)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := h.e.OnboardUndo(p.ID)
	if err != nil || len(restored) != 1 || restored[0] != (OnboardMove{From: target, To: two}) {
		t.Fatalf("undo: %+v %v", restored, err)
	}
	if got := h.e.Companies()[0].Projects["two"]; got != two {
		t.Fatalf("folder left at %q", got)
	}
	if _, err := os.Stat(two); err != nil {
		t.Fatal(err)
	}
	p, err = h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	onboardRepo(t, two, "git@github.com:org/different")
	req.PlanID = p.ID
	if _, err := h.e.OnboardApply(ctx, req); !errors.Is(err, ErrOnboardStale) {
		t.Fatalf("expected stale, got %v", err)
	}
}

func TestOnboardConflictsAndClonePrecedence(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"arca-test", "lumen"}
	s.Projects["arca-test"] = []map[string]any{{"id": "shared", "repos": []string{"github.com/org/shared"}}, {"id": "dup", "source": "github", "repo_keys": []string{"github.com/org/dup"}}}
	s.Projects["lumen"] = []map[string]any{{"id": "also-shared", "repos": []string{"github.com/org/shared"}}}
	h := newHarness(t, s, accA)
	home, _ := filepath.EvalSymlinks(h.e.opt.OnboardHome)
	shared := onboardRepo(t, filepath.Join(home, "shared"), "https://git:secret@github.com/org/shared.git")
	older := onboardRepo(t, filepath.Join(home, "old"), "git@github.com:org/dup")
	newer := onboardRepo(t, filepath.Join(home, "new"), "git@github.com:org/dup")
	foreign := onboardRepo(t, filepath.Join(home, "Lumen", "newest"), "git@github.com:org/dup")
	for i, f := range []string{older, newer, foreign} {
		head := filepath.Join(f, ".git", "HEAD")
		if err := os.WriteFile(head, nil, 0600); err != nil {
			t.Fatal(err)
		}
		tm := time.Unix(int64(10+i), 0)
		if err := os.Chtimes(head, tm, tm); err != nil {
			t.Fatal(err)
		}
	}
	h.login()
	p, err := h.e.OnboardPlan(context.Background(), "arca-test")
	if err != nil {
		t.Fatal(err)
	}
	c := p.Companies[0]
	if len(c.Matched) != 1 || c.Matched[0].Folder != newer || !reflect.DeepEqual(c.Matched[0].Alternatives, []string{older, foreign}) {
		t.Fatalf("matches: %+v", c.Matched)
	}
	if len(c.Missing) != 0 || !reflect.DeepEqual(c.Conflicts, []OnboardConflict{{shared, []string{"arca-test/shared", "lumen/also-shared"}}}) {
		t.Fatalf("company: %+v", c)
	}
}

func TestOnboardCloneFailureIsolated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell executable")
	}
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "bad", "repos": []string{"github.com/org/bad"}}, {"id": "good", "repos": []string{"github.com/org/good"}}, {"id": "optout", "repos": []string{"github.com/org/optout"}}, {"id": "other-host", "repos": []string{"https://git.example.org/org/not-github.git"}}}
	h := newHarness(t, s, accA)
	h.login()
	bin := t.TempDir()
	git := `#!/bin/sh
if [ "$1" = config ]; then
  printf 'fixture-helper\000'
  exit 0
fi
[ "$GIT_CONFIG_NOSYSTEM" = 1 ] || exit 2
[ "$GIT_CONFIG_COUNT" = "" ] || exit 3
/usr/bin/grep -q 'helper = "fixture-helper"' "$GIT_CONFIG_GLOBAL" || exit 4
! /usr/bin/grep -qi 'insteadOf' "$GIT_CONFIG_GLOBAL" || exit 5
[ "$*" = "-c protocol.allow=never -c protocol.https.allow=always -c http.followRedirects=false -c core.hooksPath=/dev/null clone --template= --no-recurse-submodules -- https://github.com/org/good.git ${14}" ] || exit 1
/bin/mkdir -p "${14}/.git"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(git), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.https://not-github.invalid/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/")
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range p.Companies[0].Missing {
		if m.ProjectID == "other-host" && (m.CloneURL != "" || m.Target != "") {
			t.Fatalf("non-GitHub repo offered for clone: %+v", m)
		}
	}
	out, err := h.e.OnboardApply(ctx, OnboardSelection{PlanID: p.ID, Clone: []string{"bad", "good"}})
	if err != nil || !reflect.DeepEqual(out.Cloned, []string{"good"}) || !reflect.DeepEqual(out.Applied, []string{"good"}) || len(out.Failed) != 1 || out.Failed[0].ProjectID != "bad" {
		t.Fatalf("apply: %+v %v", out, err)
	}
	if got := h.e.Companies()[0].Projects; len(got) != 1 || got["good"] == "" {
		t.Fatalf("maps: %v", got)
	}
}

// A virtual wide tree verifies the real 20,000-directory limit without I/O.
type wideOnboardFS struct {
	home    string
	dir     fs.FileInfo
	visited int
}

func (w *wideOnboardFS) Lstat(path string) (fs.FileInfo, error) {
	if path == w.home || (filepath.Dir(path) == w.home && strings.HasPrefix(filepath.Base(path), "dir-")) {
		w.visited++
		return w.dir, nil
	}
	return nil, fs.ErrNotExist
}
func (w *wideOnboardFS) Open(path string) (fs.File, error) {
	d := &wideOnboardDir{info: w.dir}
	if path == w.home {
		d.remaining = 21000
	}
	return d, nil
}

type wideOnboardDir struct {
	fs.File
	info      fs.FileInfo
	remaining int
}

func (d *wideOnboardDir) Close() error { return nil }
func (d *wideOnboardDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if d.remaining == 0 {
		return nil, io.EOF
	}
	var out []fs.DirEntry
	for range min(n, d.remaining) {
		out = append(out, wideDirEntry{fs.FileInfoToDirEntry(d.info), fmt.Sprintf("dir-%d", d.remaining)})
		d.remaining--
	}
	return out, nil
}

type wideDirEntry struct {
	fs.DirEntry
	name string
}

func (e wideDirEntry) Name() string { return e.name }

func TestOnboardLimitsMarkPlanPartial(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	h := newHarness(t, s, accA)
	h.login()
	home, _ := filepath.EvalSymlinks(h.e.opt.OnboardHome)
	dir, err := os.Stat(home)
	if err != nil {
		t.Fatal(err)
	}
	scanner := &wideOnboardFS{home: home, dir: dir}
	h.e.opt.OnboardFS = scanner
	p, err := h.e.OnboardPlan(context.Background(), "")
	if err != nil || !p.Partial || scanner.visited != 20000 {
		t.Fatalf("partial=%t, visited=%d, err=%v", p.Partial, scanner.visited, err)
	}
	scanner.visited = 0
	now := time.Unix(0, 0)
	h.e.opt.Now = func() time.Time { now = now.Add(time.Second); return now }
	p, err = h.e.OnboardPlan(context.Background(), "")
	if err != nil || !p.Partial || scanner.visited >= 20 {
		t.Fatalf("partial=%t, visited=%d, err=%v", p.Partial, scanner.visited, err)
	}
}

func TestOnboardHomeDepthAndExtraRoots(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "depth-four", "repos": []string{"github.com/org/at-four"}}, {"id": "deep", "repos": []string{"github.com/org/deep"}}, {"id": "ignored", "repos": []string{"github.com/org/ignored"}}}
	h := newHarness(t, s, accA)
	home, _ := filepath.EvalSymlinks(h.e.opt.OnboardHome)
	root := filepath.Join(home, "code")
	four := onboardRepo(t, filepath.Join(root, "group", "project", "At-Four"), "")
	deep := onboardRepo(t, filepath.Join(root, "group", "sub", "nested", "deep"), "git@github.com:org/deep")
	for _, skip := range []string{"Library", ".Trash", "node_modules", "vendor", ".megamind-worktrees"} {
		onboardRepo(t, filepath.Join(home, skip, "ignored"), "git@github.com:org/ignored")
	}
	linked := filepath.Join(home, "linked")
	if err := os.Mkdir(linked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: /elsewhere"), 0600); err != nil {
		t.Fatal(err)
	}
	onboardRepo(t, filepath.Join(linked, "ignored"), "git@github.com:org/ignored")
	h.login()
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	c := p.Companies[0]
	if len(c.Matched) != 1 || c.Matched[0].Folder != four || c.Matched[0].By != "name" || c.Layout.Spread {
		t.Fatalf("home plan: %+v", c)
	}
	roots := []string{root}
	if _, err := h.e.SetPrefs(ctx, accA, "lumen", PrefsChange{ScanRoots: &roots}); err != nil {
		t.Fatal(err)
	}
	p, err = h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	c = p.Companies[0]
	if len(c.Matched) != 2 || c.Matched[0].Folder != deep || len(c.Missing) != 1 || c.Missing[0].ProjectID != "ignored" {
		t.Fatalf("extra root plan: %+v", c)
	}
}

func TestOnboardRefusesRunningAgentCwd(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "site", "repos": []string{"github.com/org/site"}}}
	h := newHarness(t, s, accA)
	home, _ := filepath.EvalSymlinks(h.e.opt.OnboardHome)
	repo := onboardRepo(t, filepath.Join(home, "site"), "git@github.com:org/site")
	cwd := filepath.Join(repo, "subfolder")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	h.login()
	// Detached hosts hold their command lock while the Agent is running.
	host := Headless{Layout: h.e.opt.Layout}
	if err := fsx.ProtectDir(host.hosts()); err != nil {
		t.Fatal(err)
	}
	lock, err := fsx.TryLock(host.hostLock("running"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	rec := hostRecord{Version: hostProtocolVersion, CommandID: "running", Token: strings.Repeat("a", 64), Port: 12345, Cwd: cwd, Agent: agentIdentity{PID: 12345, Birth: time.Now()}}
	raw, _ := json.Marshal(rec)
	if err := fsx.WriteFile(host.hostFile("running"), raw); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.e.OnboardApply(ctx, OnboardSelection{PlanID: p.ID, Accept: []string{"site"}, Layout: map[string]string{"lumen": "organize"}})
	if err != nil || len(out.Moved) != 0 || len(out.Applied) != 0 || len(out.Failed) != 1 || !strings.Contains(out.Failed[0].Error, "running Agent") {
		t.Fatalf("apply: %+v %v", out, err)
	}
	if _, err := os.Stat(cwd); err != nil {
		t.Fatal(err)
	}
}

// Virtual volume boundaries exercise planning and apply without mounting disks.
type onboardVolumeFixture struct {
	onboardOS
	other         string
	rename        func(string, string) error
	afterSnapshot func(string, string)
}

func (f onboardVolumeFixture) Volume(path string) (string, error) {
	if _, err := f.Lstat(path); err != nil {
		return "", err
	}
	if within(path, f.other) {
		return "other", nil
	}
	return "home", nil
}
func (f onboardVolumeFixture) Rename(from, to string) error {
	if f.rename != nil {
		return f.rename(from, to)
	}
	return onboardRename(from, to)
}

func (f onboardVolumeFixture) AfterRenameSnapshot(from, to string) {
	if f.afterSnapshot != nil {
		f.afterSnapshot(from, to)
	}
}

func TestOnboardCrossVolumePairsArePreviewedButNeverMoved(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "one", "repos": []string{"github.com/org/one"}}, {"id": "two", "repos": []string{"github.com/org/two"}}}
	h := newHarness(t, s, accA)
	home, _ := filepath.EvalSymlinks(h.e.opt.OnboardHome)
	foreign := filepath.Join(home, "external")
	from := onboardRepo(t, filepath.Join(foreign, "one"), "git@github.com:org/one")
	local := onboardRepo(t, filepath.Join(home, "code", "two"), "git@github.com:org/two")
	h.e.opt.OnboardFS = onboardVolumeFixture{other: foreign, rename: func(src, dst string) error {
		if samePath(src, from) {
			t.Fatal("attempted a cross-volume rename")
		}
		return onboardRename(src, dst)
	}}
	h.login()
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var moves []struct {
		From, To, Reason string
		Movable          *bool
	}
	raw, _ := json.Marshal(p.Companies[0].Layout.Moves)
	if err := json.Unmarshal(raw, &moves); err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, m := range moves {
		if m.From == from && m.To == filepath.Join(p.Companies[0].Base, "one") && m.Movable != nil && !*m.Movable && m.Reason == "cross_volume" {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("cross-volume pair not marked: %s", raw)
	}
	out, err := h.e.OnboardApply(ctx, OnboardSelection{PlanID: p.ID, Accept: []string{"one", "two"}, Layout: map[string]string{"lumen": "organize"}})
	if err != nil || len(out.Moved) != 1 || out.Moved[0].From != local || len(out.Failed) != 1 || out.Failed[0].ProjectID != "one" || !strings.Contains(out.Failed[0].Error, "cross_volume") {
		t.Fatalf("apply: %+v %v", out, err)
	}
	if _, err := os.Stat(from); err != nil {
		t.Fatal(err)
	}
}

func TestOnboardMapDoesNotSucceedWhenStateCannotBeSaved(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	h := newHarness(t, s, accA)
	h.login()
	path := h.e.opt.Layout.StateFile()
	if err := os.Rename(path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.MapProject(accA, "lumen", "site", t.TempDir()); err == nil {
		t.Fatal("map reported success without saving prefs")
	}
	if len(h.e.Companies()[0].Projects) != 0 {
		t.Fatal("unsaved map exposed in company view")
	}
}

func TestOnboardPlanBlocksReposOwnedBySavedAccount(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "site", "repos": []string{"github.com/org/site"}}}
	h := newHarness(t, s, accA)
	repo := onboardRepo(t, filepath.Join(h.e.opt.OnboardHome, "work", "site"), "git@github.com:org/site")
	h.login()
	// Simulate a saved signed-out account, with a legacy case/path spelling.
	h.e.mu.Lock()
	h.e.st.Accounts["other"] = &Account{Prefs: map[string]*Prefs{"lumen": {Projects: map[string]string{"child": filepath.Join(repo, "child")}}}}
	h.e.mu.Unlock()
	p, err := h.e.OnboardPlan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Companies[0].Matched) != 0 {
		t.Fatalf("proposed folder enclosing another account's map: %+v", p.Companies[0].Matched)
	}
}

func TestOnboardCanonicalizesCaseAliasBeforeBuildingMove(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("case-insensitive path spelling")
	}
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "site", "repos": []string{"github.com/org/site"}}, {"id": "other", "repos": []string{"github.com/org/other"}}}
	h := newHarness(t, s, accA)
	home, _ := filepath.EvalSymlinks(h.e.opt.OnboardHome)
	from := onboardRepo(t, filepath.Join(home, "code", "team", "site"), "git@github.com:org/site")
	onboardRepo(t, filepath.Join(home, "other", "other"), "git@github.com:org/other")
	alias := filepath.Join(home, "Code")
	if _, err := os.Stat(alias); err != nil {
		t.Skip("case-sensitive filesystem")
	}
	h.login()
	_, err := h.e.SetOnboardScanRoots([]string{alias})
	if err != nil {
		t.Fatal(err)
	}
	p, err := h.e.OnboardPlan(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	c := p.Companies[0]
	for _, move := range c.Layout.Moves {
		if move.From == from && move.To == filepath.Join(c.Base, "team", "site") {
			return
		}
	}
	t.Fatalf("expected canonical in-base move, got %+v", c.Layout.Moves)
}

func TestOnboardRefusesToMapWhenRenameDestinationIdentityChanges(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "site", "repos": []string{"github.com/org/site"}}}
	h := newHarness(t, s, accA)
	from := onboardRepo(t, filepath.Join(h.e.opt.OnboardHome, "site"), "git@github.com:org/site")
	var replacement [2]uint64
	swap := func(dst string) error {
		if err := os.Rename(dst, dst+".original"); err != nil {
			return err
		}
		if err := os.Mkdir(dst, 0700); err != nil {
			return err
		}
		var err error
		replacement, err = onboardIdentity(dst)
		return err
	}
	h.e.opt.OnboardFS = onboardVolumeFixture{
		rename: func(src, dst string) error {
			if err := onboardRename(src, dst); err != nil {
				return err
			}
			if runtime.GOOS == "windows" {
				return swap(dst)
			}
			return nil
		},
		afterSnapshot: func(_, dst string) {
			if err := swap(dst); err != nil {
				t.Fatal(err)
			}
		},
	}
	h.login()
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.e.OnboardApply(ctx, OnboardSelection{PlanID: p.ID, Accept: []string{"site"}, Layout: map[string]string{"lumen": "organize"}})
	if err != nil || len(out.Moved) != 0 || len(out.Applied) != 0 || len(out.Failed) != 1 || !strings.Contains(out.Failed[0].Error, "changed_during_move") {
		t.Fatalf("applied %s with changed identity: %+v %v", from, out, err)
	}
	pair := p.Companies[0].Layout.Moves[0]
	if id, err := onboardIdentity(pair.To); err != nil || id != replacement {
		t.Fatalf("unrelated destination entry was moved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pair.To+".original", ".git")); err != nil {
		t.Fatalf("planned folder was touched again: %v", err)
	}
	if _, err := os.Lstat(pair.From); !os.IsNotExist(err) {
		t.Fatalf("unrelated entry moved to source: %v", err)
	}
}

func TestOnboardUndoRetriesWhenFolderMapCannotBeSaved(t *testing.T) {
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "site", "repos": []string{"github.com/org/site"}}}
	h := newHarness(t, s, accA)
	from := onboardRepo(t, filepath.Join(h.e.opt.OnboardHome, "site"), "git@github.com:org/site")
	h.login()
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.e.OnboardApply(ctx, OnboardSelection{PlanID: p.ID, Accept: []string{"site"}, Layout: map[string]string{"lumen": "organize"}})
	if err != nil || len(out.Moved) != 1 || len(out.Applied) != 1 {
		t.Fatalf("apply: %+v %v", out, err)
	}
	path := h.e.opt.Layout.StateFile()
	if err := os.Rename(path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.OnboardUndo(p.ID); err == nil {
		t.Fatal("undo silently lost the map update")
	}
	if got := h.e.Companies()[0].Projects["site"]; got != out.Moved[0].To {
		t.Fatalf("unsaved map exposed: %q", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".bak", path); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.OnboardUndo(p.ID); err != nil {
		t.Fatal(err)
	}
	canonical, err := CanonicalFolder(from)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.e.Companies()[0].Projects["site"]; got != canonical {
		t.Fatalf("retry did not restore map: %q", got)
	}
}

func TestOnboardShowsOutsideBasePairAsBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require privileges")
	}
	s := newSite(t)
	s.Members[accA] = []string{"lumen"}
	s.Projects["lumen"] = []map[string]any{{"id": "site", "repos": []string{"github.com/org/site"}}}
	h := newHarness(t, s, accA)
	home, _ := CanonicalFolder(h.e.opt.OnboardHome)
	from := onboardRepo(t, filepath.Join(home, "site"), "git@github.com:org/site")
	base := filepath.Join(home, "Lumen")
	if err := os.Mkdir(base, 0700); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(home, "external")
	if err := os.Mkdir(external, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(base, "site")); err != nil {
		t.Fatal(err)
	}
	h.login()
	ctx := context.Background()
	p, err := h.e.OnboardPlan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	moves := p.Companies[0].Layout.Moves
	if len(moves) != 1 || moves[0].From != from || moves[0].Movable == nil || *moves[0].Movable || moves[0].Reason != "outside_base" {
		t.Fatalf("moves: %+v", moves)
	}
	out, err := h.e.OnboardApply(ctx, OnboardSelection{PlanID: p.ID, Accept: []string{"site"}, Layout: map[string]string{"lumen": "organize"}})
	if err != nil || len(out.Moved) != 0 || len(out.Failed) != 1 || !strings.Contains(out.Failed[0].Error, "outside_base") {
		t.Fatalf("apply: %+v %v", out, err)
	}
}
