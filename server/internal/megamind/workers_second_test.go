//go:build testing

package megamind_test

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecondNoOpLiftRetry(t *testing.T) {
	c := newWorkCase(t)
	c.start(changes("Ship"))
	r := c.begun()["Ship"]
	lift := reviewFreeze(false)
	// The first call succeeds, but its response is lost. A new freeze intervenes.
	require.Equal(t, false, c.call("correct_workers", lift)["frozen"])
	require.Equal(t, true, c.call("correct_workers", reviewFreeze(true))["frozen"])
	assert.Equal(t, true, c.call("correct_workers", lift)["frozen"], "a retry must not undo a later freeze")
	w := c.request("POST", "/api/omni/teams/runs/"+r.id+"/approvals", c.credential, map[string]any{"title": "Publish", "why": "Ready", "command": "make publish"})
	assert.Equal(t, 409, w.Code, w.Body.String())
}

func TestSecondApprovalInFlight(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Ship"))
	r := c.begun()["Ship"]
	require.Empty(t, c.news(r, 0)) // request_approval checks, then mm prepares the diff
	old := map[string]any{"title": "Publish", "why": "Ready", "command": "make publish", "base": teamCommit, "commit": teamCommit}
	c.call("correct_workers", map[string]any{"task": task, "text": "Do not publish"})
	require.Contains(t, c.news(r, 0), "correction: Do not publish")
	c.news(r, 1) // steer was queued; another heartbeat, NOT the request, advanced seen
	w := c.request("POST", "/api/omni/teams/runs/"+r.id+"/approvals", c.credential, old)
	if w.Code == 200 {
		id := omniJSON(t, w, 200)["id"].(string)
		require.Equal(t, 303, c.reviewApprove(id))
		require.Equal(t, 204, c.reviewAct(id, "started"))
	}
	require.Equal(t, 409, w.Code, "the pre-correction request could run after the correction")
}

// mm sends commit == base for an untouched checkout at main.
func (c *workCase) secondAskMain(r teamLaunched) string {
	c.t.Helper()
	w := c.request("POST", "/api/omni/teams/runs/"+r.id+"/approvals", c.credential, map[string]any{"title": "Publish", "why": "Ready", "command": "make publish", "base": teamCommit, "commit": teamCommit})
	return omniJSON(c.t, w, 200)["id"].(string)
}

func TestSecondApprovalOnUnchangedMain(t *testing.T) {
	owner := newWorkCase(t)
	c := reviewPeer(owner, "member@example.org")
	c.start(changes("Ship"))
	r := c.begun()["Ship"]
	id := c.secondAskMain(r)
	// Per request_approval's instructions the worker ends its turn. mm reports HEAD even if nothing changed.
	c.says(r, 204, "commit", teamCommit, "changed", false)
	require.Empty(t, c.take())
	page := c.page(c.token, nil)
	require.Contains(t, page.Body.String(), `name="id" value="`+id+`"`)
	decision := c.page(c.token, url.Values{"action": {"approve"}, "id": {id}, "digest": {c.text("SELECT json_extract(data,'$.digest') FROM items WHERE id='" + id + "'")}})
	require.Equal(t, 303, decision.Code, "unchanged main: refused as unreviewed=%t", strings.Contains(decision.Body.String(), "This commit was not reviewed yet"))
}

func TestSecondLostCost(t *testing.T) {
	c := newWorkCase(t)
	task := c.call("start_workers", map[string]any{"goal": "Verify", "budget_usd": 1, "max_parallel": 1, "workers": []any{reads("Check")}})["task"]
	r := c.begun()["Check"]
	id := c.opens(r)
	c.says(r, 200, "state", "working", "cost", 0.2)
	c.reviewSQL("UPDATE mm_agents SET last_seen='2001-01-01 00:00:00.000Z' WHERE session_id='" + id + "'")
	megamind.SessionTaskSweepForTest(c.app)
	require.Equal(t, "failed", c.state(r.id))
	assert.Equal(t, 1.0, c.call("read_workers", map[string]any{"task": task})["spent_usd"], "mm disappeared without a final cost")
	next := c.take()
	if len(next) > 0 {
		c.says(r, 409, "ended_by", "closed", "cost", 0.9)
		assert.LessOrEqual(t, 0.9+next[0].args["budget_usd"].(float64), 1.0, "late cost plus retry share")
	}
}

func TestSecondPausedWriterLostProject(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.org")
	task := c.start(changes("First"))
	r := c.begun()["First"]
	c.reviewPause()
	c.says(r, 409, "ended_by", "closed")
	b.private("mainframe")
	c.sweep(time.Now())
	require.Equal(t, "not_found", c.refuses("end_workers", map[string]any{"task": task, "status": "cancelled"}))
	b.start(changes("Second"))
	assert.Equal(t, "cancelled", c.state(task), "the old owner can no longer release the writer")
	assert.Contains(t, b.begun(), "Second")
}

func TestSecondStaleReviewRetry(t *testing.T) {
	for _, by := range []string{"error", "never_started", "paused"} {
		t.Run(by, func(t *testing.T) {
			c := newWorkCase(t)
			task := c.start(changes("Fix"))
			c.reports(c.begun()["Fix"], "done", teamReport, "commit", teamCommit)
			review := c.begun()["Fix"]
			require.Equal(t, "review", review.args["run"])
			c.reviewCorrect(task)
			if by == "paused" {
				c.reviewPause()
				c.says(review, 409, "ended_by", "closed", "seen", 0)
				c.call("start_workers", map[string]any{"task": task})
			} else {
				c.says(review, 204, "ended_by", by, "seen", 0)
			}
			c.reviewSQL(`UPDATE items SET data=json_remove(data,'$.next_at') WHERE title='Fix'`)
			c.sweep(time.Now())
			next := c.begun()["Fix"]
			require.Contains(t, next.args["prompt"], "Use cents")
			require.Equal(t, "work", next.args["run"], "do not retry a review of the old report")
		})
	}
}

func TestSecondExpiredWorkerStarts(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Holder"))
	r := c.begun()["Holder"]
	waiting := c.start(changes("Waiting"))
	require.Empty(t, c.take())
	c.reviewSQL(`UPDATE items SET expires_at='2001-01-01 00:00:00.000Z' WHERE json_extract(data,'$.parent')='` + waiting + `'`)
	// Writer becomes free just before the expiry job runs.
	c.call("end_workers", map[string]any{"task": task, "status": "cancelled"})
	c.says(r, 409, "ended_by", "closed")
	megamind.OmniExpireForTest(c.app)
	assert.Equal(t, "expired", c.text("SELECT state FROM items WHERE title='Waiting'"))
	assert.Zero(t, len(c.take()), "an expired assignment was sent to mm")
}

func TestSecondShrinkingParallel(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"), reads("B"))
	runs := c.begun()
	require.Len(t, runs, 2)
	out := c.call("start_workers", map[string]any{"task": task, "max_parallel": 1})
	for _, r := range runs {
		c.says(r, 200, "state", "working")
	}
	assert.GreaterOrEqual(t, out["max_parallel"], float64(len(runs)), "more live runs than the stated cap")
}

func TestSecondStatusCrowdedOut(t *testing.T) {
	c := newWorkCase(t)
	other := c.call("delegate_task", map[string]any{"to": "board", "title": "Keep me", "body": "Check the books"})["id"]
	require.Contains(t, omniText(t, c.call("get_status", map[string]any{})["delegations"]), other)
	workers := []any{}
	for _, title := range []string{"A", "B", "C", "D", "E", "F", "G", "H"} {
		workers = append(workers, reads(title))
	}
	c.start(workers...)
	status := c.call("get_status", map[string]any{})
	assert.Contains(t, omniText(t, status["delegations"]), other, "only one real delegation")
	assert.Equal(t, 1.0, status["board"].(map[string]any)["open"], "hidden workers aren't open board posts")
}

func TestSecondOwnerWaitingCount(t *testing.T) {
	c := newWorkCase(t)
	c.team("lead") // the index is shown when there is a permanent team
	b := reviewPeer(c, "bob@example.org")
	b.start(changes("Ship"))
	id := b.secondAskMain(b.begun()["Ship"])
	page := c.page(c.token, nil)
	require.Equal(t, 200, page.Code)
	require.NotContains(t, page.Body.String(), id)
	require.NotContains(t, page.Body.String(), "make publish")
	assert.False(t, strings.Contains(page.Body.String(), "Waiting for you (1)"), "only the member can decide")
}

func TestSecondPausedAdvice(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"))
	c.reviewPause()
	out := c.call("read_workers", map[string]any{"task": task})
	require.Equal(t, "paused", out["state"])
	require.NotContains(t, out["next"], "They go on without you")
}

// items.from_person is text, not a relation. Model an account that no longer exists without deleting a user.
func TestSecondWriterGone(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.org")
	task := b.start(changes("First"))
	r := b.begun()["First"]
	b.says(r, 204, "ended_by", "turn_ended")
	c.reviewSQL(`UPDATE items SET from_person='departedaccount' WHERE from_person='` + b.user.Id + `'`)
	c.sweep(time.Now())
	if c.state(task) != "cancelled" {
		// Even an explicit cancellation by the remaining owner must work.
		raw := omniJSON(t, c.mcpCall(c.credential, "end_workers", map[string]any{"session_id": c.chat, "task": task, "status": "cancelled"}), 200)
		assert.NotEqual(t, true, raw["result"].(map[string]any)["isError"], "cancellation: %v", omniToolPayload(t, raw))
	}
	c.start(changes("Second"))
	assert.Equal(t, "cancelled", c.state(task))
	assert.Contains(t, c.begun(), "Second")
}

func TestSecondStatusWithSessionAndApproval(t *testing.T) {
	c := newWorkCase(t)
	c.start(changes("Ship"))
	r := c.begun()["Ship"]
	session := c.opens(r)
	id := c.secondAskMain(r)
	status := c.call("get_status", map[string]any{})
	assert.NotContains(t, omniText(t, status["delegations"]), id, "an approval is not a delegation")
	assert.NotContains(t, omniText(t, status["sessions"]), session, "a worker run is not a person's conversation")
}

func TestSecondBudgetAdvice(t *testing.T) {
	c := newWorkCase(t)
	task := c.call("start_workers", map[string]any{"goal": "Verify", "budget_usd": 1, "max_parallel": 1, "workers": []any{reads("Check")}})["task"]
	r := c.begun()["Check"]
	c.says(r, 204, "ended_by", "limit", "cost", 1.0)
	require.Empty(t, c.take())
	// A later session sees none of the budget messages of the first one.
	c.chat = uuid.NewString()
	c.hello(c.chat)
	out := c.call("read_workers", map[string]any{"task": task})
	assert.NotContains(t, out["next"], "They go on without you")
	assert.Contains(t, out["next"], "budget")
}

func TestSecondApprovalStates(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Ship"))
	r := c.begun()["Ship"]
	id := c.secondAskMain(r)
	require.Equal(t, 303, c.reviewApprove(id))
	c.says(r, 204, "commit", teamCommit)
	out := c.call("read_workers", map[string]any{"task": task})
	assert.NotContains(t, omniText(t, out["approvals"]), "running", "mm hasn't picked up the command")
	require.Equal(t, 204, c.reviewAct(id, "started"))
	out = c.call("read_workers", map[string]any{"task": task})
	assert.NotContains(t, omniText(t, out["workers"]), "waits for a person to approve", "already approved and running")
}

func TestSecondReadCopyAdvice(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"), reads("Look"))
	runs := c.begun()
	require.Empty(t, runs["Look"].args["commit"])
	c.reports(runs["Fix"], "done", teamReport, "commit", teamCommit, "branch", "team/x/y", "changed", true)
	c.reports(c.begun()["Fix"], "done", "Correct.")
	c.reviewCorrect(task)
	c.reports(runs["Look"], "done", teamReport, "seen", 0)
	again := c.begun()["Look"]
	require.Equal(t, teamCommit, again.args["commit"])
	require.NotContains(t, again.args["prompt"], "Your copy of the project is as it left it", "mm replaces the copy when the accepted commit changes")
}

func TestSecondEndedWithRightsLost(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.org")
	task := c.start(changes("Fix"))
	c.reports(c.begun()["Fix"], "done", teamReport, "commit", teamCommit, "branch", "team/x/y", "changed", true)
	r := c.begun()["Fix"]
	b.private("mainframe")
	// The next word from mm is an end, not a working heartbeat.
	w := c.request("POST", "/api/omni/teams/runs/"+r.id, c.credential, map[string]any{"state": "ended", "ended_by": "reported", "status": "done", "text": "Approved", "model": teamReviewer})
	require.Contains(t, []int{204, 409}, w.Code)
	assert.Equal(t, "cancelled", c.state(task))
	assert.NotEqual(t, "done", c.state(r.args["task"].(string)))
	assert.NotContains(t, b.call("read_workers", map[string]any{"task": task}), "accepted_commit")
}

func TestSecondBudgetRetryAfterUpdates(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("Look"))
	r := c.begun()["Look"]
	old := map[string]any{"task": task, "budget_usd": 12, "request_id": uuid.NewString()}
	c.call("start_workers", old)
	for i := range 50 {
		c.call("start_workers", map[string]any{"task": task, "budget_usd": 13 + i, "request_id": uuid.NewString()})
	}
	c.reviewPause()
	c.says(r, 409, "ended_by", "closed")
	out := c.call("start_workers", old)
	assert.Equal(t, 62.0, out["budget_usd"])
	assert.Equal(t, "paused", out["state"])
	assert.Zero(t, len(c.take()), "a replay undid stop-all")
}

func TestSecondLegacyTeamResume(t *testing.T) {
	c := newWorkCase(t)
	c.team("lead")
	name := "w-abcdefghijklmno"
	c.reviewSQL("UPDATE teams SET name='" + name + "' WHERE name='lead'")
	c.reviewPause()
	form := c.lead()
	form.Set("name", name)
	require.Equal(t, 303, c.page(c.token, c.opened(form)).Code, "an existing team must be editable after stop-all")
}

func TestSecondOtherComputerNoWork(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"))
	c.reviewPause() // no command was ever picked up
	require.Empty(t, c.take())
	require.Equal(t, "failed", c.text("SELECT status FROM mm_device_commands WHERE json_extract(args,'$.team_run.worker')=1"))
	second, _ := c.enroll(t)
	omniHello(t, c.omniTestAPI, second, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Other laptop", "features": []string{"teams_v1", "workers_v1"}, "mapped_projects": []any{"mainframe"}})
	c.credential, c.chat = second, uuid.NewString()
	c.hello(c.chat)
	raw := omniJSON(t, c.mcpCall(second, "start_workers", map[string]any{"task": task, "session_id": c.chat}), 200)
	if raw["result"].(map[string]any)["isError"] == true {
		failure := omniToolPayload(t, raw)["error"].(map[string]any)
		require.NotContains(t, failure["message"], "The work of this task is on another computer", "there was never any work there")
		return
	}
	require.Contains(t, c.begun(), "Fix")
}

func TestSecondExpiredApprovalPage(t *testing.T) {
	owner := newWorkCase(t)
	c := reviewPeer(owner, "bob@example.org")
	c.start(changes("Ship"))
	id := c.secondAskMain(c.begun()["Ship"])
	c.reviewSQL(`UPDATE items SET expires_at='2001-01-01 00:00:00.000Z' WHERE id='` + id + `'`)
	page := c.page(c.token, nil)
	require.Equal(t, 200, page.Code)
	require.Equal(t, 409, c.reviewApprove(id))
	require.False(t, strings.Contains(page.Body.String(), `value="approve"`), "offers Approve for an expired request with no chance to succeed")
}

func TestSecondOwnerApprovalDetail(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.org")
	task := b.start(changes("Ship"))
	b.secondAskMain(b.begun()["Ship"])
	require.NotContains(t, c.page(c.token, nil).Body.String(), "make publish")
	out := c.call("read_workers", map[string]any{"task": task})
	approval := out["approvals"].([]any)[0].(map[string]any)
	assert.NotContains(t, approval, "decide", "the page does not let this viewer decide")
	assert.NotContains(t, approval, "command", "the page hides the command from this viewer")
}

func TestSecondCorrectionNotYetDelivered(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("Check"))
	first := c.begun()["Check"]
	c.reviewCorrect(task)
	c.reports(first, "done", teamReport, "seen", 0)
	// The retry prompt contains the correction but mm hasn't taken the command.
	require.Equal(t, "1", c.text(`SELECT count(*) FROM mm_device_commands WHERE status='queued' AND json_extract(args,'$.team_run.seq')=1`))
	view := c.call("read_workers", map[string]any{"task": task})
	assert.NotEqual(t, "received by 1 of 1 workers at work", view["last_correction"])
	worker := view["workers"].([]any)[0].(map[string]any)
	assert.NotEqual(t, 1.0, worker["received_correction"], "queued isn't received")
}
