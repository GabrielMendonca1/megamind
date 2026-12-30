package engine

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"megamind/node/internal/box"
)

type landCase struct {
	*actCase
	repo, origin, base string
	git                func(...string) string
	a                  TeamAct
}

func newLandCase(t *testing.T) *landCase {
	c := newActCase(t)
	repo, git := c.project()
	l := &landCase{actCase: c, repo: repo, origin: t.TempDir(), git: git}
	git("init", "--bare", "-b", "main", l.origin)
	git("remote", "add", "origin", l.origin)
	l.write("file", "base\n")
	l.base = l.commit("base")
	git("push", "origin", "main")
	git("checkout", "-b", "work")
	l.write("file", "reviewed\n")
	l.a = TeamAct{ID: actID, Team: "hive", Project: "web", Branch: "main", Act: "land", Rev: 3, Commit: l.commit("worker")}
	return l
}

func (l *landCase) write(path, text string) {
	l.t.Helper()
	if err := os.WriteFile(filepath.Join(l.repo, path), []byte(text), 0755); err != nil {
		l.t.Fatal(err)
	}
}

func (l *landCase) commit(message string) string {
	l.git("add", ".")
	l.git("commit", "-m", message)
	return l.git("rev-parse", "HEAD")
}

func (l *landCase) tip() string { return l.git("--git-dir="+l.origin, "rev-parse", "main") }

func signedLand(a TeamAct) TeamAct {
	raw, _ := json.Marshal([]any{"hive_v1", "lumen", "web", "this-device", a.Act, a.Commit, a.Branch, a.Command, a.Web, a.Rev, a.Before, a.Landed})
	a.Digest = fmt.Sprintf("%x", sha256.Sum256(raw))
	return a
}

func (l *landCase) run() {
	l.t.Helper()
	l.start(signedLand(l.a), "")
	l.post("started")
}

func TestLand(t *testing.T) {
	if err := box.Supported(); err != nil {
		t.Skip(err)
	}
	l := newLandCase(t)
	l.git("checkout", "main")
	l.write("new", "upstream")
	main := l.commit("main moved")
	l.git("push", "origin", "main")
	l.git("config", "test.private", "project")
	l.git("config", "--global", "test.private", "person")
	t.Setenv("TEST_LOGIN", "private")
	l.a.Command = `set -e
		test "$(cat new)" = upstream && test "$(cat file)" = reviewed || exit 12
		test -z "$TEST_LOGIN"
		! cat '` + l.repo + `/.git/config' 2>/dev/null || exit 13
		test -z "$(git config test.private)$(git remote)"
		git rev-parse HEAD
		echo changed >file
		git config core.hooksPath .
		echo 'exit 42' >pre-push; chmod +x pre-push`
	l.run()
	push, done := l.post("pushing"), l.post("done")
	if push["before"] != main || push["landed"] != l.tip() || done["landed"] != l.tip() || done["output"] != l.tip() {
		t.Fatalf("bad push %v %v", push, done)
	}
	if l.git("--git-dir="+l.origin, "show", "main:file") != "reviewed" || l.git("rev-parse", "HEAD") != main {
		t.Fatal("check or push changed the wrong files")
	}
	l.notRun()
}

func TestLandInvalid(t *testing.T) {
	l := newLandCase(t)
	for _, change := range []func(*TeamAct){
		func(a *TeamAct) { a.Act = "revert" },
		func(a *TeamAct) { a.Command = "echo hi" },
		func(a *TeamAct) { a.Branch = "other" },
		func(a *TeamAct) { a.Web = true },
		func(a *TeamAct) { a.Rev++ },
		func(a *TeamAct) { a.Commit = l.base },
		func(a *TeamAct) { a.Before = l.base },
		func(a *TeamAct) { a.Landed = l.base },
	} {
		a := signedLand(l.a)
		change(&a)
		l.start(a, "digest_mismatch")
	}
	for _, branch := range []string{"-u", "--mirror", "-f", "main:bad", "../main", ""} {
		a := l.a
		a.Branch = branch
		l.start(signedLand(a), "invalid_request")
	}
	l.notRun()
}

func TestLandRefused(t *testing.T) {
	l := newLandCase(t)
	l.resultStatus.Store(http.StatusConflict)
	l.run()
	l.post("pushing")
	l.post("failed")
	if l.tip() != l.base {
		t.Fatal("pushed without permission")
	}
}
