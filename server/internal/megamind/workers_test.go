//go:build testing

package megamind_test

import (
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// workCase is a teamCase whose computer also runs workers, with the session of
// the person that talks to their Agent.
type workCase struct {
	*teamCase
	chat string
}

func newWorkCase(t *testing.T) *workCase {
	c := &workCase{&teamCase{newTeamsPage(t), t, ""}, uuid.NewString()}
	omniHello(t, c.omniTestAPI, c.credential, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Office desktop", "features": []string{"teams_v1", "workers_v1"}, "mapped_projects": []any{"mainframe"}})
	c.hello(c.chat)
	return c
}

func (c *workCase) hello(session string) {
	omniHello(c.t, c.omniTestAPI, c.credential, map[string]any{"session_id": session, "label": "A terminal", "agent_protocol": "v7", "project_id": "mainframe"})
}

func (c *workCase) call(name string, args map[string]any) map[string]any {
	c.t.Helper()
	args["session_id"] = c.chat
	return c.tool(c.t, c.credential, name, args)
}

func (c *workCase) refuses(name string, args map[string]any) string {
	c.t.Helper()
	args["session_id"] = c.chat
	return c.toolError(c.t, c.credential, name, args)
}

func reads(title string) map[string]any {
	return map[string]any{"title": title, "brief": "Find out: " + title, "access": "read", "model": teamWorker}
}

func changes(title string) map[string]any {
	return map[string]any{"title": title, "brief": "Do: " + title, "access": "change", "model": teamWorker, "reviewer": teamReviewer}
}

func (c *workCase) start(workers ...any) string {
	c.t.Helper()
	return c.call("start_workers", map[string]any{"project": "mainframe", "title": "Totals", "goal": "The totals are right", "workers": workers})["task"].(string)
}

// begun takes the runs that start now, by the title of their worker.
func (c *workCase) begun() map[string]teamLaunched {
	c.t.Helper()
	out := map[string]teamLaunched{}
	for _, r := range c.take() {
		require.Equal(c.t, true, r.args["worker"])
		out[c.text("SELECT w.title FROM items r JOIN items w ON w.id = json_extract(r.data, '$.task') WHERE r.id = '"+r.id+"'")] = r
	}
	return out
}

// news is what mm hears when it says that a run works.
func (c *workCase) news(r teamLaunched, seen int) (rev int, texts []string) {
	c.t.Helper()
	out := omniJSON(c.t, c.request("POST", "/api/omni/teams/runs/"+r.id, c.credential, map[string]any{"state": "working", "cost": 0.1, "seen": seen}), 200)
	for _, n := range out["news"].([]any) {
		texts = append(texts, n.(map[string]any)["kind"].(string)+": "+n.(map[string]any)["text"].(string))
	}
	return int(out["rev"].(float64)), texts
}

func (c *workCase) told() string {
	return c.text("SELECT COALESCE(group_concat(body, '\n'), '') FROM items WHERE to_session = '" + c.chat + "'")
}

// Two investigate at once, one is corrected in time and one is not, one
// changes, another model reviews, and any later session can finish it.
func TestWorkersWork(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("Rounding"), reads("Invoices"))
	runs := c.begun()
	require.Len(t, runs, 2)
	a, b := runs["Rounding"], runs["Invoices"]
	require.Equal(t, []any{"read", "work", float64(0)}, []any{a.args["access"], a.args["run"], a.args["seq"]})
	require.Contains(t, a.args["prompt"], "The totals are right")
	require.Equal(t, "conflict", c.refuses("end_workers", map[string]any{"task": task, "status": "done", "result": "All good"}))

	c.call("correct_workers", map[string]any{"task": task, "text": "Round each invoice before the sum"})
	rev, news := c.news(a, 0)
	require.Equal(t, 1, rev)
	require.Equal(t, []string{"correction: Round each invoice before the sum"}, news)
	_, news = c.news(a, 1)
	require.Empty(t, news)
	seen := c.call("read_workers", map[string]any{"task": task})
	require.Equal(t, "received by 1 of 2 workers at work", seen["last_correction"])

	c.reports(a, "done", "What changed: nothing.\nProof: 2.02.\nNeeds: nothing.", "seen", 1)
	c.reports(b, "done", "What changed: nothing.\nProof: 2.01.\nNeeds: nothing.", "seen", 0)
	again := c.begun()
	require.Len(t, again, 1, "what did not know the correction is not used")
	b = again["Invoices"]
	require.Contains(t, b.args["prompt"], "Round each invoice before the sum")
	require.Equal(t, float64(1), b.args["seq"])
	require.NotContains(t, c.told(), "no worker left")
	c.reports(b, "done", "What changed: nothing.\nProof: 2.02 again.\nNeeds: nothing.", "seen", 1)
	require.Contains(t, c.told(), "2.02 again")

	// Another terminal goes on with it.
	c.chat = uuid.NewString()
	c.hello(c.chat)
	require.Equal(t, task, c.call("read_workers", map[string]any{})["tasks"].([]any)[0].(map[string]any)["task"])
	c.call("start_workers", map[string]any{"task": task, "workers": []any{changes("Fix")}})
	fix := c.begun()["Fix"]
	require.Contains(t, fix.args["prompt"], "2.02 again")
	c.reports(fix, "done", teamReport, "seen", 1, "commit", teamCommit, "branch", "mm/x")
	review := c.begun()["Fix"]
	require.Equal(t, []any{"review", teamReviewer, teamCommit}, []any{review.args["run"], review.args["model"], review.args["commit"]})
	c.reports(review, "done", "Right.", "seen", 1)
	out := c.call("read_workers", map[string]any{"task": task})
	require.Equal(t, teamCommit, out["accepted_commit"])
	require.Contains(t, c.told(), "the discount")

	c.call("correct_workers", map[string]any{"task": task, "text": "Name it total"})
	require.Equal(t, "conflict", c.refuses("end_workers", map[string]any{"task": task, "status": "done", "result": "Fixed"}), "nobody checked the last correction")
	c.call("start_workers", map[string]any{"task": task, "workers": []any{reads("Check the name")}})
	check := c.begun()["Check the name"]
	require.Equal(t, teamCommit, check.args["commit"], "it starts at the accepted work")
	c.reports(check, "done", teamReport, "seen", check.args["seq"])
	require.Equal(t, "done", c.call("end_workers", map[string]any{"task": task, "status": "done", "result": "Fixed", "decisions": []any{"Invoices are rounded one by one"}})["state"])
	require.Empty(t, c.call("read_workers", map[string]any{})["tasks"])

	c.start(reads("Next"))
	require.Contains(t, c.begun()["Next"].args["prompt"], "Invoices are rounded one by one")
}

// A worker that began before the work was accepted never saw it: that it knows
// the last correction says nothing of the change.
func TestWorkersDoneNeedsACheckOfTheChange(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"), reads("Docs"))
	runs := c.begun()
	c.reports(runs["Fix"], "done", teamReport, "seen", 0, "commit", teamCommit, "branch", "mm/x")
	c.reports(c.begun()["Fix"], "done", "Right.", "seen", 0)
	c.call("correct_workers", map[string]any{"task": task, "text": "In cents"})
	c.reports(runs["Docs"], "done", teamReport, "seen", 1)
	require.Equal(t, "conflict", c.refuses("end_workers", map[string]any{"task": task, "status": "done", "result": "Fixed"}))
	c.call("start_workers", map[string]any{"task": task, "workers": []any{reads("Check")}})
	c.reports(c.begun()["Check"], "done", teamReport, "seen", 1)
	c.call("end_workers", map[string]any{"task": task, "status": "done", "result": "Fixed"})
}

func TestWorkersOneWriter(t *testing.T) {
	c := newWorkCase(t)
	first := c.start(changes("One"), changes("Two"), reads("Look"))
	runs := c.begun()
	require.Len(t, runs, 2)
	require.NotContains(t, runs, "Two")
	c.start(changes("Other task"))
	require.Empty(t, c.begun(), "one writer in a project, over all tasks")
	c.call("end_workers", map[string]any{"task": first, "status": "cancelled"})
	require.Empty(t, c.begun())
	c.says(runs["One"], 409, "ended_by", "closed") // its mm closed it: only now is the project free
	c.sweep(time.Now().Add(time.Hour))
	require.Contains(t, c.begun(), "Other task")
}

func TestWorkersShareTheBudget(t *testing.T) {
	c := newWorkCase(t)
	task := c.call("start_workers", map[string]any{"project": "mainframe", "goal": "Look", "budget_usd": 2.0, "max_parallel": 2,
		"workers": []any{reads("A"), reads("B"), reads("C")}})["task"].(string)
	runs := c.begun()
	require.Len(t, runs, 2)
	sum := 0.0
	for _, r := range runs {
		sum += r.args["budget_usd"].(float64)
	}
	require.InDelta(t, 2.0, sum, 0.001)
	for _, r := range runs {
		c.says(r, 204, "ended_by", "limit", "cost", 1.0, "text", "half")
	}
	require.Empty(t, c.begun(), "nothing is left")
	require.Contains(t, c.told(), "used its budget")
	c.call("start_workers", map[string]any{"task": task, "budget_usd": 5.0})
	require.Len(t, c.begun(), 2)
}

// A freeze and a correction both close what was asked, and lifting the freeze
// revives nothing.
func TestWorkersApprovals(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"))
	fix := c.begun()["Fix"]
	path := "/api/omni/teams/runs/"
	ask := func(r teamLaunched, command string) (string, int) {
		w := c.request("POST", path+r.id+"/approvals", c.credential, map[string]any{"title": "Merge", "why": "Right", "command": command, "commit": teamCommit})
		if w.Code != 200 {
			return "", w.Code
		}
		return omniJSON(t, w, 200)["id"].(string), 200
	}
	_, code := ask(fix, "git push 0")
	require.Equal(t, 409, code, "not reviewed yet")
	c.reports(fix, "done", teamReport, "seen", 0, "commit", teamCommit, "branch", "mm/x")
	c.reports(c.begun()["Fix"], "done", "Right.", "seen", 0)
	c.call("start_workers", map[string]any{"task": task, "workers": []any{changes("Ship"), reads("Look")}})
	runs := c.begun()
	_, code = ask(runs["Look"], "git push 1")
	require.Equal(t, 403, code)
	old, code := ask(runs["Ship"], "git push 2")
	require.Equal(t, 200, code)
	approve := func(id string) int {
		return c.page(c.token, url.Values{"action": {"approve"}, "id": {id}, "digest": {c.text("SELECT json_extract(data, '$.digest') FROM items WHERE id = '" + id + "'")}}).Code
	}
	act := func(id, state string) int {
		return c.request("POST", "/api/omni/teams/acts/"+id, c.credential, map[string]any{"state": state, "exit": 0, "output": "pushed"}).Code
	}
	require.Less(t, approve(old), 400)
	require.Equal(t, float64(1), c.call("freeze_project", map[string]any{"project": "mainframe", "on": true, "reason": "Closing the month"})["closed_approvals"])
	require.Equal(t, 409, act(old, "started"), "approved, but frozen before it began")
	_, code = ask(runs["Ship"], "git push 3")
	require.Equal(t, 409, code)
	c.call("freeze_project", map[string]any{"project": "mainframe", "on": false, "reason": "Closed"})
	require.Equal(t, 409, act(old, "started"), "lifting revives nothing")
	require.GreaterOrEqual(t, approve(old), 400)

	next, code := ask(runs["Ship"], "git push 4")
	require.Equal(t, 200, code)
	c.call("correct_workers", map[string]any{"task": task, "text": "Not to main"})
	require.GreaterOrEqual(t, approve(next), 400)
	_, code = ask(runs["Ship"], "git push 5")
	require.Equal(t, 409, code, "it has not read the correction")
	c.news(runs["Ship"], 1)
	last, code := ask(runs["Ship"], "git push 6")
	require.Equal(t, 200, code)
	require.Less(t, approve(last), 400)
	require.Equal(t, []int{204, 204}, []int{act(last, "started"), act(last, "done")})
}

// What a worker may reach, and what others may do with a person's task.
func TestWorkersBounds(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"), reads("B"))
	runs := c.begun()
	a := c.opens(runs["A"])
	for name, args := range map[string]map[string]any{
		"start_workers":   {"project": "mainframe", "goal": "More", "workers": []any{reads("C")}},
		"correct_workers": {"task": task, "text": "Do less"},
		"end_workers":     {"task": task, "status": "cancelled"},
		"freeze_project":  {"project": "mainframe", "on": true, "reason": "Mine"},
		"delegate_task":   {"to": "@bob", "title": "Do", "body": "this"},
	} {
		require.True(t, c.refused(a, name, args), name)
	}
	c.tool(t, c.credential, "send_message", map[string]any{"session_id": a, "to": "board", "body": "The total lives in sum.go"})
	_, news := c.news(runs["B"], 0)
	require.Equal(t, []string{"finding: The total lives in sum.go"}, news)
	_, news = c.news(runs["A"], 0)
	require.Empty(t, news, "its own")
	require.Equal(t, 1, len(c.call("read_workers", map[string]any{"task": task})["findings"].([]any)))
	require.NotContains(t, c.told(), "sum.go")

	_, _, theirs := omniChatPartner(t, c.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	session := uuid.NewString()
	omniHello(t, c.omniTestAPI, theirs, map[string]any{"session_id": session, "label": "Bob terminal", "agent_protocol": "v7", "project_id": "mainframe"})
	require.Equal(t, "forbidden", c.toolError(t, theirs, "start_workers", map[string]any{"session_id": session, "task": task, "workers": []any{reads("C")}}))
	require.Equal(t, "forbidden", c.toolError(t, theirs, "end_workers", map[string]any{"session_id": session, "task": task, "status": "done", "result": "x"}))
	c.tool(t, theirs, "correct_workers", map[string]any{"session_id": session, "task": task, "text": "Also in euros"})
	require.Contains(t, c.told(), "Also in euros", "the person hears who corrected their task")
	c.tool(t, theirs, "end_workers", map[string]any{"session_id": session, "task": task, "status": "cancelled"})
	require.Equal(t, "cancelled", c.state(task))
}

func TestWorkersNeedTheirComputerAndRights(t *testing.T) {
	old := newTeamCase(t)
	chat := uuid.NewString()
	omniHello(t, old.omniTestAPI, old.credential, map[string]any{"session_id": chat, "label": "A terminal", "agent_protocol": "v7", "project_id": "mainframe"})
	require.Equal(t, "unsupported_feature", old.toolError(t, old.credential, "start_workers", map[string]any{"session_id": chat, "project": "mainframe", "goal": "Look", "workers": []any{reads("A")}}))

	c := newWorkCase(t)
	for field, value := range map[string]any{"reviewer": teamWorker, "model": "nothing", "access": "all"} {
		w := changes("A")
		w[field] = value
		require.Equal(t, "invalid_request", c.refuses("start_workers", map[string]any{"project": "mainframe", "goal": "Look", "workers": []any{w}}), field)
	}
	task := c.start(reads("A"))
	run := c.begun()["A"]
	_, err := c.app.DB().NewQuery("UPDATE users SET role = 'readonly' WHERE id = '" + c.user.Id + "'").Execute()
	require.NoError(t, err)
	c.sweep(time.Now())
	require.Equal(t, "cancelled", c.state(task))
	require.Equal(t, "cancelled", c.state(run.id))
}
