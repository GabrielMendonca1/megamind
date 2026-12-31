package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/channels"
	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

func hiveRun(a *teamRunArgs) {
	a.Team, a.Project, a.Budget, a.Hive, a.Web, a.Projects = "hive", "", 0, true, true, []string{"web", "other", "elsewhere"}
}

// openTeamSession opens the session of a run, as its Agent does.
func (c *teamFix) openTeamSession(command string) TeamSession {
	c.t.Helper()
	team, ok := c.e.TeamByToken(c.live(command).Token)
	if !ok {
		c.t.Fatal("no run")
	}
	_, err := c.e.OpenTeamSession(c.t.Context(), team, SessionOpen{ID: mcp.NewUUID(), PID: os.Getpid(), Harness: "pi", Command: command})
	must(c.t, err)
	team, _ = c.e.TeamByToken(c.live(command).Token)
	return team
}

// allowChat lets a project read a chat. Listing it needs no provider.
func allowChat(t *testing.T, h *harness, server, company string, projects ...string) {
	t.Helper()
	var all []map[string]any
	for _, p := range projects {
		all = append(all, map[string]any{"project": channels.Project{Server: server, Person: accA, Company: company, Key: p},
			"chat": map[string]string{"id": "5511991234567@s.whatsapp.net", "name": "Private customer"}})
	}
	raw, _ := json.Marshal(all)
	dir := filepath.Join(h.e.opt.Layout.State, "channels", accA, "whatsapp")
	must(t, errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "allowed.json"), raw, 0o600)))
}

func TestHiveRunHasNoProject(t *testing.T) {
	c := newTeamFix(t)
	for name, change := range map[string]func(*teamRunArgs){
		"project": func(a *teamRunArgs) { a.Project = "web" },
		"review":  func(a *teamRunArgs) { a.Kind = "review" },
	} {
		if c.begin("refused", func(a *teamRunArgs) { hiveRun(a); change(a) }).OK {
			t.Errorf("a hive with %s started", name)
		}
	}
	if res := c.begin("command1", hiveRun); !res.OK {
		t.Fatal(res)
	}
	r := c.live("command1")
	if r.Web || c.e.teamPolicy(r).Web {
		t.Error("a session that reads chats reaches the internet")
	}
	args := c.hosts.launches[0].Args
	system := args[slices.Index(args, "--system-prompt")+1]
	if !strings.Contains(system, "no project folder of your own") || !strings.Contains(system, "hive_settle") || strings.Contains(system, "delegate_task") {
		t.Error(system)
	}
	if out, err := c.shell(r, "cat ~/memory.md; ls -A; echo stranger > ~/note; echo stranger > note"); err != nil || out != "remember" {
		t.Fatalf("%q %v", out, err)
	}
	c.e.giveUpTeamRun(r)
	c.look()
	if res := c.begin("command2", hiveRun); !res.OK {
		t.Fatal(res)
	}
	if out, _ := c.shell(c.live("command2"), "cat ~/note note 2>/dev/null"); out != "" {
		t.Errorf("a later session finds what an earlier one left: %q", out)
	}
	if !slices.Contains(sessionFeatures(), HiveFeature) {
		t.Error("the server never hears of it")
	}
}

// The server knows that a session opened a chat before the session does. What
// it leaves then is neither believed nor repeated.
func TestHivePrivate(t *testing.T) {
	c := newTeamFix(t)
	allowChat(t, c.harness, c.site.URL, "lumen", "web", "elsewhere")
	c.begin("command1", hiveRun)
	team := c.openTeamSession("command1")
	c.look()
	read := func() (any, error) {
		return c.e.HiveChannels(t.Context(), team).Read(t.Context(), mcp.ChannelRequest{})
	}
	c.mu.Lock()
	c.status = 503
	c.mu.Unlock()
	if page, err := read(); err == nil || page != nil {
		t.Fatal("a session read a chat and the server does not know")
	}
	c.mu.Lock()
	c.status, c.posts = 204, nil
	c.mu.Unlock()
	page, err := read()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page)
	if strings.Count(string(raw), "Private customer") != 1 || !strings.Contains(string(raw), `"project":"web"`) || strings.Contains(string(raw), "551199") {
		t.Errorf("not the chats of the mapped projects: %s", raw)
	}
	c.mu.Lock()
	if len(c.posts) != 1 || c.posts[0].State != "working" || !c.posts[0].Private {
		t.Fatalf("the server heard %+v", c.posts)
	}
	c.posts = nil
	c.mu.Unlock()
	c.e.loadTeamRuns() // a restart does not take it back
	r := c.live("command1")
	if _, err := c.shell(r, "echo 'pay them' > ~/memory.md"); err != nil {
		t.Fatal(err)
	}
	c.e.TeamTurn("command1", SessionResult{Outcome: "ended", Text: "Private customer wrote"})
	c.hosts.set("command1", false)
	c.look()
	c.clock.add(teamGoneGrace)
	if got := c.end("crashed"); !got.Private || got.Memory != nil || got.Text != "" {
		t.Fatalf("%+v", got)
	}
}

func TestHiveReportsWhatItRead(t *testing.T) {
	c := newTeamFix(t)
	allowChat(t, c.harness, c.site.URL, "lumen", "web")
	c.begin("command1", hiveRun)
	if _, err := c.e.HiveChannels(t.Context(), c.openTeamSession("command1")).Read(t.Context(), mcp.ChannelRequest{}); err != nil {
		t.Fatal(err)
	}
	must(t, c.e.TeamReport(t.Context(), "command1", "done", goodReport))
	c.mu.Lock()
	c.posts = nil
	c.mu.Unlock()
	if got := c.end("reported"); !got.Private || got.Memory != nil || got.Text != goodReport {
		t.Fatalf("%+v", got)
	}
}

// What a session read stays here: neither a call nor its last report has it.
func TestHiveKeepsWhatItRead(t *testing.T) {
	c := newTeamFix(t)
	allowChat(t, c.harness, c.site.URL, "lumen", "web")
	c.begin("command1", hiveRun)
	team := c.openTeamSession("command1")
	refused := func(tool, text string) bool {
		t.Helper()
		err := c.e.HiveSays("command1", tool, text)
		if err != nil && (strings.Contains(strings.ToLower(err.Error()), "customer") || strings.Contains(err.Error(), "5511")) {
			t.Error("the refusal repeats it:", err)
		}
		return err != nil
	}
	if refused("hive_settle", "Private customer wrote") {
		t.Fatal("it read nothing yet")
	}
	report := goodReport + " Private customer"
	must(t, c.e.TeamReport(t.Context(), "command1", "done", report)) // before it reads
	if _, err := c.e.HiveChannels(t.Context(), team).Read(t.Context(), mcp.ChannelRequest{}); err != nil {
		t.Fatal(err)
	}
	if !refused("hive_steer", "Tell the PRIVATE   Customer") || !refused("reply_request", report) || refused("hive_settle", "A customer sees a wrong total") {
		t.Error("not the words it read, and only those")
	}
	c.e.loadTeamRuns() // mm starts again: what it showed was only in memory
	if raw, err := os.ReadFile(c.e.teamRunsPath()); err != nil || strings.Contains(string(raw), "551199") {
		t.Errorf("%s %v", raw, err)
	}
	if !refused("hive_settle", "A customer sees a wrong total") || refused("read_workers", "") || refused("reply_request", goodReport) {
		t.Error("it cannot tell any more, and lets only the report go")
	}
}

func TestHiveReportWithAName(t *testing.T) {
	for name, text := range map[string]string{"the name": goodReport + " Private customer", "after a restart": goodReport} {
		c := newTeamFix(t)
		allowChat(t, c.harness, c.site.URL, "lumen", "web")
		c.begin("command1", hiveRun)
		if _, err := c.e.HiveChannels(t.Context(), c.openTeamSession("command1")).Read(t.Context(), mcp.ChannelRequest{}); err != nil {
			t.Fatal(err)
		}
		if text == goodReport {
			c.e.loadTeamRuns()
		}
		must(t, c.e.TeamReport(t.Context(), "command1", "done", text))
		c.mu.Lock()
		c.posts = nil
		c.mu.Unlock()
		if got := c.end("reported"); got.Status != "done" || got.Text != resultPrivate {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A project hidden or made private after the session began: its chats are gone
// within a minute, and also when mm cannot ask.
func TestHiveChatsOfAHiddenProject(t *testing.T) {
	c := newTeamFix(t)
	allowChat(t, c.harness, c.site.URL, "lumen", "web")
	c.begin("command1", hiveRun)
	open := c.e.HiveChannels(t.Context(), c.openTeamSession("command1"))
	shows := func(when string, sees []string, want bool) {
		t.Helper()
		c.mu.Lock()
		c.sees = sees
		c.mu.Unlock()
		page, err := open.Read(t.Context(), mcp.ChannelRequest{})
		if raw, _ := json.Marshal(page); strings.Contains(string(raw), "Private customer") != want || (err != nil) != (sees == nil && !want) {
			t.Errorf("%s: %s %v", when, raw, err)
		}
	}
	shows("no answer", nil, false)
	shows("visible", []string{"web"}, true)
	shows("the list is a moment old", nil, true)
	c.clock.add(time.Minute)
	shows("no answer again", nil, false)
	shows("hidden", []string{"other"}, false)
	if open.Issued(json.RawMessage(`[]`)) != true {
		t.Error("nothing cited is refused")
	}
	c.clock.add(time.Minute)
	c.mu.Lock()
	c.sees = nil
	c.mu.Unlock()
	if open.Issued(json.RawMessage(`[]`)) {
		t.Error("cites without knowing what it may see")
	}
}

// A worker of the hive is a worker, without the approval that runs a command
// outside the box.
func TestHiveWorker(t *testing.T) {
	c := newTeamFix(t)
	if res := c.begin("command1", func(a *teamRunArgs) {
		a.Team, a.Worker, a.Access, a.Hive, a.Web, a.Budget = workerA, true, "change", true, true, 0
	}); !res.OK {
		t.Fatal(res)
	}
	r := c.live("command1")
	args := c.hosts.launches[0].Args
	system := args[slices.Index(args, "--system-prompt")+1]
	if !strings.Contains(system, "temporary worker") || strings.Contains(system, "request_approval") || !r.Web || r.Folder == "" {
		t.Error(system, r.Web, r.Folder)
	}
	team := c.openTeamSession("command1")
	if c.e.HiveChannels(t.Context(), team) != nil {
		t.Error("a worker reads chats")
	}
	var refused *TeamError
	if _, err := c.e.TeamApproval(t.Context(), "command1", "Check", "Ready", "make check"); !errors.As(err, &refused) || refused.Code != "conflict" {
		t.Error(err)
	}
}

// Only a run the server named the hive reads for the whole company.
func TestHiveChannelsAreOfTheHive(t *testing.T) {
	c := newTeamFix(t)
	allowChat(t, c.harness, c.site.URL, "lumen", "web")
	c.begin("command1", nil)
	if c.e.HiveChannels(t.Context(), c.openTeamSession("command1")) != nil {
		t.Fatal("another team reads chats")
	}
	c.begin("command2", hiveRun)
	team := c.openTeamSession("command2")
	open := c.e.HiveChannels(t.Context(), team)
	c.e.giveUpTeamRun(c.live("command2"))
	allowChat(t, c.harness, c.site.URL, "lumen", "other") // not even that there is nothing
	if _, err := open.Read(t.Context(), mcp.ChannelRequest{}); err == nil || c.e.HiveChannels(t.Context(), team) != nil {
		t.Fatal("a run that is over reads chats")
	}
}

// The person of this computer has a private project here, with a chat: the server
// does not name it, and only it knows.
func TestHivePrivateProject(t *testing.T) {
	c := newTeamFix(t)
	allowChat(t, c.harness, c.site.URL, "lumen", "web")
	c.begin("command1", func(a *teamRunArgs) { hiveRun(a); a.Projects = []string{"other"} })
	page, err := c.e.HiveChannels(t.Context(), c.openTeamSession("command1")).Read(t.Context(), mcp.ChannelRequest{})
	if raw, _ := json.Marshal(page); err != nil || strings.Contains(string(raw), "Private customer") {
		t.Fatalf("%s %v", raw, err)
	}
	h := newHiveCase(t)
	h.s.teams = strings.Replace(h.s.teams, `"shop",`, "", 1)
	h.look()
	h.gitHub("shop", `[{"number":1,"title":"Secret","authorAssociation":"MEMBER"}]`, `[]`)
	h.gitHub("blog", `[{"number":1,"title":"Broken","authorAssociation":"MEMBER"}]`, `[]`)
	h.wants("only what the server names", "github:org/blog:issue:1")
}

// One title the server does not take: it holds back that signal and no other.
func TestLookPostsAroundABadTitle(t *testing.T) {
	c := newHiveCase(t)
	c.look()
	c.s.bad = "secret"
	c.gitHub("shop", `[{"number":2,"title":"secret","authorAssociation":"NONE"},{"number":1,"title":"⚠️ Pay\u202e \u200dwrong\u2028\u0007","authorAssociation":"NONE"}]`, `[]`)
	c.e.lookAround(t.Context(), accA, "lumen")
	if got := c.s.signals; len(got) != 1 || got[0].Title != "⚠ Pay wrong" {
		t.Fatalf("%+v", got)
	}
	c.s.signals, c.s.bad = nil, ""
	c.wants("refused for good")
}

// hiveServer answers what the hive's computer asks and leaves the rest to the fake.
type hiveServer struct {
	next    http.RoundTripper
	teams   string
	status  map[string]int // of a post, by project
	signals []remote.Signal
	bad     string   // a title it refuses, with the whole list
	states  []string // what it heard on /hive/state
}

func (s *hiveServer) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch {
	case strings.HasSuffix(r.URL.Path, "/teams"):
		fmt.Fprint(w, s.teams)
	case strings.HasSuffix(r.URL.Path, "/hive/state"):
		raw, _ := io.ReadAll(r.Body)
		s.states = append(s.states, string(raw))
		w.WriteHeader(204)
	case strings.HasSuffix(r.URL.Path, "/hive/signals"):
		var in struct{ Signals []remote.Signal }
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &in); err != nil || len(in.Signals) == 0 {
			return nil, fmt.Errorf("bad post %s", raw)
		}
		status := s.status[in.Signals[0].Project]
		if s.bad != "" && strings.Contains(string(raw), s.bad) {
			status = 400
		}
		if status == 0 {
			status = 204
			s.signals = append(s.signals, in.Signals...)
		}
		w.WriteHeader(status)
	default:
		return s.next.RoundTrip(r)
	}
	return w.Result(), nil
}

func (s *hiveServer) took() (keys []string) {
	for _, one := range s.signals {
		keys = append(keys, one.Key)
	}
	s.signals = nil
	return keys
}

type hiveCase struct {
	*harness
	s   *hiveServer
	bin string
}

func newHiveCase(t *testing.T) *hiveCase {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture uses shell programs")
	}
	site, h := signedIn(t, "lumen")
	c := &hiveCase{harness: h, bin: t.TempDir(), s: &hiveServer{next: site.Client().Transport, status: map[string]int{}}}
	site.Projects["lumen"] = []map[string]any{
		{"id": "shop", "repo_keys": []string{"github.com/org/shop"}}, {"id": "blog", "repo_keys": []string{"github.com/org/blog"}},
		{"id": "away", "repo_keys": []string{"github.com/org/away"}}}
	h.mapped(t, accA, "lumen", "shop", t.TempDir())
	h.mapped(t, accA, "lumen", "blog", t.TempDir())
	c.s.teams = `{"items":[{"name":"hive","kind":"hive","projects":["shop","blog","away"],"enabled":true,"device":"` + h.e.st.Accounts[accA].Devices["lumen"].DeviceID + `"}]}`
	h.e.hub.HTTP = &http.Client{Transport: c.s}
	h.e.noteFeatures(accA, "lumen", map[string]any{"features": []any{HiveFeature}})
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	c.program("gh", `echo "$@" | tr '\n' ' ' >> "$(dirname "$0")/gh.calls"
for a in "$@"; do case "$a" in name=*) cat "$(dirname "$0")/${a#name=}.json"; esac; done`)
	c.gitHub("shop", `[]`, `[]`)
	c.gitHub("blog", `[]`, `[]`)
	return c
}

func (c *hiveCase) program(name, script string) {
	c.t.Helper()
	must(c.t, os.WriteFile(filepath.Join(c.bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700))
}

func (c *hiveCase) gitHub(repo, issues, commits string) {
	c.t.Helper()
	must(c.t, os.WriteFile(filepath.Join(c.bin, repo+".json"), []byte(`{"data":{"repository":{"issues":{"nodes":`+issues+`},"defaultBranchRef":{"name":"main","target":{"history":{"nodes":`+commits+`}}}}}}`), 0o600))
}

func (c *hiveCase) look() []string {
	c.t.Helper()
	c.e.lookAround(c.t.Context(), accA, "lumen")
	return c.s.took()
}

func (c *hiveCase) wants(when string, want ...string) {
	c.t.Helper()
	got := c.look()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		c.t.Fatalf("%s: %q, want %q", when, got, want)
	}
}

func ghCommit(letter, state string) string {
	return `{"oid":"` + strings.Repeat(letter, 40) + `","statusCheckRollup":` + state + `}`
}

func TestLookAtGitHub(t *testing.T) {
	c := newHiveCase(t)
	old := `{"number":4,"title":"Old","authorAssociation":"NONE"}`
	fail, ok, busy := `{"state":"FAILURE"}`, `{"state":"SUCCESS"}`, `{"state":"PENDING"}`
	c.gitHub("shop", `[`+old+`]`, `[`+ghCommit("a", fail)+`]`)
	c.wants("the first look posts no history, but a main that is red now", "github:org/shop:check:"+strings.Repeat("a", 40))
	long := strings.Repeat("ü", 150)
	c.gitHub("shop", `[{"number":7,"title":"`+long+`","authorAssociation":"NONE"},{"number":6,"title":"Ours\n token=ghp_abcdefghijklmnopqrstuvwxyz0123456789","authorAssociation":"MEMBER"},`+old+`]`,
		`[`+ghCommit("c", busy)+`,`+ghCommit("b", fail)+`,`+ghCommit("a", fail)+`]`)
	c.gitHub("blog", `[{"number":1,"title":"Broken","authorAssociation":"CONTRIBUTOR"}]`, `[]`)
	c.s.status["shop"] = 503
	c.e.lookAround(t.Context(), accA, "lumen")
	if one := c.s.signals; len(one) != 1 || one[0].Key != "github:org/blog:issue:1" || !one[0].Outside {
		t.Fatalf("one project at a time, and who once sent a change is a stranger: %+v", one)
	}
	c.s.signals = nil
	delete(c.s.status, "shop")
	c.e.lookAround(t.Context(), accA, "lumen")
	said := map[string]remote.Signal{}
	for _, s := range c.s.signals {
		said[s.Key] = s
	}
	c.s.signals = nil
	stranger, ours, check := said["github:org/shop:issue:7"], said["github:org/shop:issue:6"], said["github:org/shop:check:"+strings.Repeat("b", 40)]
	if len(said) != 3 || !stranger.Outside || stranger.Ref != "7" || stranger.Title != strings.Repeat("ü", 100) || stranger.Project != "shop" ||
		ours.Outside || ours.Kind != "github_issue" || strings.Contains(ours.Title, "ghp_") || strings.Contains(ours.Title, "\n") ||
		check.Outside || check.Kind != "github_check" || check.Ref != strings.Repeat("b", 40) {
		t.Fatalf("%+v", said)
	}
	c.wants("nothing is said twice")
	c.gitHub("shop", `[]`, `[`+ghCommit("e", ok)+`,`+ghCommit("d", fail)+`]`)
	c.wants("what a later commit repaired")
	calls, err := os.ReadFile(filepath.Join(c.bin, "gh.calls"))
	if err != nil || strings.Contains(string(calls), "away") || strings.Contains(string(calls), "mutation") ||
		!strings.HasPrefix(string(calls), "api graphql --hostname github.com -f owner=org -f name=") {
		t.Fatalf("%v %s", err, calls)
	}
}

// The server has to hear that main was red before it hears of what landed on it.
func TestLookSaysTheOldestCheckFirst(t *testing.T) {
	c := newHiveCase(t)
	c.look()
	fail := `{"state":"FAILURE"}`
	c.gitHub("shop", `[]`, `[`+ghCommit("b", fail)+`,`+ghCommit("a", fail)+`]`)
	if got := c.look(); len(got) != 2 || !strings.HasSuffix(got[0], strings.Repeat("a", 40)) {
		t.Fatalf("%q", got)
	}
}

// A project the server does not take is not tried for ever.
func TestLookGivesUpARefusedProject(t *testing.T) {
	c := newHiveCase(t)
	c.look()
	c.gitHub("shop", `[{"number":1,"title":"A","authorAssociation":"NONE"}]`, `[]`)
	c.s.status["shop"] = 404
	c.wants("refused")
	delete(c.s.status, "shop")
	c.wants("refused before")
}

func TestLookOnlyOnItsComputer(t *testing.T) {
	c := newHiveCase(t)
	c.look()
	c.gitHub("shop", `[{"number":1,"title":"A","authorAssociation":"NONE"}]`, `[]`)
	here := c.s.teams
	for name, teams := range map[string]string{
		"off":       strings.Replace(here, "true", "false", 1),
		"elsewhere": strings.Replace(here, `"device":"`, `"device":"x`, 1),
		"a team":    strings.Replace(here, `"kind":"hive"`, `"kind":""`, 1),
		"none":      `{"items":[]}`,
	} {
		c.s.teams = teams
		c.wants(name)
	}
	c.s.teams = here
	c.e.noteFeatures(accA, "lumen", map[string]any{"features": []any{}})
	c.wants("an older server")
	c.e.noteFeatures(accA, "lumen", map[string]any{"features": []any{HiveFeature}})
	c.wants("here", "github:org/shop:issue:1")
}

// An owner chooses how often it looks, and a shorter time counts from the next round on.
func TestLookAsOftenAsChosen(t *testing.T) {
	c := newHiveCase(t)
	often := func(minutes string) {
		c.s.teams = strings.Replace(c.s.teams, `"kind":"hive"`, `"kind":"hive","look_minutes":`+minutes, 1)
	}
	issue := 0
	looks := func(rounds int) (out string) {
		for range rounds {
			issue++
			c.gitHub("shop", fmt.Sprintf(`[{"number":%d,"title":"A","authorAssociation":"NONE"}]`, issue), `[]`)
			out += map[bool]string{true: "x", false: "."}[len(c.look()) > 0]
		}
		return out
	}
	c.look()
	if got := looks(2); got != "xx" {
		t.Errorf("a server that does not say: %s", got)
	}
	often("60")
	if got := looks(9); got != "x...x...x" {
		t.Errorf("60 minutes: %s", got)
	}
	c.s.teams = strings.Replace(c.s.teams, `"look_minutes":60`, `"look_minutes":30`, 1)
	if got := looks(4); got != ".x.x" {
		t.Errorf("30 minutes: %s", got)
	}
}

// The owner's pages hear what is connected here: numbers, and never whose it is.
func TestHiveState(t *testing.T) {
	c := newHiveCase(t)
	t.Setenv("PI_CODING_AGENT_DIR", c.bin)
	must(t, os.WriteFile(filepath.Join(c.bin, "auth.json"), []byte(`{"openai-codex":{"type":"api_key","key":"secret-key"}}`), 0o600))
	allowChat(t, c.harness, c.site.URL, "lumen", "shop", "blog")
	allowChat(t, c.harness, c.site.URL, "elsewhere", "shop")
	say := func(role string) (got remote.HiveState, raw string) {
		t.Helper()
		c.s.states = nil
		c.e.sayHiveState(t.Context(), accA, CompanyView{Slug: "lumen", Role: role, Features: []string{HiveStateFeature}})
		if len(c.s.states) == 0 {
			return got, ""
		}
		must(t, json.Unmarshal([]byte(c.s.states[0]), &got))
		return got, c.s.states[0]
	}
	c.program("wacli", `echo '{"success":true,"data":{"authenticated":true}}'`)
	got, raw := say("owner")
	want := []remote.HiveAccount{{Name: "github", Connected: true}, {Name: "claude"}, {Name: "chatgpt", Connected: true}, {Name: "whatsapp", Connected: true}, {Name: "gmail"}}
	if !slices.Equal(got.Accounts, want) || got.Projects.On || got.Projects.Here != 2 || got.LookedAt != "" { // the chat is of another company
		t.Errorf("%s", raw)
	}
	allowChat(t, c.harness, c.site.URL, "lumen", "shop", "blog")
	c.look()
	if got, raw = say("member"); got.Accounts[3].Allowed != 1 || got.LookedAt == "" {
		t.Errorf("the hive's computer: %s", raw)
	}
	for _, word := range []string{"secret-key", "customer", "551199", c.bin} {
		if strings.Contains(raw, word) {
			t.Errorf("said %q: %s", word, raw)
		}
	}
	// The phone signed out: it is there and does not work.
	c.program("wacli", `echo '{"success":true,"data":{"authenticated":false}}'`)
	if got, raw = say("owner"); got.Accounts[3].Connected {
		t.Errorf("signed out: %s", raw)
	}
	c.s.teams = `{"items":[]}`
	if _, raw = say("member"); raw != "" {
		t.Errorf("a member's own computer says %s", raw)
	}
	c.e.sayHiveState(t.Context(), accA, CompanyView{Slug: "lumen", Role: "owner"})
	if len(c.s.states) != 0 {
		t.Error("an older server heard it")
	}
}

// Many new messages of a chat are one signal, without a word or a number.
func TestLookAtChats(t *testing.T) {
	c := newHiveCase(t)
	allowChat(t, c.harness, c.site.URL, "lumen", "shop", "blog")
	c.program("wacli", `case "$*" in *"auth status") echo '{"success":true,"data":{"authenticated":true}}';;
*sync*) echo '{"success":true,"data":{}}';;
*) cat "$(dirname "$0")/chat.json"; esac`)
	chat := func(ids ...string) {
		t.Helper()
		var rows []string
		for _, id := range ids { // the id is its minute
			rows = append(rows, `{"ChatJID":"5511991234567@s.whatsapp.net","MsgID":"m`+id+`","Timestamp":"2026-12-29T10:`+id+`:00Z","Text":"The total is wrong"}`)
		}
		must(t, os.WriteFile(filepath.Join(c.bin, "chat.json"), []byte(`{"success":true,"data":{"messages":[`+strings.Join(rows, ",")+`]}}`), 0o600))
	}
	chat("05", "04")
	c.wants("the first look posts no history")
	chat("08", "07", "06", "05", "04")
	c.s.status["shop"] = 500
	c.wants("the server is away")
	delete(c.s.status, "shop")
	c.e.lookAround(t.Context(), accA, "lumen")
	if len(c.s.signals) != 1 {
		t.Fatalf("%+v", c.s.signals)
	}
	got := c.s.signals[0]
	c.s.signals = nil
	if got.Kind != "whatsapp" || got.Project != "shop" || !got.Outside || got.Title != "" || !strings.HasPrefix(got.Key, "ref_") || !strings.HasPrefix(got.Ref, "chat_") {
		t.Fatalf("%+v", got)
	}
	chat("08", "05", "03") // some were deleted, and an older one comes into view
	c.wants("nothing new")
	left, err := filepath.Glob(filepath.Join(c.e.opt.Layout.State, "hive", "*.json"))
	if err != nil || len(left) != 1 {
		t.Fatal(left, err)
	}
	raw, _ := os.ReadFile(left[0])
	for _, word := range []string{"551199", "total", "customer", "m08"} {
		if strings.Contains(string(raw), word) {
			t.Errorf("the file has %q: %s", word, raw)
		}
	}
}

// Every project gets a whole clone, and one that stopped in the middle leaves none.
func TestKeepProjects(t *testing.T) {
	c := newHiveCase(t)
	git, err := exec.LookPath("git")
	must(t, err)
	c.program("git", `case "$*" in
*" clone "*/broken.git*) for last; do :; done; mkdir "$last"; exit 1;;
*" clone "*) for last; do url=$at; at=$last; done; `+git+` init -q "$last" && `+git+` -C "$last" config remote.origin.url "$url"; exit;;
*" fetch "*) pwd >> "$(dirname "$0")/fetched"; exit;;
esac
exec `+git+` "$@"`)
	view, err := c.e.HiveProjects(t.Context(), "lumen")
	must(t, err)
	base := view.Folder
	must(t, os.MkdirAll(filepath.Join(base, hiveCloneTemp+"old"), 0o700))
	must(t, os.MkdirAll(filepath.Join(base, "taken"), 0o700))
	c.site.Projects["lumen"] = append(c.site.Projects["lumen"], map[string]any{"id": "taken", "repo_keys": []string{"github.com/other/taken"}},
		map[string]any{"id": "broken", "repo_keys": []string{"github.com/org/broken"}}, map[string]any{"id": "none"})
	keep := func() { c.e.keepProjects(t.Context(), accA, "lumen") }
	keep()
	if got := c.e.Companies()[0].Projects; got["away"] != "" {
		t.Fatal("cloned without being asked")
	}
	if _, err := c.e.KeepHiveProjects(t.Context(), "acc_other", "lumen", true); !errors.Is(err, ErrAccountChanged) {
		t.Fatal(err)
	}
	view, err = c.e.KeepHiveProjects(t.Context(), accA, "lumen", true)
	if err != nil || !view.On || len(view.Projects) != 6 || view.Projects[2].Folder != "" || view.Projects[2].Error != "" {
		t.Fatal(view, err)
	}
	keep()
	view, err = c.e.HiveProjects(t.Context(), "lumen")
	must(t, err)
	base, err = filepath.EvalSymlinks(base)
	must(t, err)
	at := map[string]HiveProject{}
	for _, p := range view.Projects {
		at[p.ID] = p
	}
	if at["away"].Folder != filepath.Join(base, "away") || at["taken"].Folder != filepath.Join(base, "other-taken") || at["broken"].Folder != "" ||
		at["broken"].Error == "" || at["none"].Error == "" || at["shop"].Error != "" {
		t.Fatalf("%+v", view)
	}
	left, _ := os.ReadDir(base)
	if len(left) != 3 {
		t.Errorf("a stopped clone left something: %v", left)
	}
	fetched, _ := os.ReadFile(filepath.Join(c.bin, "fetched"))
	if strings.Count(string(fetched), "\n") != 2 { // shop and blog
		t.Errorf("fetched %q", fetched)
	}
	// A clone that is there and lost its place on the map is taken again.
	_, err = c.e.MapProject(accA, "lumen", "away", "")
	must(t, err)
	view, err = c.e.KeepHiveProjects(t.Context(), accA, "lumen", true)
	must(t, err)
	keep()
	if got := c.e.Companies()[0].Projects["away"]; got != filepath.Join(base, "away") {
		t.Errorf("%q", got)
	}
	_, err = c.e.KeepHiveProjects(t.Context(), accA, "lumen", false)
	must(t, err)
	if view, _ = c.e.HiveProjects(t.Context(), "lumen"); view.On || view.Projects[2].Folder == "" {
		t.Errorf("%+v", view)
	}
}

// The accepted commit of a person's work goes to a branch of its own, and only there.
func TestPushWork(t *testing.T) {
	l := newLandCase(t)
	l.e.noteFeatures(accA, "lumen", map[string]any{"features": []any{HiveFeature}})
	l.a = TeamAct{ID: actID, Team: "w-" + strings.Repeat("a", 15), Project: "web", Branch: "megamind/task00000000001", Act: "branch", Commit: l.a.Commit}
	for name, change := range map[string]func(*TeamAct){
		"main":      func(a *TeamAct) { a.Branch = "main" },
		"a path":    func(a *TeamAct) { a.Branch = "megamind/../main" },
		"a command": func(a *TeamAct) { a.Command = "true" },
		"the hive":  func(a *TeamAct) { a.Team = "hive" },
	} {
		bad := l.a
		change(&bad)
		if l.e.startTeamAct(accA, "lumen", "this-device", signedLand(bad)) != "invalid_request" {
			t.Errorf("took %s", name)
		}
	}
	l.write(".git/hooks/pre-push", "#!/bin/sh\necho ran > "+l.marker+"\n")
	l.run()
	l.post("done")
	l.notRun()
	there := func() string { return l.git("--git-dir="+l.origin, "rev-parse", l.a.Branch) }
	if there() != l.a.Commit || l.tip() != l.base {
		t.Fatal("not on its branch, or main moved")
	}
	// Somebody added to the branch: it is not taken back.
	l.write("file", "a person's")
	person := l.commit("person")
	l.git("push", "origin", person+":refs/heads/"+l.a.Branch)
	l.git("checkout", "-b", "again", l.base)
	l.write("other", "second")
	l.a.Commit, l.a.ID = l.commit("second"), actID
	must(t, os.RemoveAll(l.e.teamActsDir()))
	l.startStatus.Store(0)
	l.run()
	if out := l.post("failed"); there() != person || !strings.Contains(out["output"].(string), "only on this computer") {
		t.Fatal("lost a commit", out)
	}
}

// A person sees exactly the commits that go on main.
func TestShowLanding(t *testing.T) {
	c := newTeamFix(t)
	c.sh(c.repo, `git init -q --bare -b trunk ../origin.git; git remote add origin "$PWD/../origin.git"; git push -q origin HEAD:trunk`)
	if got := c.e.RemoteBranch(t.Context(), "lumen", "web"); got != "trunk" {
		t.Fatalf("branch %q", got)
	}
	commit := c.sh(c.repo, `git -c user.name=a -c user.email=a@x commit -qm two --allow-empty; echo first > b.txt; git add .; git -c user.name=a -c user.email=a@x commit -qm three; git rev-parse HEAD`)
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/teams/acts/"+actID) {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(server.Close)
	c.e.hub.HTTP = &http.Client{Transport: teamTransport{server.URL, http.DefaultTransport}}
	c.begin("command1", hiveRun)
	must(t, c.e.ShowLanding(t.Context(), "command1", "web", actID, commit, ""))
	if diff, _ := body["diff"].(string); body["state"] != "changes" || !strings.Contains(diff, "+first") || !strings.Contains(body["files"].(string), "b.txt") || body["cut"] != false {
		t.Fatalf("%v", body)
	}
	must(t, c.e.ShowLanding(t.Context(), "command1", "web", actID, commit, c.sh(c.repo, "git rev-parse HEAD~1")))
	if diff, _ := body["diff"].(string); !strings.Contains(diff, "-first") {
		t.Fatalf("not the way back: %v", body)
	}
	if c.e.ShowLanding(t.Context(), "command1", "web", actID, strings.Repeat("a", 40), "") == nil {
		t.Error("showed a commit that is not here")
	}
}
