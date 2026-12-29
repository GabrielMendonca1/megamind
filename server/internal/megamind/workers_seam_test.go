//go:build testing

package megamind_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each test states what docs/design/workers.md asks for.
// What mm sends in them is what node/internal/engine/team_worker_seam_test.go shows it sends.

func (c *workCase) working(r teamLaunched, seen int) string {
	c.t.Helper()
	w := c.request("POST", "/api/omni/teams/runs/"+r.id, c.credential, map[string]any{"state": "working", "cost": 0.1, "seen": seen})
	require.Equal(c.t, 200, w.Code, w.Body.String())
	return strings.TrimSpace(w.Body.String())
}

func TestSeamTitleWithALineBreak(t *testing.T) {
	c := newWorkCase(t)
	c.start(reads("Check\nlogs"), reads("B"))
	runs := c.begun()
	c.tool(t, c.credential, "send_message", map[string]any{"session_id": c.opens(runs["Check\nlogs"]), "to": "board", "body": "The total lives in sum.go"})
	raw := c.working(runs["B"], 0)
	t.Log(raw)
	assert.NotContains(t, raw, `Check\nlogs`, "mm refuses the whole answer when by has a line break")
}

func TestSeamSeenNeverGoesBack(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"))
	a := c.begun()["A"]
	c.call("correct_workers", map[string]any{"task": task, "text": "In cents"})
	c.working(a, 1)
	raw := c.working(a, 0)
	t.Log(raw)
	assert.Contains(t, raw, "In cents", "mm says it has not got it, and is not given it")
}

// What the server makes of an end without a branch. The test that fails for it is
// TestSeamSecondRunWithoutANewCommitKeepsTheBranch, in mm.
func TestSeamBranchOfAcceptedWork(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"))
	fix := c.begun()["Fix"]
	branch := "team/" + fix.args["team"].(string) + "/x"
	c.call("correct_workers", map[string]any{"task": task, "text": "In cents"})
	c.reports(fix, "done", teamReport, "seen", 0, "commit", teamCommit, "branch", branch, "changed", true)
	again := c.begun()["Fix"]
	require.Equal(t, teamCommit, again.args["commit"])
	c.reports(again, "done", teamReport, "seen", 1, "commit", teamCommit) // it already followed it: no commit, and mm leaves branch out
	c.reports(c.begun()["Fix"], "done", "Right.", "seen", 1)
	out := c.call("read_workers", map[string]any{"task": task})
	require.Equal(t, teamCommit, out["accepted_commit"])
	t.Logf("work on %s; the Agent reads branch %q and is told of a branch: %v", branch, out["branch"], strings.Contains(c.told(), "work is on the branch"))
}

// The same loss when a later worker starts at the accepted work and adds nothing.
func TestSeamBranchAfterAWorkerThatAddsNothing(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"))
	c.reports(c.begun()["Fix"], "done", teamReport, "seen", 0, "commit", teamCommit, "branch", "team/x/y", "changed", true)
	c.reports(c.begun()["Fix"], "done", "Right.", "seen", 0)
	require.Equal(t, "team/x/y", c.call("read_workers", map[string]any{"task": task})["branch"])
	c.call("start_workers", map[string]any{"task": task, "workers": []any{changes("Ship")}})
	c.reports(c.begun()["Ship"], "done", teamReport, "seen", 0, "commit", teamCommit)
	c.reports(c.begun()["Ship"], "done", "Right.", "seen", 0)
	t.Logf("the Agent reads branch %q", c.call("read_workers", map[string]any{"task": task})["branch"])
}

// A read worker began before the change was accepted, and its second run is sent
// the accepted commit. mm keeps the old copy, so nobody looked at the change.
func TestSeamDoneAfterAReadWorkerRanAgain(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"), reads("Docs"))
	runs := c.begun()
	require.Equal(t, "", runs["Docs"].args["commit"])
	c.reports(runs["Fix"], "done", teamReport, "seen", 0, "commit", teamCommit, "branch", "team/x/y")
	c.reports(c.begun()["Fix"], "done", "Right.", "seen", 0)
	c.call("correct_workers", map[string]any{"task": task, "text": "In cents"})
	c.reports(runs["Docs"], "done", teamReport, "seen", 0)
	again := c.begun()["Docs"]
	require.Equal(t, teamCommit, again.args["commit"], "the server takes it for one that begins there")
	c.reports(again, "done", teamReport, "seen", 1)
	out := c.call("end_workers", map[string]any{"task": task, "status": "done", "result": "Fixed"})
	t.Log("the server ends the task: ", out["state"])
}

// The person goes on from another of their computers.
func TestSeamAnotherComputerOfThePerson(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"))
	c.reports(c.begun()["Fix"], "done", teamReport, "seen", 0, "commit", teamCommit, "branch", "team/x/y")
	c.reports(c.begun()["Fix"], "done", "Right.", "seen", 0)
	c.call("start_workers", map[string]any{"task": task, "workers": []any{changes("Ship")}})
	ship := c.begun()["Ship"]

	first := c.credential
	second, device := c.enroll(t)
	omniHello(t, c.omniTestAPI, second, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Second laptop", "features": []string{"teams_v1", "workers_v1"}, "mapped_projects": []any{"mainframe"}})
	c.credential, c.chat = second, uuid.NewString()
	c.hello(c.chat)
	raw := omniJSON(t, c.mcpCall(c.credential, "start_workers", map[string]any{"session_id": c.chat, "task": task, "budget_usd": 30.0, "workers": []any{reads("Check")}}), 200)["result"].(map[string]any)
	if raw["isError"] != nil {
		t.Log("refused: ", raw)
		return
	}
	check, ok := c.begun()["Check"]
	require.True(t, ok)
	assert.NotEqual(t, teamCommit, check.args["commit"], "the second computer is told to begin at a commit that only the first one has")

	w := c.request("POST", "/api/omni/teams/runs/"+ship.id+"/approvals", first, map[string]any{"title": "Merge", "why": "Right", "command": "git push origin HEAD:main", "commit": teamCommit})
	require.Equal(t, 200, w.Code, w.Body.String())
	at := c.text("SELECT json_extract(data, '$.device') FROM items WHERE place = 'approval'")
	assert.NotEqual(t, device, at, "the first computer asks, and the command would run on the second, which has no such commit")
}

// mm fails to start a run whose commit it does not have. What the person hears.
func TestSeamCommitThatIsNotThere(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"))
	for range 3 {
		_, _ = c.app.DB().NewQuery("UPDATE items SET data = json_remove(data, '$.next_at') WHERE place = 'board' AND kind = 'ask'").Execute()
		_, _ = c.app.DB().NewQuery("UPDATE mm_device_commands SET available_at = created").Execute()
		c.call("start_workers", map[string]any{"task": task, "max_parallel": 2})
		for _, v := range omniJSON(t, c.request("GET", operatorCommands, c.credential, nil), 200)["items"].([]any) {
			cmd := v.(map[string]any)
			require.Equal(t, 204, c.request("POST", operatorCommands+"/"+cmd["id"].(string)+"/result", c.credential, map[string]any{"ok": false, "error_code": "copy_failed"}).Code)
		}
	}
	t.Log(c.told())
}

// Texts within the limits of the tools fit the command together, also those JSON writes longer.
func TestSeamTextsWithinTheirLimits(t *testing.T) {
	c := newWorkCase(t)
	w := reads("Page")
	w["brief"] = strings.Repeat("<li class=\"a\">x</li>\n", 120) // 5880 bytes in JSON, limit 6000
	task := c.call("start_workers", map[string]any{"project": "mainframe", "goal": "The page shows the totals", "workers": []any{w}})["task"].(string)
	first := c.begun()
	t.Logf("started %d", len(first))
	for range 3 {
		c.call("correct_workers", map[string]any{"task": task, "text": strings.Repeat("<td>a</td> & ", 50)}) // 1950 bytes in JSON, limits 2000 and 6000
	}
	if len(first) == 1 {
		c.reports(first["Page"], "done", teamReport, "seen", 0)
	}
	assert.Len(t, c.begun(), 1)
	assert.NotContains(t, c.told(), "Teams page")
	t.Logf("%.600s", c.told())
}

// seq says that the prompt has everything up to it.
func TestSeamFindingsOfTheOthersReachALateWorker(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"))
	a := c.opens(c.begun()["A"])
	for _, n := range []string{"first", "second", "third"} {
		c.tool(t, c.credential, "send_message", map[string]any{"session_id": a, "to": "board", "body": n + strings.Repeat(" word", 280)})
	}
	c.call("start_workers", map[string]any{"task": task, "budget_usd": 30.0, "workers": []any{reads("Late")}})
	late := c.begun()["Late"]
	prompt := late.args["prompt"].(string)
	require.EqualValues(t, 3, late.args["seq"])
	t.Log("later news: ", c.working(late, 3))
	whole := true
	for _, n := range []string{"first", "second", "third"} {
		t.Log(n, " is in the prompt: ", strings.Contains(prompt, n+" word"))
		whole = whole && strings.Contains(prompt, n+" word")
	}
	assert.True(t, whole || strings.Contains(prompt, task), "it is told neither what is missing nor where to read it")
	session := c.opens(late)
	board := c.tool(t, c.credential, "read_board", map[string]any{"session_id": session, "post": task})
	require.Contains(t, omniText(t, board), "first word")
}

func TestSeamAPersonInTheThread(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"))
	a := c.begun()["A"]
	c.call("send_message", map[string]any{"to": "board", "reply_to": task, "body": "Leave the invoices of May alone"})
	t.Log(c.working(a, 0))
}

func TestSeamRightsLost(t *testing.T) {
	c := newWorkCase(t)
	c.start(reads("A"))
	a := c.begun()["A"]
	_, err := c.app.DB().NewQuery("UPDATE users SET role = 'readonly' WHERE id = '" + c.user.Id + "'").Execute()
	require.NoError(t, err)
	c.sweep(time.Now())
	c.says(a, 409, "state", "working", "ended_by", "") // mm takes this for the end
	setMember(t, c.omniTestAPI, c.user, "creator", false)
	w := c.request("POST", "/api/omni/teams/runs/"+a.id, c.credential, map[string]any{"state": "working", "cost": 0.1, "seen": 0})
	t.Log("no member any more: ", w.Code, w.Body.String())
}

// The description of goal asks for all that was asked and how to know that it is done.
func TestSeamGoalOfMoreThanOneSentence(t *testing.T) {
	c := newWorkCase(t)
	for _, n := range []int{280, 281, 3000} {
		raw := omniJSON(t, c.mcpCall(c.credential, "start_workers", map[string]any{"session_id": c.chat, "project": "mainframe", "goal": strings.Repeat("a", n), "workers": []any{reads("A")}}), 200)["result"].(map[string]any)
		assert.NotContains(t, raw, "isError", "%d: %.250v", n, raw)
	}
	raw := omniJSON(t, c.mcpCall(c.credential, "start_workers", map[string]any{"session_id": c.chat, "project": "mainframe", "goal": "The totals are right.\nCheck: go test passes.", "workers": []any{reads("A")}}), 200)["result"].(map[string]any)
	assert.NotContains(t, raw, "isError", "two lines: %.250v", raw)
}

func TestSeamAWorkerAddedLaterStartsBesideTheFirst(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("First"))
	first := c.begun()["First"]
	t.Log("share of the first: ", first.args["budget_usd"])
	c.call("start_workers", map[string]any{"task": task, "workers": []any{reads("Second")}})
	assert.Contains(t, c.begun(), "Second", "one of three places is taken, and $10 are there")
	for _, w := range c.call("read_workers", map[string]any{"task": task})["workers"].([]any) {
		t.Log(w.(map[string]any)["title"], ": ", w.(map[string]any)["state"])
	}
}

// Stop everything, then resume: the same worker goes on, in the copy mm kept.
func TestSeamStopAndResume(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"))
	fix := c.begun()["Fix"]
	require.Equal(t, 200, c.request("POST", "/api/omni/teams/stop", c.credential, map[string]any{}).Code)
	c.says(fix, 409, "ended_by", "closed", "cost", 0.7)
	require.InDelta(t, 0.7, c.call("read_workers", map[string]any{"task": task})["spent_usd"], 0.001)
	c.call("start_workers", map[string]any{"task": task})
	again := c.begun()["Fix"]
	require.Equal(t, fix.args["team"], again.args["team"])
	require.Equal(t, "", again.args["commit"])
}

func omniText(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}
