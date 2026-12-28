package engine

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/remote"
)

// Each test states what docs/design/workers.md asks for.
// The first two show what mm does with bytes the server sends today; the test
// that fails for them is in server/internal/megamind/workers_seam_test.go.

func (c *teamFix) seamWorker(command, team, access string, change func(*teamRunArgs)) remote.Result {
	args := teamRunArgs{Kind: "work", Team: team, Task: teamTask, Project: "web", Model: "a/b", Prompt: "do it", Worker: true, Access: access}
	if change != nil {
		change(&args)
	}
	raw, _ := json.Marshal(map[string]any{"team_run": args})
	return c.e.runners.execute(c.t.Context(), c.runner, remote.Command{ID: command, Kind: "open", Args: raw, Task: strings.TrimPrefix(team, "w-")}, c.clock.Now().Add(time.Minute))
}

// seamServer answers every "working" with exactly these bytes, and keeps the ends.
func (c *teamFix) seamServer(status int, working string) *[]remote.TeamRunReport {
	ends := &[]remote.TeamRunReport{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in remote.TeamRunReport
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.State == "ended" {
			c.mu.Lock()
			*ends = append(*ends, in)
			c.mu.Unlock()
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, working)
	}))
	c.t.Cleanup(server.Close)
	c.e.hub.HTTP = &http.Client{Transport: teamTransport{server.URL, http.DefaultTransport}}
	return ends
}

const nothingNew = `{"news":[]}`

func (c *teamFix) seamCommit(command, name string) string {
	c.t.Helper()
	out, err := c.shell(c.live(command), "echo "+name+" > "+name+".txt && git add . && git commit -qm "+name+" && git rev-parse HEAD")
	if err != nil {
		c.t.Fatalf("%s %v", out, err)
	}
	return strings.TrimSpace(out)
}

func (c *teamFix) seamEnd(command string, ends *[]remote.TeamRunReport) remote.TeamRunReport {
	c.t.Helper()
	must(c.t, c.e.TeamReport(c.t.Context(), command, "done", goodReport))
	c.e.sweepTeams(c.t.Context())
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(*ends) == 0 {
		c.t.Fatal("no end")
	}
	return (*ends)[len(*ends)-1]
}

// Whatever a label looks like, it never keeps a worker from its corrections or its report.
func TestSeamNewsOfATitleWithALineBreak(t *testing.T) {
	c := newTeamFix(t)
	if res := c.seamWorker("command1", workerA, "read", nil); !res.OK {
		t.Fatal(res)
	}
	c.seamServer(200, `{"news":[{"seq":1,"kind":"finding","by":"the worker of Check\nlogs","text":"The total lives in sum.go"}]}`)
	must(t, c.e.TeamReport(t.Context(), "command1", "done", goodReport))
}

// The second run after a correction finds that the work already follows it.
func TestSeamSecondRunWithoutANewCommitKeepsTheBranch(t *testing.T) {
	c := newTeamFix(t)
	ends := c.seamServer(200, nothingNew)
	if res := c.seamWorker("command1", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	x := c.seamCommit("command1", "fix")
	first := c.seamEnd("command1", ends)
	if first.Commit != x || first.Branch == "" {
		t.Fatalf("%+v", first)
	}
	if res := c.seamWorker("command2", workerA, "change", func(a *teamRunArgs) { a.Commit = x }); !res.OK {
		t.Fatal(res)
	}
	second := c.seamEnd("command2", ends)
	t.Logf("second end: commit %.12s branch %q; in the project %s", second.Commit, second.Branch, c.sh(c.repo, "git for-each-ref --format='%(refname) %(objectname:short)' refs/heads/team"))
	if second.Commit != x || second.Branch != first.Branch {
		t.Errorf("the branch is there, but the server is told %q", second.Branch)
	}
}

// The server sends the accepted commit and writes down that the worker began there.
func TestSeamReadWorkerRunsAgainAtTheAcceptedCommit(t *testing.T) {
	c := newTeamFix(t)
	ends := c.seamServer(200, nothingNew)
	if res := c.seamWorker("command1", workerA, "read", nil); !res.OK {
		t.Fatal(res)
	}
	c.seamEnd("command1", ends)
	c.sh(c.repo, "echo accepted > a.txt && git add . && git -c user.name=a -c user.email=a@x commit -qm accepted")
	accepted := c.sh(c.repo, "git rev-parse HEAD")
	if res := c.seamWorker("command2", workerA, "read", func(a *teamRunArgs) { a.Commit = accepted }); !res.OK {
		t.Fatal(res)
	}
	out, _ := c.shell(c.live("command2"), "cat a.txt")
	if r := c.live("command2"); r.Base != accepted || out != "accepted\n" {
		t.Errorf("told to begin at %.12s, works at %.12s and reads %q", accepted, r.Base, out)
	}
}

// Everything is stopped while a worker works, and the person resumes the task.
func TestSeamResumeAfterStopKeepsTheWork(t *testing.T) {
	for _, more := range []bool{true, false} {
		c := newTeamFix(t)
		if res := c.seamWorker("command1", workerA, "change", nil); !res.OK {
			t.Fatal(res)
		}
		c.seamCommit("command1", "half")
		c.seamServer(409, `{"error":"conflict"}`)
		c.e.sweepTeams(t.Context())
		c.e.sweepTeams(t.Context())
		if c.live("command1") != nil {
			t.Fatal("not given up")
		}
		ends := c.seamServer(200, nothingNew)
		if res := c.seamWorker("command2", workerA, "change", nil); !res.OK {
			t.Fatal(res)
		}
		if more {
			c.seamCommit("command2", "rest")
		}
		if end := c.seamEnd("command2", ends); end.Status != "done" || end.Commit == "" {
			t.Errorf("another commit %v: the finished work ends as %s: %.120q", more, end.Status, end.Text)
		}
	}
}

// Which ref holds an accepted commit, and what is left when branches are cleaned.
func TestSeamAcceptedCommitAfterBranchesArePruned(t *testing.T) {
	c := newTeamFix(t)
	ends := c.seamServer(200, nothingNew)
	if res := c.seamWorker("command1", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	x := c.seamCommit("command1", "fix")
	c.seamEnd("command1", ends)
	t.Log("held by: " + c.sh(c.repo, "git for-each-ref --contains "+x))
	begin := func(command, team, kind string) remote.Result {
		return c.seamWorker(command, team, "change", func(a *teamRunArgs) { a.Kind, a.Commit = kind, x })
	}
	if a, b := begin("command2", workerB, "work"), begin("command3", workerA, "review"); !a.OK || !b.OK {
		t.Fatal("with its branch", a, b)
	}
	c.sh(c.repo, "git branch -D $(git branch --format='%(refname:short)' --list 'team/*')")
	if res := begin("command4", "w-workerfixture04", "work"); !res.OK {
		t.Error("branch deleted, before gc: ", res)
	}
	c.sh(c.repo, "git branch -D $(git branch --format='%(refname:short)' --list 'team/*') 2>/dev/null; git reflog expire --expire=now --all && git gc -q --prune=now")
	if res := begin("command5", "w-workerfixture05", "work"); !res.OK {
		t.Errorf("branch deleted and gc: a worker cannot begin: %+v", res)
	}
	if res := begin("command6", workerA, "review"); !res.OK {
		t.Errorf("branch deleted and gc: a review cannot begin: %+v", res)
	}
}

// The session took the steer into its queue; the model has not read it.
func TestSeamApprovalBeforeTheCorrectionWasRead(t *testing.T) {
	c := newTeamFix(t)
	if res := c.seamWorker("command1", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	id := c.workerSession("command1")
	c.seamServer(200, `{"news":[{"seq":1,"kind":"correction","by":"Ana","text":"Not to main"}]}`)
	c.e.sweepTeams(t.Context())
	d, err := c.e.collect(t.Context(), id, false, false)
	must(t, err)
	must(t, c.e.AckDelivery(t.Context(), id, d.Token))
	r := c.live("command1")
	if r.Delivered != 1 || r.Read != 0 || len(r.Unread) != 1 {
		t.Fatalf("delivered %d read %d", r.Delivered, r.Read)
	}
	asked, _ := c.seamAsks()
	_, err = c.e.TeamApproval(t.Context(), "command1", "Push", "it is right", "git push origin HEAD:main")
	var refused *TeamError
	if !errors.As(err, &refused) || *asked != 0 {
		t.Errorf("the person is asked for what the correction forbids: asked %d, %v", *asked, err)
	}
}

// seamAsks answers a poll with nothing new, and keeps the approvals.
func (c *teamFix) seamAsks() (*int, *remote.TeamApproval) {
	asked, ask := new(int), &remote.TeamApproval{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/approvals") {
			*asked++
			_ = json.NewDecoder(r.Body).Decode(ask)
			_, _ = io.WriteString(w, `{"id":"abc"}`)
			return
		}
		_, _ = io.WriteString(w, `{"news":[]}`) // mm says seen 1: nothing is newer
	}))
	c.t.Cleanup(server.Close)
	c.e.hub.HTTP = &http.Client{Transport: teamTransport{server.URL, http.DefaultTransport}}
	return asked, ask
}

func TestSeamApprovalFromTheAcceptedCommit(t *testing.T) {
	c := newTeamFix(t)
	ends := c.seamServer(200, nothingNew)
	if res := c.seamWorker("command1", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	x := c.seamCommit("command1", "fix")
	c.seamEnd("command1", ends)
	if res := c.seamWorker("command2", workerB, "change", func(a *teamRunArgs) { a.Commit = x }); !res.OK {
		t.Fatal(res)
	}
	_, ask := c.seamAsks()
	if _, err := c.e.TeamApproval(t.Context(), "command2", "Go", "it is right", "git push origin HEAD:main"); err != nil {
		t.Fatal(err)
	}
	if main := c.sh(c.repo, "git rev-parse main"); ask.Commit != x || ask.Base != main || c.sh(c.repo, "git rev-parse "+ask.Branch) != x || !strings.Contains(ask.Diff, "+fix") {
		t.Errorf("%+v", ask)
	}
}

func TestSeamWorkerIsToldOfNoMemory(t *testing.T) {
	c := newTeamFix(t)
	ends := c.seamServer(200, nothingNew)
	for _, command := range []string{"command1", "command2"} {
		if res := c.seamWorker(command, workerA, "read", func(a *teamRunArgs) { a.Prompt = "<so_far>\nYour last session did not finish this.\n</so_far>" }); !res.OK {
			t.Fatal(res)
		}
		if in := c.hosts.launches[len(c.hosts.launches)-1].Input; strings.Contains(in, "memory") {
			t.Errorf("%s is told: %q", command, in)
		}
		if end := c.seamEnd(command, ends); end.Memory != nil {
			t.Errorf("%s sends a memory nobody keeps: %q", command, *end.Memory)
		}
	}
}

// A person's reply in the thread of the task reaches a worker as this.
func TestSeamAPersonIsNotAnotherWorker(t *testing.T) {
	c := newTeamFix(t)
	if res := c.seamWorker("command1", workerA, "read", nil); !res.OK {
		t.Fatal(res)
	}
	id := c.workerSession("command1")
	c.seamServer(200, `{"news":[{"seq":1,"kind":"finding","by":"tester","text":"Leave the invoices of May alone"}]}`)
	c.e.sweepTeams(t.Context())
	d, err := c.e.collect(t.Context(), id, false, false)
	must(t, err)
	if strings.Contains(d.Items[0].Text, "from another worker (tester)") {
		t.Errorf("%q", d.Items[0].Text)
	}
}
