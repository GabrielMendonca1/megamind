package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"megamind/node/internal/box"
	"megamind/node/internal/remote"
)

// teamHosts plays the hosts of the Agents: alive until stopped.
type teamHosts struct {
	fakeLauncher
	live map[string]bool
	hung bool // cannot be stopped
}

func (h *teamHosts) Start(l Launch) (string, error) {
	h.fakeLauncher.Start(l)
	h.set(l.CommandID, true)
	return "headless:team", nil
}

func (h *teamHosts) set(command string, live bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.live[command] = live
}

func (h *teamHosts) Alive(_ context.Context, command string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.live[command]
}

func (h *teamHosts) StopCommand(_ context.Context, command string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hung {
		return errors.New("busy")
	}
	h.live[command] = false
	return nil
}

type teamFix struct {
	*companyCase
	hosts  *teamHosts
	repo   string
	mu     sync.Mutex
	posts  []remote.TeamRunReport
	status int
}

const (
	teamRunID = "runfixture00001"
	teamTask  = "taskfixture0001"
)

func newTeamFix(t *testing.T) *teamFix {
	if err := box.Supported(); err != nil {
		t.Skipf("no box here: %v", err)
	}
	c := &teamFix{companyCase: newCompanyCase(t), hosts: &teamHosts{live: map[string]bool{}}, status: 204}
	c.e.opt.Launcher = c.hosts
	profile := t.TempDir()
	client := filepath.Join(profile, "agent/extensions/agent/mm.ts")
	if err := errors.Join(os.MkdirAll(filepath.Dir(client), 0o700), os.WriteFile(client, nil, 0o600), os.WriteFile(filepath.Join(profile, "auth.json"), []byte("{}"), 0o600),
		os.WriteFile(filepath.Join(profile, "settings.json"), []byte(`{"extensions":["`+client+`"]}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", profile)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/teams/runs/"+teamRunID) {
			w.WriteHeader(404)
			return
		}
		var in remote.TeamRunReport
		_ = json.NewDecoder(r.Body).Decode(&in)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.posts = append(c.posts, in)
		w.WriteHeader(c.status)
	}))
	t.Cleanup(server.Close)
	c.repo = c.web
	c.sh(c.repo, "git init -q -b main && echo one > a.txt && git add . && git -c user.name=a -c user.email=a@x commit -qm one")
	c.e.hub.HTTP = &http.Client{Transport: teamTransport{server.URL, http.DefaultTransport}}
	return c
}

// teamTransport sends the routes of teams to the test's server and leaves the rest.
type teamTransport struct {
	to   string
	next http.RoundTripper
}

func (t teamTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(t.to, "http://")
	return t.next.RoundTrip(r)
}

func (c *teamFix) sh(dir, script string) string {
	c.t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		c.t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (c *teamFix) begin(command string, change func(*teamRunArgs)) remote.Result {
	c.t.Helper()
	args := teamRunArgs{Kind: "work", Team: "fixers", Task: teamTask, Project: "web", Model: "a/b", Prompt: "Fix it", Budget: 1, Memory: "remember"}
	if change != nil {
		change(&args)
	}
	raw, _ := json.Marshal(map[string]any{"team_run": args})
	return c.e.runners.execute(context.Background(), c.runner, remote.Command{ID: command, Kind: "open", Args: raw, Task: teamRunID}, c.clock.Now().Add(10*time.Minute))
}

func (c *teamFix) live(command string) *teamRun {
	c.e.teams.mu.Lock()
	defer c.e.teams.mu.Unlock()
	return c.e.teams.runs[command]
}

// shell is a command of the session, in its box.
func (c *teamFix) shell(r *teamRun, script string) (string, error) {
	c.t.Helper()
	cmd, err := box.Command(context.Background(), os.Args[0], c.e.teamPolicy(r), r.Work, "/bin/sh", "-c", script)
	if err != nil {
		c.t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (c *teamFix) spends(r *teamRun, usd string) {
	c.t.Helper()
	f, err := os.OpenFile(filepath.Join(r.sessionsDir(), "s.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		c.t.Fatal(err)
	}
	defer f.Close()
	_, _ = f.WriteString(`{"type":"message","message":{"role":"assistant","provider":"a","model":"b","usage":{"cost":{"total":` + usd + `}}}}` + "\n")
}

func (c *teamFix) look() []remote.TeamRunReport {
	c.t.Helper()
	c.e.sweepTeams(context.Background())
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.posts
	c.posts = nil
	return out
}

func (c *teamFix) end(by string) remote.TeamRunReport {
	c.t.Helper()
	got := c.look()
	if len(got) != 1 || got[0].State != "ended" || got[0].EndedBy != by {
		c.t.Fatalf("the server heard %+v, want the end %q", got, by)
	}
	return got[0]
}

const goodReport = "What changed: a.\nProof: b.\nNeeds: nothing."

// The commits, memory and cost of a session leave it; nothing else does.
func TestTeamRunReports(t *testing.T) {
	c := newTeamFix(t)
	if res := c.begin("command1", nil); !res.OK {
		t.Fatalf("begin: %+v", res)
	}
	r := c.live("command1")
	launch := strings.Join(c.hosts.launches[0].Args, " ")
	for _, want := range []string{"--no-extensions", "--tools bash,codemode,mcp__megamind__*", "--no-approve", "--agent-dir " + r.Dir} {
		if !strings.Contains(launch, want) {
			t.Errorf("the Agent starts without %q: %s", want, launch)
		}
	}
	if out, err := c.shell(r, `cat ~/memory.md && echo two > b.txt && git add . && git commit -qm two && printf ' more' >> ~/memory.md`); err != nil || out != "remember" {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := c.shell(r, "cat '"+filepath.Join(r.Dir, "megamind/mm/api.json")+"'"); err == nil {
		t.Error("the shell reads the token of its session")
	}
	if _, err := c.shell(r, "echo x > '"+c.repo+"/x'"); err == nil {
		t.Error("the shell writes in the person's folder")
	}
	c.spends(r, "0.25")
	ctx := context.Background()
	var refused *TeamError
	if err := c.e.TeamReport(ctx, "command1", "done", "All good"); !errors.As(err, &refused) || !strings.Contains(refused.Message, "Proof:") {
		t.Fatalf("a report without its parts: %v", err)
	}
	if _, err := c.shell(r, "echo three > c.txt"); err != nil {
		t.Fatal(err)
	}
	if err := c.e.TeamReport(ctx, "command1", "done", goodReport); !errors.As(err, &refused) || refused.Code != "uncommitted_changes" {
		t.Fatalf("a report with loose changes: %v", err)
	}
	if _, err := c.shell(r, "rm c.txt"); err != nil {
		t.Fatal(err)
	}
	if err := c.e.TeamReport(ctx, "command1", "done", goodReport); err != nil {
		t.Fatal(err)
	}
	c.e.TeamTurn("command1", SessionResult{Outcome: "ended", Text: "bye"}) // does not replace the report
	got := c.end("reported")
	if got.Status != "done" || got.Text != goodReport || got.Cost != 0.25 || got.Model != "a/b" || !got.Changed || got.Memory == nil || *got.Memory != "remember more" {
		t.Fatalf("%+v", got)
	}
	if c.hosts.live["command1"] || c.live("command1") != nil {
		t.Error("the session is still open")
	}
	if at := c.sh(c.repo, "git rev-parse "+got.Branch); at != got.Commit || c.sh(c.repo, "git show "+got.Commit+":b.txt") != "two" {
		t.Errorf("branch %s is at %s, not %s", got.Branch, at, got.Commit)
	}
	if out := c.sh(c.repo, "git status --porcelain && git branch --show-current"); out != "main" {
		t.Errorf("the person's folder changed: %q", out)
	}
	// A second run finds the copy as it was.
	if res := c.begin("command2", nil); !res.OK {
		t.Fatalf("again: %+v", res)
	}
	if out, err := c.shell(c.live("command2"), "git log --format=%s | head -1"); err != nil || out != "two\n" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestTeamRunLimit(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	c.spends(r, "0.6")
	if got := c.look(); len(got) != 1 || got[0].State != "working" || got[0].Cost != 0.6 {
		t.Fatalf("%+v", got)
	}
	c.spends(r, "0.5")
	if got := c.end("limit"); got.Cost != 1.1 || c.hosts.live["command1"] {
		t.Fatalf("%+v", got)
	}
}

// A new mm goes on with the session that is open, and says its end once.
func TestTeamRunSurvivesRestart(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	c.spends(r, "0.2")
	c.look()
	c.e.loadTeamRuns()
	if res := c.begin("command1", nil); res.OK || len(c.hosts.launches) != 1 {
		t.Fatal("the same command started twice")
	}
	if _, ok := c.e.TeamByToken(r.Token); !ok {
		t.Fatal("the session lost its token")
	}
	if err := c.e.TeamReport(context.Background(), "command1", "failed", goodReport); err != nil {
		t.Fatal(err)
	}
	c.status = 503
	c.end("reported")
	c.e.loadTeamRuns() // before the server had it
	c.status = 204
	if got := c.end("reported"); got.Cost != 0.2 {
		t.Fatalf("%+v", got)
	}
	if got := c.look(); got != nil {
		t.Fatalf("said again: %+v", got)
	}
}

func TestTeamRunCrashAndSilence(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	c.hosts.set("command1", false)
	c.look()
	c.clock.add(teamGoneGrace)
	c.end("crashed")
	c.begin("command2", nil)
	c.look()
	c.clock.add(teamHelloLimit + time.Second)
	c.end("never_started")
}

// What the server gave up ends here, before another run of the team begins.
func TestTeamRunGivenUp(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	c.status = 409
	c.look()
	if c.hosts.live["command1"] || c.live("command1") != nil {
		t.Fatal("a run the server ended goes on")
	}
	c.begin("command2", nil)
	c.hosts.hung = true
	if res := c.begin("command3", nil); res.OK || c.live("command3") != nil {
		t.Fatal("two sessions of one team")
	}
	c.hosts.hung = false
	if res := c.begin("command3", nil); !res.OK || c.hosts.live["command2"] {
		t.Fatalf("%+v", res)
	}
}

// What a session leaves in its folders does nothing outside the box.
func TestTeamRunHostileCopy(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	mark := filepath.Join(t.TempDir(), "ran")
	script := `mkdir -p .git/hooks; for h in post-commit pre-push reference-transaction post-checkout evil; do printf '#!/bin/sh\ntouch ` + mark + `\nexit 0\n' > .git/hooks/$h; chmod +x .git/hooks/$h; done
git config core.fsmonitor .git/hooks/evil; git config core.pager .git/hooks/evil; git config uploadpack.packObjectsHook "$PWD/.git/hooks/evil"
echo two > b.txt; git add b.txt; git commit -qm two; rm ~/memory.md; ln -s '` + filepath.Join(c.e.opt.Layout.State, "state.json") + `' ~/memory.md; exit 0`
	if out, err := c.shell(r, script); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	if err := c.e.TeamReport(context.Background(), "command1", "done", goodReport); err != nil {
		t.Fatal(err)
	}
	got := c.end("reported")
	if got.Memory != nil {
		t.Errorf("mm followed a link of the session: %q", *got.Memory)
	}
	if !got.Changed {
		t.Error("the commit was lost")
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("something of the session ran as the person")
	}
	if res := c.begin("command2", nil); !res.OK { // writes the memory anew, in place of the link
		t.Fatalf("%+v", res)
	}
	if raw, err := os.ReadFile(filepath.Join(c.live("command2").home(), "memory.md")); err != nil || string(raw) != "remember" {
		t.Fatalf("%q %v", raw, err)
	}
}
