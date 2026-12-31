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
	"slices"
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
	sees   []string // the projects the hive may look at now; nil is no answer
}

const (
	teamRunID = "runfixture00001"
	teamTask  = "taskfixture0001"
)

func newTeamFix(t *testing.T) *teamFix {
	if err := box.Supported(); err != nil {
		t.Skipf("no box here: %v", err)
	}
	c := &teamFix{companyCase: newCompanyCase(t), hosts: &teamHosts{live: map[string]bool{}}, status: 204, sees: []string{"web", "other", "elsewhere"}}
	c.e.opt.Launcher = c.hosts
	profile := t.TempDir()
	client := filepath.Join(profile, "agent/extensions/agent/mm.ts")
	if err := errors.Join(os.MkdirAll(filepath.Dir(client), 0o700), os.WriteFile(client, nil, 0o600), os.WriteFile(filepath.Join(profile, "auth.json"), []byte("{}"), 0o600),
		os.WriteFile(filepath.Join(profile, "settings.json"), []byte(`{"extensions":["`+client+`"]}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", profile)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/teams") && c.sees != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []remote.Team{{Name: "hive", Kind: "hive", Enabled: true, Device: c.runner.device, Projects: c.sees}}})
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/teams/runs/"+teamRunID) {
			w.WriteHeader(404)
			return
		}
		var in remote.TeamRunReport
		_ = json.NewDecoder(r.Body).Decode(&in)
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

func TestTeamCostCountsEveryCall(t *testing.T) {
	dir := t.TempDir()
	lines := `{"type":"message","message":{"role":"assistant","provider":"a","model":"b","usage":{"cost":{"total":1}}}}
{"type":"message","message":{"role":"toolResult","usage":{"cost":{"total":2}}}}
{"type":"compaction","usage":{"cost":{"total":4}}}
{"type":"usage","kind":"cache_warm","provider":"c","model":"d","usage":{"cost":{"total":8}}}
{"type":"message","message":{"role":"assistant","usage":{"cost":{"total":16}}`
	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	var c teamCost
	c.read(dir)
	c.read(dir)
	if c.usd != 15 || c.model != "a/b" {
		t.Fatalf("%v %s: the line still being written counts later, the others once", c.usd, c.model)
	}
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
	if res := c.begin("command1", nil); !res.OK {
		t.Fatalf("begin: %+v", res)
	}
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

// hostsSlow holds a launch until release.
type hostsSlow struct {
	*teamHosts
	waiting, release chan struct{}
}

func (h *hostsSlow) Start(l Launch) (string, error) {
	close(h.waiting)
	<-h.release
	return h.teamHosts.Start(l)
}

// A run given up while its Agent is being started leaves no Agent behind.
func TestTeamRunGivenUpWhileStarting(t *testing.T) {
	for name, giveUp := range map[string]func(*teamFix){
		"server": func(c *teamFix) { c.status = 409; c.look() },
		"stop":   func(c *teamFix) { c.e.TeamsStop(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			c := newTeamFix(t)
			hosts := &hostsSlow{c.hosts, make(chan struct{}), make(chan struct{})}
			c.e.opt.Launcher = hosts
			done := make(chan struct{})
			go func() { defer close(done); c.begin("command1", nil) }()
			<-hosts.waiting
			giveUp(c)
			close(hosts.release)
			<-done
			c.look()
			if c.hosts.Alive(context.Background(), "command1") || c.live("command1") != nil {
				t.Fatal("its Agent goes on")
			}
		})
	}
}

func TestTeamRunRace(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	c.spends(c.live("command1"), "0.1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 5000 {
			c.e.teamRunCopy("command1")
			c.e.TeamByToken("team_x")
		}
	}()
	c.look()
	<-done
}

// mm runs no Git of its own in the copy, where the team writes the settings.
func TestTeamRunNoGitOutsideTheBox(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	mark := filepath.Join(t.TempDir(), "ran")
	if out, err := c.shell(r, `printf 'a.txt filter=evil\n' > .gitattributes; git config filter.evil.clean 'touch `+mark+`; cat'; git add .gitattributes; git commit -qm attributes; sleep 1; echo two > a.txt`); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	if !c.e.TeamOpened("command1", c.child) {
		t.Fatal("not opened")
	}
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: r.Work, Command: "command1"})
	busy := true
	if err := c.e.HeartbeatSession(context.Background(), c.child, SessionHeartbeat{Busy: &busy}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the filter of the team ran as the person")
	}
}

func TestTeamRunTakesNoOtherSession(t *testing.T) {
	c := newTeamFix(t)
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: t.TempDir()})
	c.begin("command1", nil)
	if c.e.TeamOpened("command1", c.child) {
		t.Fatal("a run took a session of the person")
	}
}

func TestTeamReviewHasItsOwnHome(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	if out, err := c.shell(r, `echo planted > ~/.bashrc`); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	if err := c.e.TeamReport(context.Background(), "command1", "done", goodReport); err != nil {
		t.Fatal(err)
	}
	got := c.end("reported")
	if res := c.begin("command2", func(a *teamRunArgs) { a.Kind, a.Commit = "review", got.Commit }); !res.OK {
		t.Fatalf("%+v", res)
	}
	if out, err := c.shell(c.live("command2"), `cat ~/.bashrc '`+r.home()+`/.bashrc'`); err == nil || strings.Contains(out, "planted") {
		t.Fatalf("the reviewer reads what the work left: %q", out)
	}
}

func TestTeamRunCommitsLost(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	if out, err := c.shell(c.live("command1"), `echo two > b.txt && git add . && git commit -qm two`); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	if err := c.e.TeamReport(context.Background(), "command1", "done", goodReport); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(c.repo, c.repo+"-moved"); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(c.repo+"-moved", c.repo)
	if got := c.end("reported"); got.Status != "failed" || !strings.Contains(got.Text, "could not take the commits") {
		t.Fatalf("%+v", got)
	}
}

// What the person sees of an older version is what it takes back.
func TestTeamApprovalOfAnOlderVersion(t *testing.T) {
	c := newTeamFix(t)
	old := c.sh(c.repo, "git rev-parse HEAD")
	c.sh(c.repo, "echo two > a.txt && git add . && git -c user.name=a -c user.email=a@x commit -qm two")
	c.begin("command1", nil)
	if out, err := c.shell(c.live("command1"), "git checkout -q --detach "+old); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	ask := c.asks("command1")
	if ask.Commit != old || !strings.Contains(ask.Files, "older than the main line by 1") || !strings.Contains(ask.Diff, "-two") {
		t.Fatalf("%+v", ask)
	}
}

func TestTeamApprovalWithoutSharedHistory(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	if out, err := c.shell(c.live("command1"), "git checkout -q --orphan alone && git rm -qrf . && echo new > n.txt && git add . && git commit -qm alone"); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	ask := c.asks("command1")
	if !strings.Contains(ask.Files, "shares no history") || !strings.Contains(ask.Diff, "+new") || !strings.Contains(ask.Diff, "-one") {
		t.Fatalf("%+v", ask)
	}
}

// What a run the server gave up cost is said until the server has it.
func TestTeamRunGivenUpSaysItsCost(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	c.spends(r, "0.3")
	c.e.giveUpTeamRun(r)
	c.status = 503
	c.end("closed")
	c.e.loadTeamRuns()
	c.status = 409
	if got := c.end("closed"); got.Cost != 0.3 || c.live("command1") != nil {
		t.Fatalf("%+v", got)
	}
}

// asks is what the person would see of an approval the session asks for now.
func (c *teamFix) asks(command string) (ask remote.TeamApproval) {
	c.t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&ask)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"abc"}`))
	}))
	defer server.Close()
	c.e.hub.HTTP = &http.Client{Transport: teamTransport{server.URL, http.DefaultTransport}}
	if _, err := c.e.TeamApproval(context.Background(), command, "Go", "it is right", "true"); err != nil {
		c.t.Fatal(err)
	}
	return ask
}

// A session that names another folder or its own presence is still the team's:
// anywhere else it would be one of the person's, with all the person may read.
func TestTeamSessionOpensInItsRun(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	team, ok := c.e.TeamByToken(r.Token)
	if !ok {
		t.Fatal("no run for its token")
	}
	self := "self"
	in := SessionOpen{ID: c.child, Cwd: t.TempDir(), PID: os.Getpid(), Harness: "pi", Command: "command2", HubPresence: &self}
	if _, err := c.e.OpenTeamSession(context.Background(), team, in); !errors.Is(err, ErrTeamSession) {
		t.Fatal(err)
	}
	in.Command = "command1"
	if _, err := c.e.OpenTeamSession(context.Background(), team, in); err != nil {
		t.Fatal(err)
	}
	s := c.e.sessions.all[c.child]
	if s.in.Cwd != r.Work || *s.in.HubPresence != "mm" || s.company != r.Company || s.project != "web" {
		t.Fatalf("%q %q %q %q", s.in.Cwd, *s.in.HubPresence, s.company, s.project)
	}
}

// Changes made here on an old base: what merging adds, and what using this very
// version would take back.
func TestTeamApprovalBehindTheMainLine(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	c.sh(c.repo, "echo two > a.txt && git add . && git -c user.name=a -c user.email=a@x commit -qm two")
	if out, err := c.shell(c.live("command1"), "git commit -q --allow-empty -m nothing"); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	ask := c.asks("command1")
	if !strings.Contains(ask.Files, "1 newer commits") || !strings.Contains(ask.Diff, "-two") {
		t.Fatalf("%+v", ask)
	}
}

// What a team left at home in one project is not there in the next.
func TestTeamHomeOfEachProject(t *testing.T) {
	seen := map[string]bool{}
	for _, project := range []string{"web", "Web", ""} {
		r := &teamRun{Dir: "/teams/acme/fixers/runs/c", teamRunArgs: teamRunArgs{Kind: "work", Project: project}}
		seen[strings.ToLower(r.home())], seen[strings.ToLower(r.tmp())] = true, true
	}
	if len(seen) != 6 {
		t.Fatal(seen)
	}
	if teamDirKey("a", "https://one/mcp") == teamDirKey("a", "https://two/mcp") || teamDirKey("ab", "c") == teamDirKey("a", "bc") {
		t.Fatal("two companies in one folder")
	}
}

// After a new enrollment, also of the same company name, neither the home nor the
// words of the earlier one go there.
func TestTeamRunOfAnEarlierEnrollment(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	home := r.home()
	c.e.mu.Lock()
	dev := c.e.st.Accounts[r.Account].Devices[r.Company]
	dev.DeviceID, dev.User = "device-of-another", "user-of-another"
	c.e.mu.Unlock()
	c.mu.Lock()
	c.posts = nil
	c.mu.Unlock()
	if _, ok := c.e.TeamByToken(r.Token); ok {
		t.Fatal("its token still works")
	}
	c.clock.add(time.Minute)
	c.e.sweepTeams(context.Background())
	c.e.sweepTeams(context.Background())
	c.mu.Lock()
	said := len(c.posts)
	c.mu.Unlock()
	if said != 0 || c.live("command1") != nil || c.hosts.Alive(context.Background(), "command1") {
		t.Fatalf("%d reports, run %v", said, c.live("command1"))
	}
	if got := c.begin("command2", nil); got.OK {
		t.Fatal("a command for the earlier enrollment began in this one")
	}
	c.runner.device = "device-of-another"
	c.begin("command3", nil)
	if c.live("command3").home() == home {
		t.Fatal("the home of another person")
	}
}

// A company this computer left has nobody to report to: the run ends. One whose
// server is only away keeps it.
func TestTeamRunOfACompanyLeft(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	c.status = 503
	c.clock.add(time.Minute)
	c.e.sweepTeams(context.Background())
	if c.live("command1") == nil || !c.hosts.Alive(context.Background(), "command1") {
		t.Fatal("ended because its server was away")
	}
	c.e.mu.Lock()
	delete(c.e.st.Accounts[r.Account].Devices, r.Company)
	c.e.mu.Unlock()
	c.clock.add(time.Minute)
	c.e.sweepTeams(context.Background())
	c.e.sweepTeams(context.Background())
	if c.live("command1") != nil || c.hosts.Alive(context.Background(), "command1") {
		t.Fatal("it runs for a company this computer left")
	}
}

// Both comparisons keep their place, and the server takes the whole of it.
func TestTeamApprovalLargeOnBothSides(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	c.sh(c.repo, "echo two > a.txt && git add . && git -c user.name=a -c user.email=a@x commit -qm two")
	if out, err := c.shell(c.live("command1"), `i=0; while [ $i -lt 400 ]; do yes "line $i of a long file with many words" | head -40 > z-file-with-quite-a-long-name-to-fill-the-list-$i.txt; i=$((i+1)); done; git add . && git commit -qm many`); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	ask := c.asks("command1")
	if len(ask.Files) > 32<<10 || len(ask.Diff) > teamDiffMax || !ask.Cut || !strings.Contains(ask.Diff, "-two") {
		t.Fatalf("%d %d %v", len(ask.Files), len(ask.Diff), ask.Cut)
	}
}

func TestTeamRunGivenUpDuringSweep(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	r := c.live("command1")
	var wg sync.WaitGroup
	wg.Go(func() { c.e.sweepTeams(context.Background()) })
	wg.Go(func() { c.e.giveUpTeamRun(r) })
	wg.Wait()
}

// The session gets the memory once, before the rest.
func TestTeamPromptHasTheMemory(t *testing.T) {
	c := newTeamFix(t)
	c.begin("command1", nil)
	l := c.hosts.launches[len(c.hosts.launches)-1]
	if !strings.HasPrefix(l.Input, "<memory>\nremember\n</memory>\n\n") || !strings.HasSuffix(l.Input, "Fix it") {
		t.Fatalf("%q", l.Input)
	}
}

// Only a computer with the Agent and a box says that it runs teams.
func TestTeamsFeatureNeedsTheAgent(t *testing.T) {
	newTeamFix(t)
	if !slices.Contains(sessionFeatures(), TeamsFeature) || !slices.Contains(sessionFeatures(), WorkersFeature) {
		t.Fatal("this computer runs teams")
	}
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	if slices.Contains(sessionFeatures(), TeamsFeature) || slices.Contains(sessionFeatures(), WorkersFeature) {
		t.Fatal("teams without an Agent")
	}
}

// A command may name by its id only a commit the person is shown.
func TestTeamApprovalNamesACommit(t *testing.T) {
	c := newTeamFix(t)
	c.sh(c.repo, "git checkout -q -b team/other/abc && echo THEIRS > b.txt && git add . && git -c user.name=o -c user.email=o@x commit -qm theirs && git checkout -q -")
	theirs, base := c.sh(c.repo, "git rev-parse team/other/abc"), c.sh(c.repo, "git rev-parse HEAD")
	c.begin("command1", nil)
	for _, command := range []string{"git push origin " + theirs + ":main", "git push origin " + theirs[:7] + ":main", "git push origin " + theirs[:4] + ":main", "git push origin v1-2-g" + strings.ToUpper(theirs[:12]) + ":main"} {
		var refused *TeamError
		if _, err := c.e.TeamApproval(context.Background(), "command1", "Go", "it is right", command); !errors.As(err, &refused) || refused.Code != "commit_not_shown" {
			t.Fatalf("%s: %v", command, err)
		}
	}
	for _, command := range []string{"git push origin HEAD:main", "git log " + base, "curl localhost:8080/face/2026", "echo deadbeef1234"} {
		if id := actUnseenCommit(context.Background(), c.repo, command, base); id != "" {
			t.Fatalf("%s: refused for %s", command, id)
		}
	}
	if id := actUnseenCommit(context.Background(), c.repo, "git push origin "+theirs+":main", theirs); id != "" {
		t.Fatal("refused a commit that is shown")
	}
}
