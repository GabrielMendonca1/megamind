package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"megamind/node/internal/remote"
)

// Pause before mm has exported anything. The commit made in the first
// session is still HEAD in the copy, but isn't the project's starting HEAD.
func TestSecondResumedCommitHasRef(t *testing.T) {
	c := newTeamFix(t)
	if res := c.seamWorker("command1", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	want := c.seamCommit("command1", "half")
	c.seamServer(409, `{"error":"conflict"}`)
	c.e.sweepTeams(t.Context())
	c.e.sweepTeams(t.Context())
	if c.live("command1") != nil {
		t.Fatal("still running")
	}
	ends := c.seamServer(200, nothingNew)
	if res := c.seamWorker("command2", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	branch := c.live("command2").branch()
	end := c.seamEnd("command2", ends)
	if end.Status != "done" || end.Commit != want {
		t.Fatal(end)
	}
	refs := c.sh(c.repo, "git for-each-ref --format='%(refname)' --points-at="+want)
	if !strings.Contains(refs, "refs/megamind/"+branch) || end.Branch != branch {
		t.Errorf("mm reports %s as done, branch %q, holding refs %q", want, end.Branch, refs)
	}
}

// The server says the retry began at an accepted commit. A matching hash
// alone is not enough: worktree contents can differ, even for tracked files.
func TestSecondReadRetryAtCleanCommit(t *testing.T) {
	c := newTeamFix(t)
	ends := c.seamServer(200, nothingNew)
	accepted := c.sh(c.repo, "git rev-parse HEAD")
	at := func(a *teamRunArgs) { a.Commit = accepted }
	if res := c.seamWorker("command1", workerA, "read", at); !res.OK {
		t.Fatal(res)
	}
	_, err := c.shell(c.live("command1"), "echo experiment > a.txt")
	must(t, err)
	c.seamEnd("command1", ends) // server rejects this stale report and retries
	if res := c.seamWorker("command2", workerA, "read", at); !res.OK {
		t.Fatal(res)
	}
	out, err := c.shell(c.live("command2"), "cat a.txt")
	must(t, err)
	if out != "one\n" {
		t.Errorf("asked to verify %s, read %q from the previous experiment", accepted, out)
	}
}

// Replay the same ordering as the server's TestSecondApprovalInFlight. A
// report sees the correction while the previous request is on the wire.
func TestSecondApprovalInFlight(t *testing.T) {
	c := newTeamFix(t)
	if res := c.seamWorker("command1", workerA, "change", nil); !res.OK {
		t.Fatal(res)
	}
	arrived, resume := make(chan struct{}), make(chan struct{})
	var corrected atomic.Bool
	var seen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/approvals") {
			var ask struct {
				Seen *int `json:"seen"`
			}
			if err := json.NewDecoder(r.Body).Decode(&ask); err != nil {
				t.Error(err)
			}
			close(arrived)
			<-resume
			// The hub currently has only the mutable run cursor. A cursor
			// captured by this request instead must still be zero.
			if seen.Load() < 1 || ask.Seen != nil && *ask.Seen < 1 {
				w.WriteHeader(409)
				return
			}
			fmt.Fprint(w, `{"id":"stale"}`)
			return
		}
		var in remote.TeamRunReport
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Seen == nil {
			t.Errorf("poll: %v", err)
			w.WriteHeader(400)
			return
		}
		seen.Store(int64(*in.Seen))
		if corrected.Load() && *in.Seen == 0 {
			fmt.Fprint(w, `{"news":[{"seq":1,"kind":"correction","by":"Ana","text":"Do not publish"}]}`)
			return
		}
		fmt.Fprint(w, nothingNew)
	}))
	defer srv.Close()
	c.e.hub.HTTP = &http.Client{Transport: teamTransport{srv.URL, http.DefaultTransport}}
	result := make(chan error, 1)
	go func() {
		_, err := c.e.TeamApproval(t.Context(), "command1", "Publish", "Ready", "make publish")
		result <- err
	}()
	select {
	case <-arrived:
	case err := <-result:
		t.Fatalf("approval did not start: %v", err)
	}
	corrected.Store(true)
	err := c.e.TeamReport(t.Context(), "command1", "done", goodReport)
	var refusal *TeamError
	if !errors.As(err, &refusal) || refusal.Code != "task_changed" {
		t.Errorf("report: %v", err)
	}
	if err := c.e.workingTeamRun(t.Context(), c.live("command1"), 0, ""); err != nil {
		t.Error(err)
	}
	close(resume)
	if err := <-result; err == nil {
		t.Error("approval sent without its own revision: the report's refusal made the old request look current")
	}
}
