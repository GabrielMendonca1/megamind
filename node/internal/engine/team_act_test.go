package engine

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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
		status = c.startStatus.Load()
	}
	c.posts <- body
	if status == 0 {
		status = http.StatusNoContent
	}
	w.WriteHeader(int(status))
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

func TestTeamActApprovedCommit(t *testing.T) {
	c := newActCase(t)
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
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-b", "main")
	git("config", "user.name", "Test")
	git("config", "user.email", "test@example.com")
	write("file", "approved")
	write(".gitattributes", "file filter=surprise\n")
	git("add", ".")
	git("commit", "-m", "approved")
	commit := git("rev-parse", "HEAD")
	write("file", "later")
	git("commit", "-am", "later")
	write("file", "uncommitted")
	write(".git/hooks/post-checkout", "#!/bin/sh\ntouch '"+c.marker+"'\n")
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
	c.start(approvedAct("web", commit, `git rev-parse HEAD; git symbolic-ref -q HEAD && exit 1; cat file; echo changed > file`), "")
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

func TestTeamActMissingCommit(t *testing.T) {
	c := newActCase(t)
	repo, err := c.e.MapProject(accA, "lumen", "web", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitInProject(t.Context(), repo, "init"); err != nil {
		t.Fatal(err)
	}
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
	c.start(approvedAct("web", strings.Repeat("f", 40), command), "project_not_mapped")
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
	if err != nil || info.Mode().Perm() != 0o600 {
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
	c.resultStatus.Store(200)
	c.sweep()
	check()
	c.sweep()
	c.start(a, "already_started")
	c.notRun()
}

func TestTeamActOutput(t *testing.T) {
	var out teamActOutput
	first, last := strings.Repeat("a", 2048), strings.Repeat("z", 4096)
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
