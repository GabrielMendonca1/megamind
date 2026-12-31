package engine

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

const actID = "approval0000001"

type actCase struct {
	t                         *testing.T
	e                         *Engine
	server                    *httptest.Server
	marker                    string
	startStatus, resultStatus atomic.Int32
	answer                    atomic.Value // the body of a refusal, else what the hub writes
	posts                     chan map[string]any
}

func newActCase(t *testing.T) *actCase {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("approved shell commands are not supported on Windows")
	}
	c := &actCase{t: t, marker: filepath.Join(t.TempDir(), "ran"), posts: make(chan map[string]any, 16)}
	c.server = httptest.NewTLSServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.server.Close)
	layout := paths.New(t.TempDir())
	v := vault.NewFile(layout.VaultFile())
	e, err := New(Options{Layout: layout, Vault: v, HTTP: c.server.Client(), Hostname: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	c.e = e
	company := remote.Company{Slug: "lumen", MCPURL: c.server.URL + "/api/local/mcp", APIPrefix: "/api/local"}
	a := &Account{Companies: []remote.Company{company}, Prefs: map[string]*Prefs{}, Devices: map[string]*Device{
		"lumen": {Company: company, DeviceID: "this-device"},
	}}
	a.signIn(c.server.URL, remote.Identity{ID: accA})
	e.st.Active, e.st.Accounts[accA] = accA, a
	if err := e.saveLocked(); err != nil {
		t.Fatal(err)
	}
	if err := v.Set(deviceKey(accA, "lumen"), "device-bearer"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c.e.runners.stopAll()
		c.e.bg.Wait()
		teamActQueues.Delete(e.teamActsDir())
	})
	return c
}

func (c *actCase) serve(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost || req.URL.Path != "/api/local/teams/acts/"+actID || req.Header.Get("Authorization") != "Bearer device-bearer" {
		c.t.Errorf("unexpected request: %s %s", req.Method, req.URL)
	}
	var body map[string]any
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		c.t.Error(err)
	}
	status := c.resultStatus.Load()
	if body["state"] == "started" {
		status = c.startStatus.Swap(http.StatusConflict) // already claimed on retry
	}
	c.posts <- body
	if status == -1 {
		panic(http.ErrAbortHandler) // lose the reply
	}
	if status == 0 {
		status = http.StatusNoContent
	}
	w.WriteHeader(int(status))
	if answer, ok := c.answer.Load().(string); ok {
		fmt.Fprint(w, answer)
	} else if status == http.StatusConflict {
		fmt.Fprint(w, `{"error":{"code":"conflict","message":"This landing is not there."}}`)
	}
}

func (c *actCase) post(state string) map[string]any {
	c.t.Helper()
	select {
	case body := <-c.posts:
		if body["state"] != state || ((state == "unknown" || state == "started") && len(body) != 1) {
			c.t.Fatalf("got %v, want %s", body, state)
		}
		return body
	default:
		c.t.Fatalf("no %s post", state)
		return nil
	}
}

func (c *actCase) restart() {
	c.t.Helper()
	e, err := New(c.e.opt)
	if err != nil {
		c.t.Fatal(err)
	}
	c.e = e
}

func approvedAct(project, commit, command string) TeamAct {
	raw, _ := json.Marshal([]string{"lumen", project, "this-device", commit, command})
	return TeamAct{ID: actID, Team: "lead", Project: project, Commit: commit, Command: command, Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
}

func (c *actCase) start(a TeamAct, want string) {
	c.t.Helper()
	if code := c.e.startTeamAct(accA, "lumen", "this-device", a); code != want {
		c.t.Fatalf("start: got %q, want %q", code, want)
	}
	c.e.bg.Wait()
}

func (c *actCase) sweep() {
	c.e.sendTeamActs(c.t.Context())
	c.e.bg.Wait()
}

func (c *actCase) notRun() {
	c.t.Helper()
	if _, err := os.Stat(c.marker); !errors.Is(err, os.ErrNotExist) || len(c.posts) != 0 {
		c.t.Fatalf("unexpected execution: marker error %v, %d extra posts", err, len(c.posts))
	}
}

func (c *actCase) project(initArgs ...string) (string, func(...string) string) {
	t := c.t
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repo, err := c.e.MapProject(accA, "lumen", "web", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := gitInProject(t.Context(), repo, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git(append([]string{"init", "-b", "main"}, initArgs...)...)
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.com")
	return repo, git
}

func TestTeamActApprovedCommit(t *testing.T) {
	c := newActCase(t)
	repo, git := c.project("--object-format=sha256")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("file", "approved")
	write(".gitattributes", "file filter=surprise\n")
	git("add", ".")
	git("commit", "-m", "approved")
	commit := git("rev-parse", "HEAD")
	write("file", "later")
	git("commit", "-am", "later")
	write("file", "uncommitted")
	write(".git/shallow", commit+"\n")
	write(".git/hooks/post-checkout", "#!/bin/sh\ntouch '"+c.marker+"'\n")
	git("config", "core.worktree", repo)
	git("config", "filter.surprise.smudge", "touch '"+c.marker+"'; cat")
	git("config", "filter.surprise.clean", "touch '"+c.marker+"'; cat")
	// An unrelated missing worktree must not be pruned during cleanup.
	other := filepath.Join(t.TempDir(), "other")
	git("-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--no-checkout", "--detach", other)
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	before := git("worktree", "list", "--porcelain")
	t.Setenv("GIT_DIR", "not-a-repo")
	c.start(approvedAct("web", commit, `test "$(git rev-parse --is-shallow-repository)" = true || exit 1
		git rev-parse HEAD; git symbolic-ref -q HEAD && exit 1; cat file; echo changed > file`), "")
	c.post("started")
	body := c.post("done")
	if body["exit"] != float64(0) || body["output"] != commit+"\napproved" {
		t.Fatalf("wrong copy: %v", body)
	}
	if data, err := os.ReadFile(filepath.Join(repo, "file")); err != nil || string(data) != "uncommitted" {
		t.Fatalf("working copy changed: %q, %v", data, err)
	}
	if got := git("worktree", "list", "--porcelain"); got != before {
		t.Fatalf("worktrees changed: %s, want %s", got, before)
	}
	if entries, err := os.ReadDir(c.e.teamActsDir()); err != nil || len(entries) != 1 || entries[0].Name() != actID+".json" {
		t.Fatalf("left temporary files: %v, %v", entries, err)
	}
	c.notRun() // neither the hook nor the filter
}

func TestTeamActPush(t *testing.T) {
	const branch = "team/lead/task1"
	for _, tc := range []struct {
		src string
		ok  bool
	}{
		{branch, true}, {"refs/heads/" + branch, true}, {"HEAD", true},
		{"origin/" + branch, false}, {"team/other/task2", false}, {"team/other/tag", false},
	} {
		t.Run(tc.src, func(t *testing.T) {
			c := newActCase(t)
			repo, git := c.project()
			origin := t.TempDir()
			git("init", "--bare", "-b", "main", origin)
			git("remote", "add", "origin", origin)
			git("commit", "--allow-empty", "-m", "base")
			base := git("rev-parse", "HEAD")
			git("push", "origin", "main")
			git("commit", "--allow-empty", "-m", "approved")
			approved := git("rev-parse", "HEAD")
			git("commit", "--allow-empty", "-m", "later")
			later := git("rev-parse", "HEAD")
			git("branch", branch)
			git("branch", "team/other/task2")
			git("tag", "team/other/tag") // must not fall back to a tag
			git("update-ref", "refs/remotes/origin/"+branch, later)
			hooks := filepath.Join(repo, ".git/hooks")
			if tc.src == "HEAD" {
				hooks = t.TempDir()
				git("config", "core.hooksPath", hooks)
			}
			if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\ntouch '"+c.marker+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			a := approvedAct("web", approved, "git tag release && git push origin "+tc.src+":main")
			a.Branch = branch
			c.start(a, "")
			c.post("started")
			want := base
			if tc.ok {
				want = approved
			}
			if got := git("-C", origin, "rev-parse", "main"); got != want {
				t.Fatalf("remote main = %s, want %s (later = %s)", got, want, later)
			}
			if _, err := gitInProject(t.Context(), origin, "cat-file", "-e", later); err == nil {
				t.Fatal("later commit reached the remote")
			}
			if git("rev-parse", "origin/main") != want || git("rev-parse", branch) != later {
				t.Fatal("wrong project refs")
			}
			if tc.ok {
				c.post("done")
				if _, err := os.Stat(c.marker); err != nil || git("rev-parse", "release") != approved {
					t.Fatalf("missing pre-push hook or tag: %v", err)
				}
			} else {
				c.post("failed")
				if git("tag", "--list", "release") != "" {
					t.Fatal("copied a tag from a failed command")
				}
			}
		})
	}
}

func TestTeamActSyncRefs(t *testing.T) {
	c := newActCase(t)
	_, git := c.project()
	git("commit", "--allow-empty", "-m", "approved")
	approved := git("rev-parse", "HEAD")
	git("tag", "old")
	git("commit", "--allow-empty", "-m", "later")
	later := git("rev-parse", "HEAD")
	git("update-ref", "refs/remotes/origin/main", later)
	git("update-ref", "refs/remotes/origin/test", approved)
	git("update-ref", "refs/remotes/backup/team/lead/task", approved)
	git("symbolic-ref", "refs/remotes/backup/HEAD", "refs/remotes/backup/team/lead/task")
	c.start(approvedAct("web", approved, `set -e
		test "$(git rev-parse old)" = "$(git rev-parse HEAD)"
		git tag -f old main
		git update-ref refs/remotes/origin/main HEAD
		git update-ref refs/remotes/origin/test HEAD^{tree}
		git update-ref refs/remotes/backup/team/lead/task main
		git update-ref refs/remotes/backup/HEAD main
		git update-ref refs/remotes/origin/new HEAD`), "")
	c.post("started")
	c.post("done")
	for ref, want := range map[string]string{
		"origin/main": later, "origin/new": approved, "origin/test": approved,
		"backup/team/lead/task": approved, "old": approved,
	} {
		if got := git("rev-parse", ref); got != want {
			t.Errorf("%s = %s, want %s", ref, got, want)
		}
	}
}

func TestTeamActMissingCommit(t *testing.T) {
	c := newActCase(t)
	c.project()
	c.start(approvedAct("web", strings.Repeat("b", 40), "touch '"+c.marker+"'"), "")
	c.post("started")
	if body := c.post("failed"); !strings.Contains(body["output"].(string), "never ran") {
		t.Fatalf("missing explanation: %v", body)
	}
	c.notRun()
}

func TestTeamActInvalid(t *testing.T) {
	c := newActCase(t)
	command := "touch '" + c.marker + "'"
	a := approvedAct("", "", command)
	a.Command += " "
	c.start(a, "digest_mismatch")
	a = approvedAct("", "", command)
	a.ID = "../approval0001"
	c.start(a, "invalid_request")
	c.start(approvedAct("web", "HEAD", command), "invalid_request")
	a = approvedAct("web", strings.Repeat("f", 40), command)
	c.start(a, "project_not_mapped")
	for _, branch := range []string{"main", "team/other/task", "team/lead/", "team/lead/a/b", "team/lead/A", "team/lead/" + strings.Repeat("a", 41)} {
		a.Branch = branch
		c.start(a, "invalid_request")
	}
	c.notRun()
}

func TestTeamActOnce(t *testing.T) {
	c := newActCase(t)
	a := approvedAct("", "", "echo ran >> '"+c.marker+"'; echo private")
	codes := make(chan string, 8)
	var wg sync.WaitGroup
	for range cap(codes) {
		wg.Go(func() { codes <- c.e.startTeamAct(accA, "lumen", "this-device", a) })
	}
	wg.Wait()
	close(codes)
	accepted := 0
	for code := range codes {
		switch code {
		case "":
			accepted++
		case "already_started":
		default:
			t.Fatalf("start: %s", code)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d times", accepted)
	}
	c.e.bg.Wait()
	c.post("started")
	c.post("done")
	path := filepath.Join(c.e.teamActsDir(), actID+".json")
	info, err := os.Stat(path)
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("record: %v, %v", info, err)
	}
	raw, err := os.ReadFile(path)
	var kept map[string]any
	if err != nil || json.Unmarshal(raw, &kept) != nil || len(kept) != 2 || kept["id"] != actID || kept["state"] != "done" {
		t.Fatalf("kept %s: %v", raw, err)
	}
	c.restart()
	c.start(a, "already_started")
	c.sweep()
	if got, err := os.ReadFile(c.marker); err != nil || string(got) != "ran\n" || len(c.posts) != 0 {
		t.Fatalf("replay: %q, %v, %d extra posts", got, err, len(c.posts))
	}
	old := time.Now().Add(-31 * 24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	c.restart()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired record: %v", err)
	}
}

func TestTeamActCrash(t *testing.T) {
	for _, state := range []string{"accepted", "running"} {
		t.Run(state, func(t *testing.T) {
			c := newActCase(t)
			r := teamActRecord{ID: actID, Account: accA, Slug: "lumen", Device: "this-device", Origin: c.server.URL, State: state}
			if !c.e.saveTeamAct(r) {
				t.Fatal("could not simulate a crash")
			}
			c.restart()
			c.start(approvedAct("", "", "touch '"+c.marker+"'"), "already_started")
			c.sweep()
			if state == "running" {
				c.post("unknown")
			} else if body := c.post("failed"); !strings.Contains(body["output"].(string), "never ran") {
				t.Fatalf("missing explanation: %v", body)
			}
			c.notRun()
		})
	}
}

func TestTeamActRefused(t *testing.T) {
	for _, status := range []int{403, 404, 409} {
		c := newActCase(t)
		c.startStatus.Store(int32(status))
		c.start(approvedAct("", "", "touch '"+c.marker+"'"), "")
		c.post("started")
		c.restart()
		c.sweep()
		c.notRun()
	}
}

func TestTeamActLostStart(t *testing.T) {
	for _, status := range []int32{-1, 503} {
		c := newActCase(t)
		c.startStatus.Store(status)
		c.start(approvedAct("", "", "touch '"+c.marker+"'"), "")
		c.post("started")
		c.post("started")
		body := c.post("failed")
		if body["exit"] != float64(-1) || !strings.HasPrefix(body["output"].(string), "It never ran: ") {
			t.Fatalf("wrong result: %v", body)
		}
		c.notRun()
	}
}

type actOffline struct{ tries int }

func (o *actOffline) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	var body struct{ State string }
	if json.NewDecoder(req.Body).Decode(&body) == nil && body.State == "started" {
		o.tries++
	}
	return nil, errors.New("offline")
}

func TestTeamActStartTimeout(t *testing.T) {
	c := newActCase(t)
	offline := &actOffline{}
	c.e.hub.HTTP = &http.Client{Transport: offline}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		a := approvedAct("", "", "touch '"+c.marker+"'")
		if code := c.e.startTeamAct(accA, "lumen", "this-device", a); code != "" {
			t.Fatal(code)
		}
		c.e.bg.Wait()
		// lint:testclock the clock of synctest, not of the machine
		if elapsed := time.Since(start); elapsed != 2*time.Minute || offline.tries < 2 {
			t.Fatalf("%d start attempts in %v", offline.tries, elapsed)
		}
	})
	c.e.hub.HTTP = c.server.Client()
	c.resultStatus.Store(http.StatusConflict)
	c.sweep()
	if body := c.post("failed"); !strings.Contains(body["output"].(string), "never ran") {
		t.Fatalf("missing explanation: %v", body)
	}
	c.restart()
	c.sweep()
	c.notRun()
}

func TestTeamActRetryResult(t *testing.T) {
	c := newActCase(t)
	t.Setenv("MEGAMIND_TEST_SECRET", "bad")
	t.Setenv("GIT_DIR", "bad")
	t.Setenv("ACT_NORMAL", "normal")
	c.resultStatus.Store(503)
	a := approvedAct("", "", `test -z "$(ls -A)" || exit 2; read line && exit 3
printf '%s' "$MEGAMIND_TEST_SECRET$GIT_DIR$ACT_NORMAL"; echo error >&2; exit 17`)
	c.start(a, "")
	c.post("started")
	check := func() {
		t.Helper()
		body := c.post("failed")
		if body["exit"] != float64(17) || body["output"] != "normalerror\n" {
			t.Fatalf("result: %v", body)
		}
	}
	check()
	c.sweep()
	check()
	c.restart()
	c.resultStatus.Store(200) // a login page
	c.sweep()
	check()
	c.resultStatus.Store(204)
	c.sweep()
	check()
	c.sweep()
	c.start(a, "already_started")
	c.notRun()
}

func TestTeamActOutput(t *testing.T) {
	var out teamActOutput
	first, last := strings.Repeat("a", 2048), strings.Repeat("z", teamActTail)
	for _, part := range []string{first[:500], first[500:], "discard", strings.Repeat("x", 8000), last[:10], last[10:]} {
		out.Write([]byte(part))
	}
	if got := out.String(); got != first+"\n[...]\n"+last {
		t.Fatalf("wrong output, length %d", len(got))
	}
}

func TestTeamActShutdown(t *testing.T) {
	c := newActCase(t)
	c.e.runners.enabled = true
	a := approvedAct("", "", "touch '"+c.marker+"'; sleep 30 & wait")
	if code := c.e.startTeamAct(accA, "lumen", "this-device", a); code != "" {
		t.Fatal(code)
	}
	eventually(t, "command started", func() bool { _, err := os.Stat(c.marker); return err == nil })
	raw, err := os.ReadFile(filepath.Join(c.e.teamActsDir(), actID+".json"))
	var r teamActRecord
	if err != nil || json.Unmarshal(raw, &r) != nil || r.State != "running" || strings.Contains(string(raw), "sleep 30") {
		t.Fatalf("record during execution: %s, %v", raw, err)
	}
	c.e.runners.stopAll()
	done := make(chan struct{})
	go func() { c.e.bg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown waited for the command")
	}
	c.post("started")
	c.restart()
	c.sweep()
	c.post("failed")
}

// A merge on this computer reaches the project, or its report says it did not.
func TestTeamActLocalMerge(t *testing.T) {
	c := newActCase(t)
	_, git := c.project()
	git("commit", "-q", "--allow-empty", "-m", "one")
	git("branch", "release")
	git("commit", "-q", "--allow-empty", "-m", "two")
	approved := git("rev-parse", "HEAD")
	git("reset", "-q", "--hard", "release")
	c.start(approvedAct("web", approved, "git push -q . HEAD:release HEAD:main; head -c 9000 /dev/zero | tr '\\0' x; echo LAST"), "")
	c.post("started")
	if out := c.post("done")["output"].(string); !strings.Contains(out, "stay as they were") || !strings.Contains(out, " main]") || !strings.HasSuffix(out, "LAST\n") || len(out) > 6000 {
		t.Fatal(len(out), out)
	}
	if git("rev-parse", "release") != approved || git("rev-parse", "main") == approved {
		t.Fatal("release must move, and main is checked out")
	}
}

// Git refuses a checked-out branch also when the project has that commit already.
func TestTeamActMergedMeanwhile(t *testing.T) {
	c := newActCase(t)
	repo, git := c.project()
	git("commit", "-q", "--allow-empty", "-m", "one")
	git("commit", "-q", "--allow-empty", "-m", "two")
	approved := git("rev-parse", "HEAD")
	git("reset", "-q", "--hard", "HEAD~1")
	c.start(approvedAct("web", approved, "git push -q . HEAD:main; git -C '"+repo+"' merge -q --ff-only "+approved), "")
	c.post("started")
	if out := c.post("done")["output"].(string); strings.Contains(out, "stay as they were") || git("rev-parse", "main") != approved {
		t.Fatal(out)
	}
}

// Setups a person may have, which must work as in the project's own folder.
func TestTeamActSetups(t *testing.T) {
	run := func(name, prepare, command, want string) {
		t.Run(name, func(t *testing.T) {
			c := newActCase(t)
			repo, git := c.project()
			git("commit", "--allow-empty", "-m", "one")
			prep := exec.Command("sh", "-ec", prepare)
			prep.Dir = repo
			if out, err := prep.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			c.start(approvedAct("web", git("rev-parse", "HEAD"), command), "")
			c.post("started")
			if got := c.post("done")["output"]; strings.TrimSpace(fmt.Sprint(got)) != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
	run("includeIf", `printf '[includeIf "gitdir:%s/"]\n\tpath = work.inc\n' "$(pwd -P)" >> $HOME/.gitconfig
printf '[user]\n\temail = me@work\n\tname = Work\n[core]\n\tsshCommand = ssh -i work_key\n' > $HOME/work.inc
git config --unset user.email`,
		`echo "$(git config user.email), $(git config user.name), $(git config core.sshCommand)"`, "me@work, Test, ssh -i work_key")
	run("include of the project", `printf '[user]\n\temail = first@x\n' > .git/more; printf '[include]\n\tpath = more\n[user]\n\temail = last@x\n' >> .git/config`,
		`git config user.email`, "last@x")
	run("branches that differ in case", `c=$(git rev-parse HEAD); printf "$c refs/heads/Fix\n$c refs/heads/fix\n$c refs/heads/main\n" > .git/packed-refs; rm -rf .git/refs/heads/*`,
		`git for-each-ref --format='%(refname:short)' refs/heads | wc -l | tr -d ' '`, "3")
	run("what is set after the includeIf", `printf '[user]\n\temail = work@x\n' > $HOME/work.inc
printf '[includeIf "gitdir:%s/"]\n\tpath = work.inc\n[user]\n\temail = last@x\n' "$(pwd -P)" >> $HOME/.gitconfig; git config --unset user.email`,
		`git config user.email`, "last@x")
	run("a login for this folder", `printf '[credential]\n\thelper = work\n' > $HOME/work.inc
printf '[credential]\n\thelper = first\n[includeIf "onbranch:main"]\n\tpath = work.inc\n[credential]\n\thelper = last\n[init]\n\tdefaultBranch = main\n' >> $HOME/.gitconfig`,
		`git config --get-all credential.helper | awk '!NF { out = ""; next } $0 != "osxkeychain" { out = out $0 " " } END { print out }'`, "first work last")
	run("settings of the worktree, once each", `git config extensions.worktreeConfig true; git config --worktree core.sshCommand 'ssh -i "work key"'; git config --add remote.origin.push HEAD`,
		`echo "$(git config core.sshCommand), $(git config --get-all remote.origin.push | wc -l | tr -d ' ')"`, `ssh -i "work key", 1`)
	run("lfs storage", `true`, `case "$(git config lfs.storage)" in */.git/lfs) echo project;; esac`, "project")
}

// On a Mac refs/heads/Fix and refs/heads/fix are one file: bringing one back
// would move the other, which may be checked out.
func TestTeamActSyncCase(t *testing.T) {
	c := newActCase(t)
	repo, git := c.project()
	git("commit", "--allow-empty", "-m", "one")
	id := git("rev-parse", "HEAD")
	git("config", "core.ignorecase", "true")
	git("checkout", "--detach")
	git("branch", "-D", "main")
	if err := os.WriteFile(filepath.Join(repo, ".git/packed-refs"), []byte(id+" refs/heads/Fix\n"+id+" refs/heads/fix\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("symbolic-ref", "HEAD", "refs/heads/Fix")
	git("tag", "V1")
	c.start(approvedAct("web", id, "git checkout -q fix && git commit -q --allow-empty -m two && git tag v1"), "")
	c.post("started")
	if out := fmt.Sprint(c.post("done")["output"]); !strings.Contains(out, "stay as they were") || !strings.Contains(out, "another: fix, refs/tags/v1]") {
		t.Fatalf("not named: %q", out)
	}
	if git("rev-parse", "HEAD") != id {
		t.Fatal("moved the branch that is checked out")
	}
}
