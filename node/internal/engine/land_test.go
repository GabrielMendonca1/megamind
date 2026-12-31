package engine

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"megamind/node/internal/box"
	"megamind/node/internal/paths"
	"megamind/node/internal/vault"
)

type landCase struct {
	*actCase
	repo, origin, base string
	git                func(...string) string
	a                  TeamAct
}

func newLandCase(t *testing.T) *landCase {
	c := newActCase(t)
	c.e.noteFeatures(accA, "lumen", map[string]any{"features": []any{"hive_v1"}})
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
	raw, _ := json.Marshal([]string{"lumen", "web", "this-device", a.Commit, a.Command, a.Act, a.Branch, fmt.Sprint(a.Web), fmt.Sprint(a.Rev), a.Before, a.Landed, fmt.Sprint(a.Live)})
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
		test ! -e .git/objects/info/alternates
		test "$(git rev-list --count HEAD)" = 1
		git rev-parse HEAD
		echo changed >file
		git config core.hooksPath .
		echo 'exit 42' >pre-push; chmod +x pre-push`
	l.run()
	push, done := l.post("pushing"), l.post("done")
	if push["before"] != main || push["landed"] != l.tip() || len(done) != 3 || done["output"] != l.tip() {
		t.Fatalf("bad push %v %v", push, done)
	}
	if l.git("--git-dir="+l.origin, "show", "main:file") != "reviewed" || l.git("rev-parse", "HEAD") != main {
		t.Fatal("check or push changed the wrong files")
	}
	if l.git("--git-dir="+l.origin, "rev-list", "--parents", "-1", "main") != l.tip()+" "+main {
		t.Fatal("not one commit on the tip")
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
		func(a *TeamAct) { a.Live = true },
		func(a *TeamAct) { a.Rev++ },
		func(a *TeamAct) { a.Commit = l.base },
		func(a *TeamAct) { a.Before = l.base },
		func(a *TeamAct) { a.Landed = l.base },
	} {
		a := signedLand(l.a)
		change(&a)
		l.start(a, "digest_mismatch")
	}
	web := l.a
	web.Web, web.Command = true, "run_everything_online"
	l.start(signedLand(web), "invalid_request")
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
	l.notRun()
	if l.tip() != l.base {
		t.Fatal("pushed without permission")
	}
}

func (l *landCase) failed(reason string) {
	l.t.Helper()
	before := l.tip()
	l.run()
	body := l.post("failed")
	if !strings.Contains(body["output"].(string), reason) || l.tip() != before {
		l.t.Fatalf("expected %q and no push: %v", reason, body)
	}
	l.notRun()
}

func TestLandHistory(t *testing.T) {
	t.Run("unreachable", func(t *testing.T) {
		l := newLandCase(t)
		l.git("remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing"))
		l.failed("fetch")
	})
	t.Run("wrong default", func(t *testing.T) {
		l := newLandCase(t)
		l.git("--git-dir="+l.origin, "symbolic-ref", "HEAD", "refs/heads/release")
		l.failed("default")
	})
	t.Run("other push target", func(t *testing.T) {
		l := newLandCase(t)
		l.git("remote", "set-url", "--push", "origin", t.TempDir())
		l.failed("one origin")
	})
	t.Run("force moved", func(t *testing.T) {
		l := newLandCase(t)
		l.git("checkout", "main")
		l.write("other", "first")
		l.commit("first")
		l.git("push", "origin", "main")
		l.git("--git-dir="+l.origin, "update-ref", "refs/heads/main", l.base)
		l.failed("rewritten")
	})
	t.Run("unknown parent", func(t *testing.T) {
		l := newLandCase(t)
		l.write("more", "work")
		l.a.Commit = l.commit("not based on main")
		l.failed("history")
	})
	t.Run("merge", func(t *testing.T) {
		l := newLandCase(t)
		l.git("checkout", "main")
		l.git("merge", "--no-ff", "work", "-m", "merge")
		l.a.Commit = l.git("rev-parse", "HEAD")
		l.failed("merges")
	})
	t.Run("empty", func(t *testing.T) {
		l := newLandCase(t)
		l.git("push", "origin", "work:main")
		l.failed("Nothing changed")
	})
	t.Run("no concurrent landing", func(t *testing.T) {
		l := newLandCase(t)
		lock, err := lockLanding(l.repo)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		l.failed("lock")
	})
}

func TestLandConflict(t *testing.T) {
	l := newLandCase(t)
	l.git("checkout", "main")
	l.write("file", "upstream\n")
	l.write(".gitattributes", "file merge=union\n")
	l.commit("conflict")
	l.git("push", "origin", "main")
	l.failed("Conflict in:\nfile")
}

func TestLandGitIsolation(t *testing.T) {
	if err := box.Supported(); err != nil {
		t.Skip(err)
	}
	l := newLandCase(t)
	l.write(".gitattributes", "file filter=surprise eol=crlf\n")
	l.write(".gitmodules", "[submodule \"bad\"]\n\tpath = bad\n\turl = ext::false\n")
	for _, hook := range []string{"pre-push", "post-checkout", "post-commit", "reference-transaction"} {
		l.write(hook, "#!/bin/sh\ntouch '"+l.marker+"'\nexit 1\n")
	}
	l.git("add", ".")
	l.git("update-index", "--add", "--cacheinfo", "160000,"+l.base+",bad")
	l.git("commit", "-m", "fixup! worker")
	l.a.Commit = l.git("rev-parse", "HEAD")
	l.git("update-ref", "refs/megamind/base/"+l.a.Commit, l.base)
	l.git("checkout", "main")
	l.write("new", "main advanced")
	l.commit("upstream")
	l.git("push", "origin", "main")
	l.write(".git/hooks/pre-push", "#!/bin/sh\ntouch '"+l.marker+"'\nexit 1\n")
	l.git("config", "core.hooksPath", filepath.Join(l.repo, ".git/hooks"))
	l.git("config", "--global", "core.hooksPath", ".")
	l.git("config", "--global", "commit.gpgSign", "true")
	l.git("config", "--global", "push.gpgSign", "true")
	l.git("config", "--global", "submodule.recurse", "true")
	for _, key := range []string{"smudge", "clean"} {
		l.git("config", "--global", "filter.surprise."+key, "touch '"+l.marker+"'; cat")
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.hooksPath")
	t.Setenv("GIT_CONFIG_VALUE_0", l.repo)
	l.a.Command = `test "$(cat file)" = reviewed && test ! -e bad/.git`
	l.run()
	push := l.post("pushing")
	l.post("done")
	if l.git("--git-dir="+l.origin, "rev-parse", "main^") != push["before"] {
		t.Fatal("not one commit")
	}
	l.notRun()
}

// The commit has the title of the work, the subjects of its commits and their author.
func TestLandMessage(t *testing.T) {
	l := newLandCase(t)
	l.write("more", "x")
	l.git("add", ".")
	l.git("-c", "user.name=@w-second", "-c", "user.email=second@teams.invalid", "commit", "--date=2026-01-02T03:04:05+0200", "-m", "second step\n\nnot this")
	l.a.Commit, l.a.Title = l.git("rev-parse", "HEAD"), "Totals are\n right"
	l.git("update-ref", "refs/megamind/base/"+l.a.Commit, l.base)
	l.run()
	l.post("pushing")
	l.post("done")
	got := l.git("--git-dir="+l.origin, "log", "-1", "--format=%an %ae %aI %cn%n%B", "main")
	if got != "@w-second second@teams.invalid 2026-01-02T03:04:05+02:00 Megamind\nTotals are right\n\n* worker\n* second step" {
		t.Fatal(got)
	}
}

// What the work tried and dropped again is not part of it. It must not undo the
// same change that somebody else made on main meanwhile.
func TestLandKeepsTheChangeOfOthers(t *testing.T) {
	l := newLandCase(t)
	l.write("file", "base\n")
	l.write("feature", "ready\n")
	l.a.Commit = l.commit("drop experiment, add feature")
	l.git("update-ref", "refs/megamind/base/"+l.a.Commit, l.base)
	l.git("checkout", "main")
	l.write("file", "reviewed\n")
	l.commit("independent upstream change")
	l.git("push", "origin", "main")
	l.run()
	l.post("pushing")
	l.post("done")
	if got := l.git("--git-dir="+l.origin, "show", "main:file"); got != "reviewed" || l.git("--git-dir="+l.origin, "show", "main:feature") != "ready" {
		t.Fatal("the file of somebody else became", got)
	}
}

// A work whose first commit was landed and taken back lands whole: all that was
// reviewed and shown to a person.
func TestLandAfterRevertIsWhole(t *testing.T) {
	l := newLandCase(t)
	l.write("needed", "part one\n")
	first := l.commit("first")
	l.git("push", "origin", first+":main")
	l.git("checkout", "main")
	l.git("merge", "--ff-only", first)
	l.git("revert", "--no-commit", l.base+".."+first)
	l.git("commit", "-m", "Take back")
	l.git("push", "origin", "main")
	l.git("checkout", "work")
	l.write("second", "part two\n")
	l.a.Commit = l.commit("second")
	l.git("update-ref", "refs/megamind/base/"+l.a.Commit, l.base)
	l.run()
	l.post("pushing")
	l.post("done")
	reviewed, landed := l.git("diff", "--name-status", l.base, l.a.Commit), l.git("--git-dir="+l.origin, "diff", "--name-status", l.base, "main")
	if reviewed != landed {
		t.Fatalf("reviewed:\n%s\nlanded:\n%s", reviewed, landed)
	}
}

// Somebody pushes the first commit of the work at the same moment. What mm says
// it landed never has their push in it.
func TestLandConcurrentPrefix(t *testing.T) {
	l := newLandCase(t)
	prefix := l.a.Commit
	l.write("feature", "ready\n")
	l.a.Commit = l.commit("feature")
	l.git("update-ref", "refs/megamind/base/"+l.a.Commit, l.base)
	l.git("push", "origin", prefix+":refs/heads/next")
	landGitScript(t, `case " $* " in *' push '*) "$real" --git-dir='`+l.origin+`' update-ref refs/heads/main `+prefix+`;; esac`)
	l.run()
	l.post("pushing")
	l.post("checking")
	push := l.post("pushing")
	l.post("done")
	if push["before"] != prefix || push["landed"] != l.tip() || l.git("--git-dir="+l.origin, "rev-parse", "main^") != prefix {
		t.Fatal("it says that it landed the push of somebody else", push)
	}
}

// landed puts the work on main as mm does, and asks to take it back. A check
// would fail: what was there before may be as broken.
func (l *landCase) landed() {
	l.git("push", "origin", l.a.Commit+":main")
	l.a.Act, l.a.Before, l.a.Landed, l.a.Command = "revert", l.base, l.a.Commit, "exit 42"
}

func TestLandRevert(t *testing.T) {
	l := newLandCase(t)
	l.landed()
	l.run()
	push := l.post("pushing")
	l.post("done")
	if push["before"] != l.a.Landed || push["landed"] != l.tip() || l.git("--git-dir="+l.origin, "rev-parse", "main^") != l.a.Landed ||
		l.git("--git-dir="+l.origin, "diff", l.base, "main") != "" {
		t.Fatal("main is not as it was", push)
	}
	l.notRun()
}

// Main is never taken back over the work of somebody else, also when they only
// put back what the landing had, or push while mm does.
func TestLandRevertUnderOthers(t *testing.T) {
	const reason = "Something else came on the branch"
	t.Run("another file", func(t *testing.T) {
		l := newLandCase(t)
		l.landed()
		l.write("new", "upstream")
		l.git("push", "origin", l.commit("after landing")+":main")
		l.failed(reason)
	})
	t.Run("the same files again", func(t *testing.T) {
		l := newLandCase(t)
		l.landed()
		l.write("file", "different\n")
		l.commit("person revises")
		l.write("file", "reviewed\n")
		l.git("push", "origin", l.commit("person restores")+":main")
		l.failed(reason)
	})
	t.Run("during the push", func(t *testing.T) {
		l := newLandCase(t)
		l.landed()
		l.write("new", "upstream")
		theirs := l.commit("concurrent")
		l.git("push", "origin", theirs+":refs/heads/next")
		landGitScript(t, `case " $* " in *' push '*) "$real" --git-dir='`+l.origin+`' update-ref refs/heads/main `+theirs+`;; esac`)
		l.run()
		l.post("pushing")
		l.post("checking")
		if out := l.post("failed"); !strings.Contains(out["output"].(string), reason) || l.tip() != theirs {
			t.Fatal(out)
		}
	})
	t.Run("more than one landing", func(t *testing.T) {
		l := newLandCase(t)
		l.write("more", "x")
		l.a.Commit = l.commit("second")
		l.landed()
		l.failed("not one landing")
	})
}

func TestLandCheck(t *testing.T) {
	if err := box.Supported(); err != nil {
		t.Skip(err)
	}
	l := newLandCase(t)
	l.a.Web = true
	l.a.Command = `echo pass > proof
test "$(cat proof)" = pass || exit 3; echo 'Authorization: Be'ar'er abcdefghijklmnopqrst'; exit 42`
	l.run()
	if body := l.post("failed"); body["exit"] != float64(42) || body["output"] != resultWithheld || l.tip() != l.base {
		t.Fatalf("bad failure: %v", body)
	}
}

func TestLandOldServer(t *testing.T) {
	l := newLandCase(t)
	l.e.noteFeatures(accA, "lumen", map[string]any{"features": []any{"teams_v1"}})
	l.start(signedLand(l.a), "unsupported")
	l.notRun()
}

// Stop at real Git boundaries, not between hand-built queue records.
func landGitScript(t *testing.T, script string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	text := "#!/bin/sh\nset -e\nreal='" + git + "'\n" + script + "\nexec \"$real\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(text), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestLandRetry(t *testing.T) {
	if err := box.Supported(); err != nil {
		t.Skip(err)
	}
	l := newLandCase(t)
	l.git("checkout", "main")
	l.write("new", "another commit")
	next := l.commit("concurrent")
	l.git("push", "origin", "main:next")
	// Move main after the last look, before the actual push.
	landGitScript(t, `case " $* " in
		*' push '*) "$real" --git-dir='`+l.origin+`' update-ref refs/heads/main `+next+`;;
	esac`)
	l.a.Command = `if test -f new; then cat new; fi`
	l.run()
	first := l.post("pushing")
	l.post("checking")
	second := l.post("pushing")
	done := l.post("done")
	if first["before"] != l.base || second["before"] != next || second["landed"] != l.tip() || done["output"] != "another commit" || l.git("--git-dir="+l.origin, "rev-parse", "main^") != next {
		t.Fatalf("wrong retry %v %v %v", first, second, done)
	}
}

func TestLandCrash(t *testing.T) {
	if stop := os.Getenv("MM_TEST_LAND_STOP"); stop != "" {
		layout := paths.New(os.Getenv("MM_TEST_LAND_ROOT"))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ State string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.State == stop {
				self, err := os.FindProcess(os.Getpid())
				if err == nil {
					err = self.Kill()
				}
				if err != nil {
					t.Error(err)
				}
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()
		e, err := New(Options{Layout: layout, Vault: vault.NewFile(layout.VaultFile()), Hostname: "test", HTTP: &http.Client{Transport: teamTransport{srv.URL, http.DefaultTransport}}})
		if err != nil {
			t.Fatal(err)
		}
		e.noteFeatures(accA, "lumen", map[string]any{"features": []any{"hive_v1"}})
		var a TeamAct
		if err := json.Unmarshal([]byte(os.Getenv("MM_TEST_LAND_ACT")), &a); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MM_TEST_LAND_PID", fmt.Sprint(os.Getpid()))
		if code := e.startTeamAct(accA, "lumen", "this-device", a); code != "" {
			t.Fatal(code)
		}
		e.bg.Wait()
		t.Fatal("did not stop at " + stop)
	}
	if err := box.Supported(); err != nil {
		t.Skip(err)
	}
	for _, stop := range []string{"started", "fetch", "merge", "clone", "pushing", "push", "checking", "pushed", "done"} {
		t.Run(stop, func(t *testing.T) {
			l := newLandCase(t)
			expected := l.base
			if stop == "checking" {
				l.git("checkout", "main")
				l.write("new", "moved")
				expected = l.commit("another author")
				l.git("push", "origin", "main:next")
			}
			l.a.Command = "echo checked"
			landGitScript(t, `case "$MM_TEST_LAND_STOP: $* " in
				fetch:*' fetch '*|merge:*' merge-tree '*|clone:*' clone --no-local '*|push:*' push '*) ;;
				checking:*' push '*) "$real" --git-dir='`+l.origin+`' update-ref refs/heads/main `+expected+`; exit 1 ;;
				pushed:*' push '*) "$real" "$@" ;;
				*) exec "$real" "$@" ;;
			esac
			kill -9 "$MM_TEST_LAND_PID"
			exit 1`)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			act, _ := json.Marshal(signedLand(l.a))
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestLandCrash$")
			cmd.Env = append(os.Environ(), "MM_TEST_LAND_ROOT="+l.e.opt.Layout.Root, "MM_TEST_LAND_STOP="+stop, "MM_TEST_LAND_ACT="+string(act))
			out, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != -1 {
				t.Fatalf("child: %s %v", out, err)
			}
			var record teamActRecord
			raw, err := os.ReadFile(filepath.Join(l.e.teamActsDir(), actID+".json"))
			if err != nil || json.Unmarshal(raw, &record) != nil {
				t.Fatalf("claim: %s %v", raw, err)
			}
			if stop == "push" || stop == "pushed" || stop == "pushing" {
				if record.State != "pushing" || record.Before != l.base || !gitCommitRule.MatchString(record.Landed) {
					t.Fatalf("not saved before push: %s", raw)
				}
			}
			if stop == "pushed" {
				// A later author already advanced main when mm came back.
				l.git("fetch", "origin", "main")
				l.git("checkout", "--detach", "FETCH_HEAD")
				l.write("later", "someone else")
				l.commit("later")
				l.git("push", "origin", "HEAD:main")
			}
			before := l.tip()
			l.restart()
			if stop == "pushed" {
				// No answer from origin is not a negative answer.
				away := filepath.Join(t.TempDir(), "offline")
				must(t, os.Rename(l.origin, away))
				l.sweep()
				l.notRun()
				must(t, os.Rename(away, l.origin))
			}
			l.sweep()
			if stop == "pushed" || stop == "done" {
				if body := l.post("done"); body["output"] != "checked" {
					t.Fatalf("lost check: %v", body)
				}
			} else {
				l.post("failed")
				if before != expected {
					t.Fatal("unexpected push")
				}
			}
			l.restart()
			l.sweep()
			l.notRun()
			if l.tip() != before {
				t.Fatal("restart wrote to the branch")
			}
		})
	}
}

func TestLandRewindDuringPush(t *testing.T) {
	l := newLandCase(t)
	l.git("checkout", "main")
	l.write("file2", "later")
	l.commit("main advanced")
	l.git("push", "origin", "main")
	landGitScript(t, `case " $* " in
		*' push '*) "$real" --git-dir='`+l.origin+`' update-ref refs/heads/main `+l.base+`;;
	esac`)
	l.run()
	l.post("pushing")
	l.post("checking")
	l.post("failed")
	if l.tip() != l.base {
		t.Fatal("restored an upstream commit after a rewind")
	}
}

func TestLandOutput(t *testing.T) {
	var out teamActOutput
	fmt.Fprint(&out, "begin\n", strings.Repeat("a", 10000), "\npassword=", strings.Repeat("s", teamActTail), "\nend")
	if got := out.landOutput(); got != "begin\n[...]\nend" {
		t.Fatalf("exposed a partial line: %q", got)
	}
	out = teamActOutput{}
	fmt.Fprint(&out, strings.Repeat("hello\n", 3000))
	if got := out.landOutput(); len(got) > 6000 {
		t.Fatal("unbounded output")
	}
}

func TestLandRequiresPermission(t *testing.T) {
	l := newLandCase(t)
	l.resultStatus.Store(http.StatusOK) // a login page, not the gate's 204
	l.run()
	l.post("pushing")
	l.post("failed")
	if l.tip() != l.base {
		t.Fatal("pushed without an explicit 204")
	}
}

// The server waits for ever while it is pushing: what stands in front of it must
// not make mm forget how the landing ended.
func TestLandReportsUntilHeard(t *testing.T) {
	for _, c := range []struct {
		status int32
		answer string
		over   bool
	}{
		{200, "<html>sign in", false},
		{404, "404 page not found", false},
		{409, "", false},
		{404, `{"error":{"code":"404","message":"No such deployment"}}`, false},
		{403, `{"error":{"code":"forbidden"}}`, false},
		{503, "", false},
		{404, `{"error":{"code":"not_found"}}`, true},
		{409, `{"error":{"code":"conflict"}}`, true},
		{204, "", true},
	} {
		t.Run(fmt.Sprint(c.status, c.answer), func(t *testing.T) {
			l := newActCase(t)
			must(t, l.e.claimTeamAct(teamActRecord{ID: actID, Account: accA, Slug: "lumen", Origin: l.server.URL, Device: "this-device", State: "done", Branch: "main", Before: strings.Repeat("1", 40), Landed: strings.Repeat("2", 40)}))
			l.resultStatus.Store(c.status)
			l.answer.Store(c.answer)
			l.restart()
			l.sweep()
			l.post("done")
			l.resultStatus.Store(http.StatusNoContent)
			l.answer.Store("")
			l.restart()
			l.sweep()
			if !c.over {
				l.post("done")
			}
			l.notRun()
		})
	}
}

func TestLandWorkerBase(t *testing.T) {
	c := newTeamFix(t)
	base := c.sh(c.repo, "git rev-parse HEAD")
	if res := c.seamWorker("command1", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	c.seamCommit("command1", "partial")
	c.seamServer(409, `{"error":"conflict"}`)
	c.e.sweepTeams(t.Context())
	c.e.sweepTeams(t.Context())
	ends := c.seamServer(200, nothingNew)
	if res := c.seamWorker("command2", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	c.seamCommit("command2", "rest")
	first := c.seamEnd("command2", ends)
	if res := c.seamWorker("command3", workerB, "change", func(a *teamRunArgs) { a.Commit = first.Commit }); !res.OK {
		t.Fatal(res)
	}
	c.seamCommit("command3", "last")
	second := c.seamEnd("command3", ends)
	if got := landBase(t.Context(), c.repo, second.Commit); got != base {
		t.Fatalf("work began at %s, not %s", base, got)
	}
}
