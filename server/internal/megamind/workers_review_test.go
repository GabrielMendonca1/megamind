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

// A second member with a real device, desktop and conversation on the same board.
func reviewPeer(c *workCase, email string) *workCase {
	c.t.Helper()
	u, token, credential := omniChatPartner(c.t, c.omniTestAPI, email, "", "Second laptop")
	api := *c.omniTestAPI
	api.user, api.token = u, token
	other := &workCase{&teamCase{&teamsPageFix{&api, credential, ""}, c.t, ""}, uuid.NewString()}
	omniHello(c.t, &api, credential, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Second desktop", "features": []string{"workers_v1", "teams_v1"}, "mapped_projects": []any{"mainframe"}})
	other.hello(other.chat)
	return other
}

func (c *workCase) reviewSQL(q string) {
	c.t.Helper()
	_, err := c.app.DB().NewQuery(q).Execute()
	require.NoError(c.t, err)
}

func (c *workCase) reviewPause() {
	c.t.Helper()
	omniJSON(c.t, c.request("POST", "/api/omni/teams/stop", c.credential, map[string]any{}), 200)
}

func (c *workCase) reviewAsk(r teamLaunched) string {
	c.t.Helper()
	return omniJSON(c.t, c.request("POST", "/api/omni/teams/runs/"+r.id+"/approvals", c.credential, map[string]any{"title": "Publish", "why": "Ready", "command": "make publish"}), 200)["id"].(string)
}

func (c *workCase) reviewApprove(id string) int {
	c.t.Helper()
	digest := c.text("SELECT json_extract(data, '$.digest') FROM items WHERE id = '" + id + "'")
	return c.page(c.token, url.Values{"action": {"approve"}, "id": {id}, "digest": {digest}}).Code
}

func (c *workCase) reviewAct(id, state string) int {
	return c.request("POST", "/api/omni/teams/acts/"+id, c.credential, map[string]any{"state": state, "exit": 0, "output": "published"}).Code
}

func (c *workCase) reviewCorrect(task string) {
	c.t.Helper()
	c.call("correct_workers", map[string]any{"task": task, "text": "Use cents"})
}

func reviewFreeze(on bool) map[string]any {
	return map[string]any{"project": "mainframe", "freeze": on, "text": "Release window", "request_id": uuid.NewString()}
}

func TestReviewFreezeReplay(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Ship"))
	r := c.begun()["Ship"]
	freeze, lift := reviewFreeze(true), reviewFreeze(false)
	c.call("correct_workers", freeze)
	c.call("correct_workers", freeze)
	assert.Equal(t, "1", c.text(`SELECT count(*) FROM items WHERE json_extract(data,'$.note')='freeze'`))
	c.call("correct_workers", lift)
	c.call("correct_workers", reviewFreeze(true))
	c.call("correct_workers", lift) // delayed retry of the first lift
	assert.NotEmpty(t, c.call("read_workers", map[string]any{"task": task})["project_frozen_by"])
	w := c.request("POST", "/api/omni/teams/runs/"+r.id+"/approvals", c.credential, map[string]any{"title": "Publish", "why": "Ready", "command": "make publish"})
	assert.Equal(t, 409, w.Code, "a later freeze must still block new requests")
}

func TestReviewFreezeIdentity(t *testing.T) {
	for _, mode := range []string{"namesake", "second freeze"} {
		t.Run(mode, func(t *testing.T) {
			c := newWorkCase(t)
			a := reviewPeer(c, "alex@example.com")
			email := "alex@example.org"
			if mode == "second freeze" {
				email = "bob@example.org"
			}
			b := reviewPeer(c, email)
			if mode == "namesake" {
				// With no explicit handle both display names are the email local part.
				c.reviewSQL(`UPDATE users SET handle='' WHERE email LIKE 'alex@%'`)
			}
			a.call("correct_workers", reviewFreeze(true))
			if mode == "second freeze" {
				require.Equal(t, "forbidden", b.refuses("correct_workers", reviewFreeze(false)))
				again := reviewFreeze(true)
				again["session_id"] = b.chat
				// A redundant freeze may be refused or succeed; it must not transfer authority.
				omniJSON(t, b.mcpCall(b.credential, "correct_workers", again), 200)
			}
			require.Equal(t, "forbidden", b.refuses("correct_workers", reviewFreeze(false)))
		})
	}
}

func TestReviewLostRights(t *testing.T) {
	for _, mode := range []string{"private", "readonly"} {
		t.Run(mode, func(t *testing.T) {
			c := newWorkCase(t)
			peer := reviewPeer(c, "bob@example.com")
			start := map[string]any{"project": "mainframe", "goal": "Prepare release", "workers": []any{changes("Ship")}, "request_id": uuid.NewString()}
			task := c.call("start_workers", start)["task"].(string)
			r := c.begun()["Ship"]
			id := c.reviewAsk(r)
			require.Equal(t, 303, c.reviewApprove(id))
			if mode == "private" {
				peer.private("mainframe")
				require.Equal(t, "not_found", c.refuses("read_workers", map[string]any{"task": task}))
				assert.Empty(t, c.call("read_workers", map[string]any{})["tasks"])
				replay := omniJSON(t, c.mcpCall(c.credential, "start_workers", start), 200)["result"].(map[string]any)
				assert.Equal(t, true, replay["isError"], "replay must not return a hidden task")
			} else {
				c.reviewSQL("UPDATE users SET role='readonly' WHERE id='" + c.user.Id + "'")
			}
			// The desktop asks right before execution, without waiting for a sweep.
			assert.GreaterOrEqual(t, c.reviewAct(id, "started"), 400)
			c.sweep(time.Now())
			require.Equal(t, "cancelled", c.state(task))
		})
	}
}

func TestReviewMemberDecision(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.com")
	b.start(changes("Ship"))
	id := b.reviewAsk(b.begun()["Ship"])
	require.Contains(t, b.told(), "asks for your approval")
	require.Equal(t, 403, c.reviewApprove(id), "not the owner's computer")
	require.Equal(t, 303, b.reviewApprove(id), "the person asked to decide must be able to do so")
}

func TestReviewUnreviewedCheckpoint(t *testing.T) {
	c := newWorkCase(t)
	c.start(changes("Fix"))
	c.says(c.begun()["Fix"], 204, "ended_by", "turn_ended", "changed", true, "commit", teamCommit, "branch", "mm/fix")
	next := c.begun()["Fix"]
	require.Equal(t, "work", next.args["run"])
	require.Equal(t, teamCommit, next.args["commit"])
	// No change in this session, but this worker's previous run made the commit.
	w := c.request("POST", "/api/omni/teams/runs/"+next.id+"/approvals", c.credential, map[string]any{"title": "Ship", "why": "Ready", "command": "make publish", "base": teamCommit, "commit": teamCommit})
	if w.Code == 200 {
		id := omniJSON(t, w, 200)["id"].(string)
		require.Equal(t, 303, c.reviewApprove(id))
		require.Equal(t, 204, c.reviewAct(id, "started"))
	}
	require.Equal(t, 409, w.Code, "no review has ever run")
}

func TestReviewWriters(t *testing.T) {
	for _, mode := range []string{"paused closing", "paused acting", "cancelled closing", "cancelled acting"} {
		t.Run(mode, func(t *testing.T) {
			c := newWorkCase(t)
			b := reviewPeer(c, "bob@example.com")
			task := c.start(changes("First"))
			r := c.begun()["First"]
			id := ""
			if strings.HasSuffix(mode, "acting") {
				id = c.reviewAsk(r)
				c.says(r, 204)
				require.Equal(t, 303, c.reviewApprove(id))
				require.Equal(t, 204, c.reviewAct(id, "started"))
			}
			if strings.HasPrefix(mode, "paused") {
				c.reviewPause()
			} else {
				c.call("end_workers", map[string]any{"task": task, "status": "cancelled"})
			}
			b.start(changes("Second"), reads("Look"))
			got := b.begun()
			require.Contains(t, got, "Look")
			b.reports(got["Look"], "done", teamReport)
			_, started := got["Second"]
			require.False(t, started, "second writer launched before the first released the project")
			require.Empty(t, b.take())
			if id != "" {
				require.Equal(t, 204, c.reviewAct(id, "done"))
			} else {
				c.says(r, 409, "ended_by", "closed")
			}
			if strings.HasPrefix(mode, "cancelled") {
				require.Contains(t, b.begun(), "Second")
			}
		})
	}
}

func TestReviewResumeWriter(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.com")
	task := c.start(changes("First"))
	first := c.begun()["First"]
	c.reviewPause()
	c.says(first, 409, "ended_by", "closed")
	b.start(changes("Second"))
	second, started := b.begun()["Second"]
	c.call("start_workers", map[string]any{"task": task})
	if started {
		b.reports(second, "done", teamReport)
	}
	c.sweep(time.Now())
	c.sweep(time.Now())
	require.Len(t, append(c.take(), b.take()...), 1, "one writer must be able to make progress")
}

func TestReviewCorrectionDuringAction(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Ship"))
	r := c.begun()["Ship"]
	id := c.reviewAsk(r)
	require.Equal(t, 303, c.reviewApprove(id))
	require.Equal(t, 204, c.reviewAct(id, "started"))
	c.reviewCorrect(task)
	require.Equal(t, "in_progress", c.state(id))
	c.reports(r, "done", teamReport, "seen", 0)
	require.Zero(t, len(c.take()), "the retry must wait for the running command's result")
	require.Equal(t, 204, c.reviewAct(id, "done"))
	next := c.begun()["Ship"]
	require.Contains(t, next.args["prompt"], "published")
	require.Contains(t, next.args["prompt"], "Use cents")
}

func TestReviewInterruptedReview(t *testing.T) {
	for _, by := range []string{"turn_ended", "crashed", "limit", "reported"} {
		t.Run(by, func(t *testing.T) {
			c := newWorkCase(t)
			task := c.start(changes("Fix"))
			c.reports(c.begun()["Fix"], "done", teamReport, "commit", teamCommit)
			review := c.begun()["Fix"]
			require.Equal(t, "review", review.args["run"])
			c.reviewCorrect(task)
			c.news(review, 1) // received, not read
			if by == "reported" {
				c.reports(review, "done", "Looks right", "seen", 0)
			} else {
				c.says(review, 204, "ended_by", by, "seen", 0)
			}
			next := c.begun()["Fix"]
			require.Contains(t, next.args["prompt"], "Use cents")
			if next.args["run"] == "review" {
				c.reports(next, "done", "Looks right", "seen", 1)
				assert.NotEqual(t, "done", c.state(next.args["task"].(string)), "the original report was accepted without new work")
			}
			require.Equal(t, "work", next.args["run"], "do not send the obsolete report back for review")
		})
	}
}

func TestReviewFutureSeen(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("Look"))
	r := c.begun()["Look"]
	// No entry 1 exists yet. Reject the impossible cursor or bound it to the task.
	resp := c.request("POST", "/api/omni/teams/runs/"+r.id, c.credential, map[string]any{"state": "ended", "ended_by": "reported", "status": "done", "text": teamReport, "seen": 1})
	if resp.Code == 400 || resp.Code == 409 {
		return
	}
	require.Equal(t, 204, resp.Code)
	c.reviewCorrect(task)
	require.Equal(t, "conflict", c.refuses("end_workers", map[string]any{"task": task, "status": "done", "result": "Checked"}))
}

func TestReviewReadCommit(t *testing.T) {
	c := newWorkCase(t)
	c.start(reads("Look"))
	r := c.begun()["Look"]
	resp := c.request("POST", "/api/omni/teams/runs/"+r.id, c.credential, map[string]any{"state": "ended", "ended_by": "crashed", "commit": teamCommit, "branch": "mm/read", "changed": true})
	if resp.Code == 400 || resp.Code == 409 {
		return
	}
	require.Equal(t, 204, resp.Code)
	require.Empty(t, c.begun()["Look"].args["commit"], "a read-only copy must not supply the next run's base")
}

func TestReviewLastWorkerExpires(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Holder"))
	c.begun()
	waiting := c.start(changes("Waiting"))
	require.Empty(t, c.take())
	c.reviewSQL(`UPDATE items SET expires_at='2001-01-01 00:00:00.000Z' WHERE json_extract(data,'$.parent')='` + waiting + `'`)
	megamind.OmniExpireForTest(c.app)
	megamind.OmniExpireForTest(c.app)
	require.Equal(t, "expired", c.text("SELECT state FROM items WHERE title='Waiting'"))
	require.Equal(t, "in_progress", c.state(task))
	require.Equal(t, 1, strings.Count(c.told(), waiting), "the only worker expired")
}

func TestReviewBudgetRetry(t *testing.T) {
	c := newWorkCase(t)
	task := c.call("start_workers", map[string]any{"goal": "Check", "budget_usd": 2, "max_parallel": 2, "workers": []any{reads("A"), reads("B")}})["task"]
	runs := c.begun()
	a, b := runs["A"], runs["B"]
	require.Equal(t, 1.0, b.args["budget_usd"])
	c.says(a, 200, "state", "working", "cost", 0.8)
	c.says(a, 204, "ended_by", "crashed", "cost", 0.1)
	retry := c.begun()["A"]
	held := b.args["budget_usd"].(float64) + retry.args["budget_usd"].(float64)
	assert.LessOrEqual(t, held+0.8, 2.000001, "retry spends money already reported")
	c.call("start_workers", map[string]any{"task": task, "budget_usd": 3, "max_parallel": 3, "workers": []any{reads("C")}})
	more := c.begun()["C"]
	assert.LessOrEqual(t, held+0.8+more.args["budget_usd"].(float64), 3.000001)
}

func TestReviewBudgetType(t *testing.T) {
	c := newWorkCase(t)
	require.Equal(t, "invalid_request", c.refuses("start_workers", map[string]any{"goal": "Check", "budget_usd": "0.10", "workers": []any{reads("A")}}))
	require.Empty(t, c.take())
}

func TestReviewBudgetRaiseReplay(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"))
	r := c.begun()["A"]
	raise := map[string]any{"task": task, "budget_usd": 12, "request_id": uuid.NewString()}
	c.call("start_workers", raise)
	c.call("start_workers", map[string]any{"task": task, "budget_usd": 15})
	c.reviewPause()
	c.says(r, 409, "ended_by", "closed")
	replay := c.call("start_workers", raise)
	assert.Equal(t, 15.0, replay["budget_usd"])
	assert.Equal(t, "paused", replay["state"])
	assert.Zero(t, len(c.take()), "retry undid stop-all")
}

func TestReviewBudgetFloor(t *testing.T) {
	c := newWorkCase(t)
	c.call("start_workers", map[string]any{"goal": "Check", "budget_usd": 0.30, "workers": []any{reads("A"), reads("B"), reads("C")}})
	require.Equal(t, 3, len(c.take()), "ten cents each")
}

func TestReviewBudgetLateCost(t *testing.T) {
	c := newWorkCase(t)
	task := c.call("start_workers", map[string]any{"goal": "Check", "budget_usd": 1, "max_parallel": 1, "workers": []any{reads("A")}})["task"]
	r := c.begun()["A"]
	c.reviewPause()
	c.call("start_workers", map[string]any{"task": task})
	require.Empty(t, c.take())
	// Closing grace elapsed while the final cost was still in transit.
	c.reviewSQL(`UPDATE items SET data=json_set(data,'$.closing','2001-01-01 00:00:00.000Z') WHERE id='` + r.id + `'`)
	c.sweep(time.Now())
	next := c.take()
	c.says(r, 409, "ended_by", "closed", "cost", 0.8)
	out := c.call("read_workers", map[string]any{"task": task})
	total := out["spent_usd"].(float64)
	for _, r := range next {
		total += r.args["budget_usd"].(float64)
	}
	require.LessOrEqual(t, total, 1.0)
}

func TestReviewConversation(t *testing.T) {
	c := newWorkCase(t)
	start := map[string]any{"goal": "Check", "workers": []any{reads("A"), reads("B")}, "request_id": uuid.NewString()}
	task := c.call("start_workers", start)["task"]
	require.Equal(t, task, c.call("start_workers", start)["task"])
	runs := c.begun()
	require.Len(t, runs, 2)
	b := reviewPeer(c, "bob@example.com")
	correct := map[string]any{"task": task, "text": "Use cents", "request_id": uuid.NewString()}
	read := map[string]any{"task": task, "request_id": uuid.NewString()}
	for range 2 {
		b.call("correct_workers", correct)
		require.Len(t, b.call("read_workers", read)["corrections"], 1)
	}
	require.Equal(t, 1, strings.Count(c.told(), "Use cents"))
	c.reports(runs["A"], "failed", "NO_RECEIPTS", "seen", 1)
	require.Equal(t, 1, strings.Count(c.told(), "NO_RECEIPTS"))
	c.reports(runs["B"], "done", "CHECKED_INVOICES", "seen", 1)
	end := map[string]any{"task": task, "status": "done", "result": "Checked", "decisions": []any{"Keep cents"}, "request_id": uuid.NewString()}
	for range 2 {
		c.call("end_workers", end)
	}
	require.Equal(t, "1", c.text("SELECT count(*) FROM items WHERE body='Keep cents'"))
	require.Equal(t, 1, strings.Count(c.told(), "CHECKED_INVOICES"))
	require.Equal(t, 1, strings.Count(c.told(), "NO_RECEIPTS"), "already told when A failed")
}

func TestReviewCancelLastWorker(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"))
	r := c.begun()["A"]
	b := uuid.NewString()
	c.hello(b)
	c.tool(t, c.credential, "reply_request", map[string]any{"session_id": b, "id": r.args["task"], "status": "cancelled"})
	require.Equal(t, "cancelled", c.state(r.id))
	require.Equal(t, 1, strings.Count(c.told(), task))
}

func TestReviewOrdinaryTeamThread(t *testing.T) {
	c := newWorkCase(t)
	c.team("lead")
	task := c.message("lead", "Publish it")
	r := c.one("lead", "work")
	require.NotContains(t, r.args, "worker")
	c.says(r, 204, "state", "working")
	id := c.reviewAsk(r)
	require.Equal(t, 303, c.reviewApprove(id))
	c.call("send_message", map[string]any{"to": "board", "reply_to": task, "body": "Thanks for taking this"})
	require.Equal(t, 204, c.reviewAct(id, "started"), "not a worker correction or a freeze")
}

func TestReviewExistingTeamName(t *testing.T) {
	c := newWorkCase(t)
	c.team("lead")
	// Simulate a previously legal team created before workers were installed.
	name := "w-abcdefghijklmno"
	c.reviewSQL("UPDATE teams SET name='" + name + "' WHERE name='lead'")
	w := c.page(c.token, url.Values{"action": {"message"}, "name": {name}, "body": {"Check it"}})
	require.Equal(t, 303, w.Code)
	c.one(name, "work")
}

func TestReviewPrompt(t *testing.T) {
	for _, char := range []string{"é", "<"} {
		t.Run(char, func(t *testing.T) {
			c := newWorkCase(t)
			w := changes("Fix")
			w["brief"] = strings.Repeat("B", 6000)
			task := c.call("start_workers", map[string]any{"title": "Totals", "goal": strings.Repeat("G", 280), "workers": []any{reads("First"), w}, "max_parallel": 1})["task"]
			first := c.begun()["First"]
			var corrections []string
			for _, suffix := range []string{"12", "34", "56"} {
				text := strings.Repeat(char, 1998/len(char)) + suffix
				// A correction may be refused for lack of prompt space, never silently accepted and lost.
				args := map[string]any{"session_id": c.chat, "task": task, "text": text}
				response := omniJSON(t, c.mcpCall(c.credential, "correct_workers", args), 200)
				if response["result"].(map[string]any)["isError"] == true {
					require.Equal(t, "<", char)
					require.Contains(t, []any{"rate_limited", "invalid_request"}, omniToolPayload(t, response)["error"].(map[string]any)["code"])
					break
				}
				corrections = append(corrections, text)
			}
			c.reports(first, "done", teamReport, "seen", len(corrections))
			for _, kind := range []string{"work", "review"} {
				r := c.begun()["Fix"]
				require.Equal(t, kind, r.args["run"], c.told())
				require.EqualValues(t, len(corrections), r.args["seq"])
				for _, text := range corrections {
					require.Contains(t, r.args["prompt"], text)
				}
				c.reports(r, "done", teamReport, "seen", len(corrections))
			}
		})
	}
}

func TestReviewWorkerIsNotAnAddress(t *testing.T) {
	c := newWorkCase(t)
	c.start(reads("A"))
	r := c.begun()["A"]
	w := c.page(c.token, url.Values{"action": {"message"}, "name": {r.args["team"].(string)}, "body": {"Other task"}})
	c.reports(r, "done", teamReport)
	c.sweep(time.Now())
	assert.GreaterOrEqual(t, w.Code, 400)
	assert.Equal(t, "0", c.text(`SELECT count(*) FROM items WHERE body='Other task' AND state='open'`))
}

func TestReviewStaleStops(t *testing.T) {
	for _, by := range []string{"crashed", "turn_ended"} {
		t.Run(by, func(t *testing.T) {
			c := newWorkCase(t)
			task := c.start(reads("Check"))
			for i, text := range []string{"Use cents", "Include tax", "Ignore February"} {
				r := c.begun()["Check"]
				require.NotEmpty(t, r.id)
				c.call("correct_workers", map[string]any{"task": task, "text": text})
				c.says(r, 204, "ended_by", by, "seen", i)
				// Advance past any retry backoff without aging the desktop heartbeat.
				c.reviewSQL(`UPDATE items SET data=json_remove(data,'$.next_at') WHERE title='Check'`)
				c.sweep(time.Now())
			}
			require.Contains(t, c.begun(), "Check", c.told())
		})
	}
}

func TestReviewCostOfSmallShares(t *testing.T) {
	c := newWorkCase(t)
	c.call("start_workers", map[string]any{"goal": "Check", "budget_usd": 0.1, "workers": []any{reads("A"), reads("B")}})
	runs := c.take()
	require.NotEmpty(t, runs)
	require.InDelta(t, 0.1, runs[0].args["budget_usd"], 1e-9, "one useful share instead of two below the minimum")
}

func TestReviewFindingAsk(t *testing.T) {
	c := newWorkCase(t)
	c.start(reads("A"), reads("B"))
	runs := c.begun()
	from := c.opens(runs["A"])
	result := omniJSON(t, c.mcpCall(c.credential, "send_message", map[string]any{"session_id": from, "to": "board", "ask": true, "body": "Evidence in tests"}), 200)["result"].(map[string]any)
	if result["isError"] == true {
		return
	}
	news := c.news(runs["B"], 0)
	require.Equal(t, []string{"finding: Evidence in tests"}, news, "an accepted finding must reach the other worker")
}

func TestReviewHeartbeatAfterRevocation(t *testing.T) {
	c := newWorkCase(t)
	peer := reviewPeer(c, "bob@example.com")
	task := c.start(reads("Look"))
	r := c.begun()["Look"]
	peer.private("mainframe")
	w := c.request("POST", "/api/omni/teams/runs/"+r.id, c.credential, map[string]any{"state": "working", "seen": 0})
	require.GreaterOrEqual(t, w.Code, 400, w.Body.String())
	require.Equal(t, "cancelled", c.state(task))
}

func TestReviewPausedCancellation(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Ship"))
	c.reviewPause()
	end := map[string]any{"task": task, "status": "cancelled", "request_id": uuid.NewString()}
	for range 2 {
		out := c.call("end_workers", end)
		require.Equal(t, "cancelled", c.state(task))
		assert.Equal(t, "cancelled", out["state"])
	}
	require.Empty(t, c.call("read_workers", map[string]any{})["tasks"])
}

func TestReviewBudgetLower(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("A"), reads("B"))
	runs := c.begun()
	require.Len(t, runs, 2)
	update := map[string]any{"task": task, "budget_usd": 1, "max_parallel": 1, "session_id": c.chat}
	omniJSON(t, c.mcpCall(c.credential, "start_workers", update), 200)
	out := c.call("read_workers", map[string]any{"task": task})
	held := runs["A"].args["budget_usd"].(float64) + runs["B"].args["budget_usd"].(float64)
	assert.GreaterOrEqual(t, out["budget_usd"], held)
}

func TestReviewGoal(t *testing.T) {
	c := newWorkCase(t)
	goal := strings.Repeat("a", 281)
	c.call("start_workers", map[string]any{"goal": goal, "workers": []any{reads("A")}})
	require.Contains(t, c.begun()["A"].args["prompt"], goal)
}
