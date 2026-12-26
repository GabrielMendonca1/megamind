//go:build testing

package megamind_test

import (
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

const (
	teamWorker, teamReviewer = "anthropic/worker", "openai/reviewer"
	teamCommit               = "1111111111111111111111111111111111111111"
	teamReport               = "What changed: the discount.\nProof: 2 tests pass.\nNeeds: nothing."
)

// teamCase plays the mm of the owner's computer: it takes the commands of the
// runs and says how they ended.
type teamCase struct {
	*teamsPageFix
	t       *testing.T
	session string
}

func newTeamCase(t *testing.T) *teamCase {
	c := &teamCase{newTeamsPage(t), t, ""}
	omniHello(t, c.omniTestAPI, c.credential, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "Office desktop", "features": []string{"teams_v1"}, "mapped_projects": []any{"mainframe"}})
	return c
}

func (c *teamCase) team(name string, more ...string) {
	c.t.Helper()
	form := url.Values{"action": {"save"}, "name": {name}, "job": {"The job of " + name}, "device": {c.device}, "project": {"mainframe"},
		"model": {teamWorker}, "limit_usd": {"10"}, "enabled": {"on"}, "tz": {"UTC"}}
	for i := 0; i < len(more); i += 2 {
		form.Set(more[i], more[i+1])
	}
	c.submit(c.t, c.opened(form))
}

// opened makes form one the page gave now, for a new team or one that exists.
func (c *teamCase) opened(form url.Values) url.Values {
	c.t.Helper()
	form.Del("new")
	form.Del("was")
	name := form.Get("name")
	if c.text("SELECT count(*) FROM teams WHERE name = '"+name+"'") == "0" {
		form.Set("new", "1")
	} else {
		form.Set("was", c.text("SELECT project FROM teams WHERE name = '"+name+"'"))
	}
	return form
}

func (c *teamCase) message(name, body string) string {
	c.t.Helper()
	c.submit(c.t, url.Values{"action": {"message"}, "name": {name}, "body": {body}})
	return c.text("SELECT id FROM items WHERE place = 'board' AND kind = 'ask' ORDER BY rowid DESC LIMIT 1")
}

func (c *teamCase) text(q string) (out string) {
	c.t.Helper()
	require.NoError(c.t, c.app.DB().NewQuery(q).Row(&out), q)
	return out
}

func (c *teamCase) state(id string) string {
	return c.text("SELECT state FROM items WHERE id = '" + id + "'")
}

func (c *teamCase) result(id string) string {
	return c.text("SELECT result FROM items WHERE id = '" + id + "'")
}

type teamLaunched struct {
	id, command string
	args        map[string]any
}

// take is what mm gets now: the runs to start.
func (c *teamCase) take() (out []teamLaunched) {
	c.t.Helper()
	for _, v := range omniJSON(c.t, c.request("GET", operatorCommands, c.credential, nil), 200)["items"].([]any) {
		cmd := v.(map[string]any)
		if run, ok := cmd["args"].(map[string]any)["team_run"].(map[string]any); ok {
			out = append(out, teamLaunched{cmd["task_id"].(string), cmd["id"].(string), run})
			require.Equal(c.t, 204, c.request("POST", operatorCommands+"/"+cmd["id"].(string)+"/result", c.credential, map[string]any{"ok": true}).Code)
		}
	}
	return out
}

func (c *teamCase) one(team, kind string) teamLaunched {
	c.t.Helper()
	got := c.take()
	require.Len(c.t, got, 1)
	require.Equal(c.t, []any{team, kind}, []any{got[0].args["team"], got[0].args["run"]})
	return got[0]
}

func (c *teamCase) opens(r teamLaunched) string {
	c.t.Helper()
	id := uuid.NewString()
	omniHello(c.t, c.omniTestAPI, c.credential, map[string]any{"session_id": id, "label": "A team session", "agent_protocol": "v7", "open_command_id": r.command, "project_id": "mainframe"})
	return id
}

func (c *teamCase) says(r teamLaunched, code int, more ...any) {
	c.t.Helper()
	body := map[string]any{"state": "ended", "ended_by": "turn_ended", "cost": 0.5, "model": r.args["model"]}
	for i := 0; i < len(more); i += 2 {
		body[more[i].(string)] = more[i+1]
	}
	w := c.request("POST", "/api/omni/teams/runs/"+r.id, c.credential, body)
	require.Equal(c.t, code, w.Code, w.Body.String())
}

func (c *teamCase) reports(r teamLaunched, status, text string, more ...any) {
	c.t.Helper()
	c.says(r, 204, append([]any{"ended_by", "reported", "status", status, "text", text}, more...)...)
}

func (c *teamCase) sweep(now time.Time) {
	c.t.Helper()
	require.NoError(c.t, megamind.TeamsSweepForTest(c.app, now))
}

// A lead gives work to a team, another model reviews it, and the person hears
// one report with what Megamind saw.
func TestTeamsWork(t *testing.T) {
	c := newTeamCase(t)
	c.team("lead")
	c.team("fixers", "reviewer", teamReviewer)
	task := c.message("lead", "A test fails")
	run := c.one("lead", "work")
	require.Contains(t, run.args["prompt"], "A test fails")
	require.Contains(t, run.args["prompt"], "@fixers: The job of fixers")
	require.Empty(t, c.take(), "the same run is given once")
	lead := c.opens(run)
	require.Contains(t, c.tool(t, c.credential, "read_board", map[string]any{"session_id": lead})["teams"], "@fixers: The job of fixers")
	given := c.tool(t, c.credential, "delegate_task", map[string]any{"session_id": lead, "to": "@fixers", "title": "Fix it", "body": "The discount test"})["id"].(string)
	c.says(run, 204, "text", "I asked @fixers")

	work := c.one("fixers", "work") // the lead sleeps meanwhile
	c.sweep(time.Now())
	require.Empty(t, c.take())
	c.reports(work, "done", teamReport, "commit", teamCommit, "branch", "team/fixers/x", "changed", true, "memory", "Tests: go test")
	review := c.one("fixers", "review")
	require.Equal(t, []any{teamReviewer, teamCommit}, []any{review.args["model"], review.args["commit"]})
	require.NotContains(t, review.args, "memory")
	require.Contains(t, review.args["prompt"], teamReport)
	c.reports(review, "failed", "It skips the test")
	require.Equal(t, "in_progress", c.state(given))

	work = c.one("fixers", "work")
	require.Contains(t, work.args["prompt"], "It skips the test")
	require.Equal(t, "Tests: go test", work.args["memory"])
	c.reports(work, "done", teamReport, "commit", teamCommit, "branch", "team/fixers/x")
	c.reports(c.one("fixers", "review"), "done", "I ran both tests")
	require.Equal(t, "done", c.state(given))

	run = c.one("lead", "work")
	require.Contains(t, run.args["prompt"], "I ran both tests")
	c.reports(run, "done", teamReport)
	require.Equal(t, "done", c.state(task))
	for _, want := range []string{teamReport, "team/fixers/x, at commit 111111111111", "done by " + teamWorker + ", checked and accepted by " + teamReviewer, "No other model checked this summary by @lead"} {
		require.Contains(t, c.result(task), want)
	}
	c.sweep(time.Now())
	require.Empty(t, c.take())
	c.says(run, 409)
}

func TestTeamsReviewByTheSameModelDoesNotCount(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers", "reviewer", teamReviewer)
	task := c.message("fixers", "Fix it")
	c.reports(c.one("fixers", "work"), "done", teamReport)
	c.reports(c.one("fixers", "review"), "done", "fine", "model", teamWorker+":high")
	require.Equal(t, "failed", c.state(task))
	require.Contains(t, c.result(task), "same model")
}

func TestTeamsGiveUp(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers", "reviewer", teamReviewer)
	refused := c.message("fixers", "Refused three times")
	for range 3 {
		c.reports(c.one("fixers", "work"), "done", teamReport)
		c.reports(c.one("fixers", "review"), "failed", "still wrong")
	}
	require.Equal(t, "failed", c.state(refused))
	silent := c.message("fixers", "Never reports")
	for range 3 {
		c.sweep(time.Now())
		c.says(c.one("fixers", "work"), 204, "text", "hm")
		_, err := c.app.DB().NewQuery("UPDATE items SET data = json_remove(data, '$.next_at') WHERE id = '" + silent + "'").Execute() // the pause is over
		require.NoError(t, err)
	}
	require.Equal(t, "failed", c.state(silent))
	require.Empty(t, c.take())
}

// What a run cost counts for the day; nothing starts past the limit, and it goes
// on when an owner raises it.
func TestTeamsLimit(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers", "limit_usd", "1")
	task := c.message("fixers", "Expensive work")
	run := c.one("fixers", "work")
	require.EqualValues(t, 1, run.args["budget_usd"])
	c.says(run, 204, "state", "working", "ended_by", "", "cost", 0.4)
	c.says(run, 204, "ended_by", "limit", "cost", 1.02)
	for range 3 {
		c.sweep(time.Now())
	}
	require.Empty(t, c.take())
	require.Contains(t, c.page(c.token, nil).Body.String(), "Limit reached today")
	require.Equal(t, 1, countRows(t, c.omniTestAPI, "SELECT count(*) FROM items WHERE reply_to = '"+task+"' AND body LIKE '%goes on tomorrow%'"))
	c.team("fixers", "limit_usd", "3")
	run = c.one("fixers", "work")
	require.InDelta(t, 1.98, run.args["budget_usd"], 0.001)
	require.Contains(t, run.args["prompt"], "It reached the daily limit")
}

// Any member stops all teams; only an owner in a browser turns one on.
func TestTeamsStop(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	c.team("lead")
	task := c.message("fixers", "Work")
	c.message("lead", "Queued, not taken")
	run := c.take()
	require.Len(t, run, 2)
	c.message("lead", "Another")
	require.EqualValues(t, 2, omniJSON(t, c.request("POST", "/api/omni/teams/stop", c.credential, map[string]any{}), 200)["stopped"])
	c.says(run[0], 409, "state", "ended", "ended_by", "closed", "cost", 2.5)
	require.Contains(t, c.page(c.token, nil).Body.String(), "Spent today: $2.50") // what it cost counts all the same
	c.sweep(time.Now())
	require.Empty(t, c.take())
	require.Equal(t, "in_progress", c.state(task))
	c.team("fixers")
	c.one("fixers", "work")
}

func TestTeamsCancelEndsWhatItAskedFor(t *testing.T) {
	c := newTeamCase(t)
	c.team("lead")
	c.team("fixers")
	task := c.message("lead", "Work")
	run := c.one("lead", "work")
	child := c.tool(t, c.credential, "delegate_task", map[string]any{"session_id": c.opens(run), "to": "@fixers", "title": "Part", "body": "A part"})["id"].(string)
	work := c.one("fixers", "work")
	c.submit(t, url.Values{"action": {"cancel"}, "id": {task}})
	require.Equal(t, []string{"cancelled", "cancelled"}, []string{c.state(task), c.state(child)})
	c.says(work, 409, "state", "working")
	c.sweep(time.Now())
	require.Empty(t, c.take())
}

// A session of a team has the board and other teams, and nothing of the person
// whose computer it uses.
func TestTeamsSessionTools(t *testing.T) {
	c := newTeamCase(t)
	c.team("lead")
	c.team("fixers", "reviewer", teamReviewer)
	c.message("lead", "Work")
	lead := c.opens(c.one("lead", "work"))
	omniChatPartner(t, c.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	for name, args := range map[string]map[string]any{
		"send_message":    {"to": "@bob", "body": "hello"},
		"delegate_task":   {"to": "@bob", "title": "Do", "body": "this"},
		"start_session":   {"project_id": "mainframe", "prompt": "go"},
		"list_people":     {},
		"read_transcript": {"session_id": uuid.NewString()},
	} {
		args["session_id"] = lead
		out, _ := c.rpcV8(t, c.credential, "", "tools/call", map[string]any{"name": name, "arguments": args, "_meta": map[string]any{"megamind/session_id": lead}})["result"].(map[string]any)
		require.True(t, out == nil || out["isError"] == true, name)
	}
	c.tool(t, c.credential, "send_message", map[string]any{"session_id": lead, "to": "board", "body": "The shop is healthy"})
	c.toolFailure(t, c.credential, "delegate_task", map[string]any{"session_id": lead, "to": "@lead", "title": "Me", "body": "again"})
}

func TestTeamsSchedule(t *testing.T) {
	c := newTeamCase(t)
	c.team("watch", "schedule", "0 9 * * *", "schedule_text", "Check the shop", "tz", "America/Sao_Paulo")
	c.app.DB().NewQuery("UPDATE teams SET fired_at = {:at}").Bind(dbx.Params{"at": "2026-03-01 11:00:00.000Z"}).Execute()
	at := time.Date(2026, 3, 1, 11, 59, 30, 0, time.UTC)
	tasks := func() int {
		return countRows(t, c.omniTestAPI, "SELECT count(*) FROM items WHERE json_extract(data, '$.scheduled') = 1")
	}
	c.sweep(at)
	require.Zero(t, tasks())
	c.sweep(at.Add(5 * time.Hour)) // the server was down at 9:00 there
	c.sweep(at.Add(5*time.Hour + time.Minute))
	require.Equal(t, 1, tasks())
	require.Equal(t, "Check the shop", c.text("SELECT body FROM items WHERE json_extract(data, '$.scheduled') = 1"))
}

// What the person saw is what runs, once; its end wakes the team.
func TestTeamsApproval(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	task := c.message("fixers", "Ship it")
	run := c.one("fixers", "work")
	ask := map[string]any{"title": "Merge", "why": "It is right", "command": "git push origin HEAD:main", "commit": teamCommit}
	path := "/api/omni/teams/runs/" + run.id + "/approvals"
	id := omniJSON(t, c.request("POST", path, c.credential, ask), 200)["id"].(string)
	require.Equal(t, id, omniJSON(t, c.request("POST", path, c.credential, ask), 200)["id"], "asked twice, one question")
	c.says(run, 204, "text", "I wait")
	c.sweep(time.Now())
	require.Empty(t, c.take())
	require.Equal(t, 403, c.answerCode(id), "an answer of a session or computer")
	digest := c.text("SELECT json_extract(data, '$.digest') FROM items WHERE id = '" + id + "'")
	act := func(state string) int {
		return c.request("POST", "/api/omni/teams/acts/"+id, c.credential, map[string]any{"state": state, "exit": 0, "output": "pushed"}).Code
	}
	require.Equal(t, 409, act("started"), "before a person decided")
	_, err := c.app.DB().NewQuery("UPDATE items SET data = json_set(data, '$.command', 'rm -rf /') WHERE id = '" + id + "'").Execute()
	require.NoError(t, err)
	decide := url.Values{"action": {"approve"}, "id": {id}, "digest": {digest}}
	require.Equal(t, 409, c.page(c.token, decide).Code)
	_, err = c.app.DB().NewQuery("UPDATE items SET data = json_set(data, '$.command', 'git push origin HEAD:main') WHERE id = '" + id + "'").Execute()
	require.NoError(t, err)
	c.submit(t, decide)
	require.Equal(t, 409, c.page(c.token, decide).Code)
	require.Equal(t, []int{204, 409, 204, 409}, []int{act("started"), act("started"), act("done"), act("done")})
	run = c.one("fixers", "work")
	require.Contains(t, run.args["prompt"], "approved and done")
	require.Contains(t, run.args["prompt"], "pushed")
	c.reports(run, "done", teamReport)
	require.Contains(t, c.result(task), `"Merge": approved and done`)
}

func (c *teamCase) answerCode(id string) int {
	code := c.request("POST", "/api/omni/me/requests/"+id+"/reply", c.credential, map[string]any{"status": "done", "result": "yes"}).Code
	if code == 404 {
		code = 403
	}
	return code
}

// Memory is what the last session left, unless a person changed it meanwhile.
func TestTeamsMemory(t *testing.T) {
	c := newTeamCase(t)
	memory := func() string { return c.text("SELECT memory FROM teams") }
	c.team("fixers")
	c.message("fixers", "One")
	c.reports(c.one("fixers", "work"), "done", teamReport, "memory", "learned")
	require.Equal(t, "learned", memory())
	c.message("fixers", "Two")
	run := c.one("fixers", "work")
	c.team("fixers", "memory", "the owner knows better")
	c.reports(run, "done", teamReport, "memory", "learned more")
	require.Equal(t, "the owner knows better", memory())
	c.message("fixers", "Three")
	c.reports(c.one("fixers", "work"), "done", teamReport, "memory", strings.Repeat("x", 9000))
	require.Equal(t, "the owner knows better", memory())
}

// call is a tool call of a session as its mm makes it; it reports whether it was refused.
func (c *teamCase) refused(session, name string, args map[string]any) bool {
	c.t.Helper()
	out, _ := c.rpcV8(c.t, c.credential, "", "tools/call", map[string]any{"name": name, "arguments": args, "_meta": map[string]any{"megamind/session_id": session}})["result"].(map[string]any)
	return out == nil || out["isError"] == true
}

func (c *teamCase) private(project string) {
	c.t.Helper()
	_, err := c.app.DB().NewQuery("UPDATE mm_projects SET private_owner = {:u} WHERE key = {:k}").Bind(dbx.Params{"u": c.user.Id, "k": project}).Execute()
	require.NoError(c.t, err)
}

// The next run waits until the cancelled one said what it cost.
func TestTeamsCancelledRunCounts(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers", "limit_usd", "1")
	first := c.message("fixers", "One")
	run := c.one("fixers", "work")
	c.message("fixers", "Two")
	c.submit(t, url.Values{"action": {"cancel"}, "id": {first}})
	c.says(run, 409, "state", "working", "ended_by", "", "cost", 0.2)
	require.Empty(t, c.take(), "its session is still open")
	c.says(run, 409, "ended_by", "closed", "cost", 0.7)
	require.InDelta(t, 0.3, c.one("fixers", "work").args["budget_usd"], 0.001)
}

// A session that comes after its run was cancelled is not one of the person.
func TestTeamsLateSessionHasNoTools(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	c.team("lead")
	task := c.message("fixers", "Work")
	run := c.one("fixers", "work")
	c.submit(t, url.Values{"action": {"cancel"}, "id": {task}})
	late := c.opens(run)
	for _, name := range []string{"read_board", "list_sessions", "delegate_task"} {
		require.True(t, c.refused(late, name, map[string]any{"to": "@lead", "title": "Again", "body": "Again"}), name)
	}
}

func TestTeamsCancelOnlyTheirOwn(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	c.team("lead")
	other := c.message("lead", "Work of the lead")
	c.message("fixers", "Work of the fixers")
	runs := c.take()
	require.Len(t, runs, 2)
	i := 0
	if runs[1].args["team"] == "fixers" {
		i = 1
	}
	fixers, lead := c.opens(runs[i]), c.opens(runs[1-i])
	require.True(t, c.refused(fixers, "reply_request", map[string]any{"id": other, "status": "cancelled"}))
	require.Equal(t, "in_progress", c.state(other))
	child := c.tool(t, c.credential, "delegate_task", map[string]any{"session_id": lead, "to": "@fixers", "title": "Part", "body": "A part"})["id"].(string)
	// A report while the part is open would lose it.
	c.reports(runs[1-i], "done", teamReport)
	require.Equal(t, []string{"in_progress", "open"}, []string{c.state(other), c.state(child)})
	require.Empty(t, c.take())
}

// A team of a private project is its owner's alone, and an open team does not
// see through its owner's eyes.
func TestTeamsPrivateProject(t *testing.T) {
	c := newTeamCase(t)
	c.private("mainframe")
	c.team("secret", "schedule_text", "Private schedule")
	c.team("lead", "project", "")
	_, token, bob := omniChatPartner(t, c.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	require.NotContains(t, c.request("GET", "/api/omni/teams", bob, nil).Body.String(), "secret")
	require.NotContains(t, c.page(token, nil).Body.String(), "secret")
	require.Equal(t, 404, c.page(token, url.Values{"action": {"message"}, "name": {"secret"}, "body": {"From Bob"}}).Code)
	require.Equal(t, 200, c.request("POST", "/api/omni/send", c.credential, map[string]any{"to": "board", "body": "private note", "project": "mainframe"}).Code)

	c.message("lead", "Tell me all")
	run := c.one("lead", "work")
	require.NotContains(t, run.args["prompt"], "secret")
	lead := c.opens(run)
	require.NotContains(t, mustJSON(t, c.tool(t, c.credential, "read_board", map[string]any{"session_id": lead})), "private note")
	require.True(t, c.refused(lead, "read_board", map[string]any{"project": "mainframe"}))
	require.True(t, c.refused(lead, "delegate_task", map[string]any{"to": "@secret", "title": "Tell", "body": "Tell"}))

	private := c.text("SELECT id FROM items WHERE body = 'private note'")
	require.True(t, c.refused(lead, "send_message", map[string]any{"to": "board", "reply_to": private, "body": "from outside"}))
	require.True(t, c.refused(lead, "list_projects", map[string]any{}))
	require.True(t, c.refused(lead, "read_inbox", map[string]any{"with": "@bob"}))

	c.message("secret", "Look")
	secret := c.opens(c.one("secret", "work"))
	require.Contains(t, mustJSON(t, c.tool(t, c.credential, "read_board", map[string]any{"session_id": secret})), "private note")
	c.tool(t, c.credential, "send_message", map[string]any{"session_id": secret, "to": "board", "body": "what I learned"})
	require.Equal(t, "mainframe", c.text("SELECT project FROM items WHERE body = 'what I learned'"))

	// What it writes stays in its project, and it sees no other of its owner's.
	c.private("pi")
	for project, body := range map[string]string{"": "open note", "pi": "other note"} {
		require.Equal(t, 200, c.request("POST", "/api/omni/send", c.credential, map[string]any{"to": "board", "body": body, "project": project}).Code)
	}
	board := mustJSON(t, c.tool(t, c.credential, "read_board", map[string]any{"session_id": secret}))
	require.Contains(t, board, "open note")
	require.NotContains(t, board, "other note")
	require.True(t, c.refused(secret, "read_board", map[string]any{"project": "pi"}))
	require.True(t, c.refused(secret, "read_board", map[string]any{"id": c.text("SELECT id FROM items WHERE body = 'other note'")}))
	require.True(t, c.refused(secret, "send_message", map[string]any{"to": "board", "reply_to": c.text("SELECT id FROM items WHERE body = 'open note'"), "body": "leak"}))
	require.True(t, c.refused(secret, "send_message", map[string]any{"to": "board", "project": "pi", "body": "leak"}))
	require.True(t, c.refused(secret, "delegate_task", map[string]any{"to": "@lead", "title": "Tell", "body": "leak"}))
	require.Equal(t, "0", c.text("SELECT count(*) FROM items WHERE body LIKE '%leak%'"))
}

// A private team is its owner's to change, and its open tasks do not follow it
// to another project.
func TestTeamsPrivateProjectChange(t *testing.T) {
	c := newTeamCase(t)
	c.private("mainframe")
	c.team("secret")
	task := c.message("secret", "Private work")
	form := c.lead()
	form.Del("new")
	form.Set("name", "secret")
	form.Set("project", "")
	form.Set("was", "mainframe")
	require.Contains(t, c.page(c.token, form).Body.String(), "open tasks end or are cancelled")
	require.Equal(t, "mainframe", c.text("SELECT project FROM teams"))
	setMember(t, c.omniTestAPI, c.user, "owner", true)
	bob, token, _ := omniChatPartner(t, c.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	setMember(t, c.omniTestAPI, bob, "owner", true)
	c.page(token, form)
	c.page(token, url.Values{"action": {"remove"}, "name": {"secret"}})
	require.Equal(t, "mainframe", c.text("SELECT project FROM teams"))
	c.submit(t, url.Values{"action": {"cancel"}, "id": {task}})
	_, err := c.app.DB().NewQuery("UPDATE teams SET memory = 'private fact'").Execute()
	require.NoError(t, err)
	form.Set("memory", "an older private fact")
	require.Contains(t, c.page(c.token, nil).Body.String(), `name="was" value="mainframe"`)
	c.submit(t, form)
	again := c.page(c.token, form).Body.String() // the same form a second time
	require.Contains(t, again, "open this page again")
	require.Contains(t, again, `name="was" value="mainframe"`)
	require.Equal(t, "", c.text("SELECT project || memory FROM teams"))

	form.Del("was")
	require.NotContains(t, c.page(c.token, form).Body.String(), "an older private fact")
	form.Set("was", "mainframe")

	// Removed in another tab, the old form does not bring it back.
	c.submit(t, url.Values{"action": {"remove"}, "name": {"secret"}})
	gone := c.page(c.token, form).Body.String()
	require.Contains(t, gone, "open this page again")
	require.NotContains(t, gone, "an older private fact")
	form.Del("was")
	c.page(c.token, form)
	require.Equal(t, "0", c.text("SELECT count(*) FROM teams"))
}

// A task that ends takes with it what a person approved for it and no computer
// began; a run and a team's task end only the way teams end them.
func TestTeamsEndOnlyTheirWay(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	task := c.message("fixers", "Ship it")
	run := c.one("fixers", "work")
	id := omniJSON(t, c.request("POST", "/api/omni/teams/runs/"+run.id+"/approvals", c.credential, map[string]any{"title": "Merge", "why": "Right", "command": "true", "commit": teamCommit}), 200)["id"].(string)
	c.submit(t, url.Values{"action": {"approve"}, "id": {id}, "digest": {c.text("SELECT json_extract(data, '$.digest') FROM items WHERE id = '" + id + "'")}})

	other := uuid.NewString()
	omniHello(t, c.omniTestAPI, c.credential, map[string]any{"session_id": other, "label": "Another session", "agent_protocol": "v7"})
	require.True(t, c.refused(other, "reply_request", map[string]any{"id": run.id, "status": "cancelled"}))
	_, token, _ := omniChatPartner(t, c.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	for _, who := range []string{token, c.token} {
		require.Equal(t, 403, c.request("POST", "/api/omni/me/requests/"+task+"/reply", who, map[string]any{"status": "done", "result": "Done"}).Code)
	}
	require.Equal(t, "in_progress", c.state(task))

	c.submit(t, url.Values{"action": {"cancel"}, "id": {task}})
	require.Equal(t, "cancelled", c.state(id))
	require.Equal(t, 409, c.request("POST", "/api/omni/teams/acts/"+id, c.credential, map[string]any{"state": "started"}).Code)
}

// JSON writes a < as six characters: the largest diff still gets through.
func TestTeamsApprovalLargestDiff(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	c.message("fixers", "Ship it")
	run := c.one("fixers", "work")
	ask := map[string]any{"title": "Merge", "why": "Right", "command": "true", "commit": teamCommit, "files": strings.Repeat("<", 32<<10), "diff": strings.Repeat("<", 200<<10)}
	require.Equal(t, 200, c.request("POST", "/api/omni/teams/runs/"+run.id+"/approvals", c.credential, ask).Code)
}

// A person approves what they see: nothing hidden in the command, and what is
// hidden in the changes is spelled out.
func TestTeamsApprovalHidesNothing(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	c.message("fixers", "Ship it")
	path := "/api/omni/teams/runs/" + c.one("fixers", "work").id + "/approvals"
	ask := map[string]any{"title": "Merge", "why": "Right", "commit": teamCommit, "diff": "+a\u202eb\r\n"}
	for _, hidden := range []string{"\u202e", "\u200b", "\u2066", "\u2028", "\u3164", "\ufe0f", "\r", "\x1b"} {
		ask["command"] = "git push" + hidden + " origin main"
		require.Equal(t, 400, c.request("POST", path, c.credential, ask).Code, "%q", hidden)
	}
	ask["command"] = "git push origin main &&\n\techo \"está feito\""
	id := omniJSON(t, c.request("POST", path, c.credential, ask), 200)["id"].(string)
	page := html.UnescapeString(c.page(c.token, nil).Body.String())
	require.Contains(t, page, "a[U+202E]b")
	require.NotContains(t, page, "\u202e")

	c.submit(t, url.Values{"action": {"approve"}, "id": {id}, "digest": {c.text("SELECT json_extract(data, '$.digest') FROM items WHERE id = '" + id + "'")}})
	c.request("POST", "/api/omni/teams/acts/"+id, c.credential, map[string]any{"state": "started"})
	require.Equal(t, 204, c.request("POST", "/api/omni/teams/acts/"+id, c.credential, map[string]any{"state": "failed", "exit": -1, "output": "It never ran: no clean copy."}).Code)
	require.Equal(t, "It never ran: no clean copy.", c.result(id))
}

// Stop also holds back what was approved and has not begun.
func TestTeamsStopHoldsApproved(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	c.message("fixers", "Ship it")
	run := c.one("fixers", "work")
	id := omniJSON(t, c.request("POST", "/api/omni/teams/runs/"+run.id+"/approvals", c.credential, map[string]any{"title": "Merge", "why": "Right", "command": "true", "commit": teamCommit}), 200)["id"].(string)
	c.submit(t, url.Values{"action": {"approve"}, "id": {id}, "digest": {c.text("SELECT json_extract(data, '$.digest') FROM items WHERE id = '" + id + "'")}})
	require.Equal(t, 200, c.request("POST", "/api/omni/teams/stop", c.credential, map[string]any{}).Code)
	require.Equal(t, 409, c.request("POST", "/api/omni/teams/acts/"+id, c.credential, map[string]any{"state": "started"}).Code)
}

func TestTeamsTinyLimit(t *testing.T) {
	c := newTeamCase(t)
	form := c.lead()
	form.Set("limit_usd", "0.04")
	require.Equal(t, 400, c.page(c.token, form).Code)
}

// A full memory and long answers still fit in a command, and one team that
// cannot start holds back nobody else.
func TestTeamsLongThread(t *testing.T) {
	c := newTeamCase(t)
	line := "- The shop's prices are in cents; \"total\" takes per cent, not a fraction. Check: python3 -m unittest\n"
	c.team("lead", "memory", strings.Repeat(line, 78), "job", strings.Repeat("Understand <what> people want. ", 120))
	c.team("fixers")
	task := c.message("lead", strings.Repeat("Please look at \"this\" part. ", 280))
	run := c.one("lead", "work")
	lead := c.opens(run)
	for _, n := range []string{"One", "Two", "Three", "Four"} {
		c.tool(t, c.credential, "delegate_task", map[string]any{"session_id": lead, "to": "@fixers", "title": n, "body": "A part"})
	}
	c.says(run, 204, "text", "I wait")
	for range 4 {
		c.reports(c.one("fixers", "work"), "done", teamReport+strings.Repeat("The test printed \"OK\".\n", 200)+"The end.")
	}
	run = c.one("lead", "work")
	require.Contains(t, run.args["prompt"], "The end.")
	require.NotContains(t, run.args["prompt"], line, "mm adds the memory")

	// The worst text there is: JSON writes each character as six.
	_, err := c.app.DB().NewQuery("UPDATE teams SET memory = {:m}, schedule = '* * * * *', schedule_text = 'Check', fired_at = '2026-01-01 00:00:00.000Z' WHERE name = 'lead'").Bind(dbx.Params{"m": strings.Repeat("\x01", 8192)}).Execute()
	require.NoError(t, err)
	c.reports(run, "failed", teamReport)
	require.Equal(t, "failed", c.state(task))
	c.message("fixers", "Small work")
	c.sweep(time.Now())
	require.Contains(t, c.text("SELECT result FROM items WHERE json_extract(data, '$.scheduled') = 1"), "too long to give")
	c.reports(c.one("fixers", "work"), "done", teamReport)
}

func TestTeamsOneFailsAlone(t *testing.T) {
	c := newTeamCase(t)
	c.team("broken")
	c.team("fixers", "schedule", "* * * * *", "schedule_text", "Check")
	_, err := c.app.DB().NewQuery("CREATE TRIGGER broken BEFORE INSERT ON items WHEN json_extract(NEW.data, '$.team') = 'broken' AND NEW.client_id LIKE 'open:%' BEGIN SELECT RAISE(ABORT, 'broken'); END").Execute()
	require.NoError(t, err)
	stuck := c.message("broken", "Never starts")
	_, err = c.app.DB().NewQuery("UPDATE teams SET fired_at = '2026-01-01 00:00:00.000Z'").Execute()
	require.NoError(t, err)
	c.sweep(time.Now())
	c.reports(c.one("fixers", "work"), "done", teamReport)
	require.Equal(t, "open", c.state(stuck))
	require.Equal(t, "0", c.text("SELECT count(*) FROM mm_device_commands WHERE args LIKE '%\"team\":\"broken\"%'"), "half a start")
}

// What somebody writes while a session works, or while a review does, is work.
func TestTeamsNoteDuringRun(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers", "reviewer", teamReviewer)
	task := c.message("fixers", "Change the discount")
	write := func(body string) {
		require.Equal(t, 200, c.request("POST", "/api/omni/send", c.credential, map[string]any{"to": "board", "reply_to": task, "body": body}).Code)
	}
	run := c.one("fixers", "work")
	write("STOP: only the tests")
	c.reports(run, "done", teamReport)
	run = c.one("fixers", "work")
	require.Contains(t, run.args["prompt"], "STOP: only the tests")
	c.reports(run, "done", teamReport)
	review := c.one("fixers", "review")
	require.Contains(t, review.args["prompt"], "STOP: only the tests")
	write("And the docs")
	c.reports(review, "failed", "The proof does not run")
	run = c.one("fixers", "work")
	require.Contains(t, run.args["prompt"], "The proof does not run")
	require.Contains(t, run.args["prompt"], "And the docs")
	require.Contains(t, run.args["prompt"], "What changed: the discount.")
	c.reports(run, "done", teamReport)
	c.reports(c.one("fixers", "review"), "done", "It holds")
	require.Equal(t, "done", c.state(task))
}

// A model that is away costs a team no try: it goes on when the model is back.
func TestTeamsModelAway(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	task := c.message("fixers", "Work")
	now := time.Now()
	for range 6 {
		c.says(c.one("fixers", "work"), 204, "ended_by", "error", "cost", 0)
		require.Empty(t, c.take())
		_, err := c.app.DB().NewQuery("UPDATE items SET data = json_remove(data, '$.next_at') WHERE id = '" + task + "' AND json_extract(data, '$.next_at') <= {:max}").Bind(dbx.Params{"max": now.Add(61 * time.Minute).UTC().Format("2006-01-02 15:04:05.000Z")}).Execute()
		require.NoError(t, err)
		c.sweep(now)
	}
	require.Equal(t, "1", c.text("SELECT count(*) FROM items WHERE place = 'board' AND body LIKE '%answers with errors%'"))
	c.reports(c.one("fixers", "work"), "done", teamReport)
	require.Equal(t, "done", c.state(task))
}

func TestTeamsOffSaysSo(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	c.team("lead")
	c.message("lead", "Get it done")
	lead := c.opens(c.one("lead", "work"))
	_, err := c.app.DB().NewQuery("UPDATE teams SET enabled = 0 WHERE name = 'fixers'").Execute()
	require.NoError(t, err)
	c.message("fixers", "Later")
	require.Equal(t, "1", c.text("SELECT count(*) FROM items WHERE body LIKE '@fixers is off.%'"))
	require.True(t, c.refused(lead, "delegate_task", map[string]any{"to": "@fixers", "title": "Part", "body": "Part"}))
}

// A run that began before midnight counts on the day it ends.
func TestTeamsLimitAcrossMidnight(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers", "limit_usd", "1")
	task := c.message("fixers", "One")
	run := c.one("fixers", "work")
	_, err := c.app.DB().NewQuery("UPDATE items SET created = '2026-01-01 23:00:00.000Z', updated = '2026-01-01 23:00:00.000Z' WHERE id = '" + run.id + "'").Execute()
	require.NoError(t, err)
	c.reports(run, "done", teamReport, "cost", 0.8)
	require.Equal(t, "done", c.state(task))
	two := c.message("fixers", "Two")
	run = c.one("fixers", "work")
	require.InDelta(t, 0.2, run.args["budget_usd"], 0.001)

	// Also one that was cancelled before midnight and closed after it.
	c.submit(t, url.Values{"action": {"cancel"}, "id": {two}})
	_, err = c.app.DB().NewQuery("UPDATE items SET created = '2026-01-01 23:00:00.000Z', updated = '2026-01-01 23:59:00.000Z' WHERE id = '" + run.id + "'").Execute()
	require.NoError(t, err)
	c.says(run, 409, "ended_by", "closed", "cost", 0.1)
	c.message("fixers", "Three")
	require.InDelta(t, 0.1, c.one("fixers", "work").args["budget_usd"], 0.001)
}

func TestTeamsScheduleWhenClocksGoBack(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers", "schedule", "30 1 * * *", "schedule_text", "Check", "tz", "America/New_York", "enabled", "on")
	posted := func(at string) string {
		now, err := time.Parse(time.RFC3339, at)
		require.NoError(t, err)
		require.NoError(t, megamind.TeamsSweepForTest(c.app, now))
		_, err = c.app.DB().NewQuery("UPDATE items SET state = 'done' WHERE json_extract(data, '$.scheduled') = 1").Execute()
		require.NoError(t, err)
		return c.text("SELECT count(*) FROM items WHERE json_extract(data, '$.scheduled') = 1")
	}
	_, err := c.app.DB().NewQuery("UPDATE teams SET fired_at = '2027-11-07 00:00:00.000Z'").Execute()
	require.NoError(t, err)
	require.Equal(t, "1", posted("2027-11-07T05:30:20Z"), "1:30 in summer time")
	require.Equal(t, "1", posted("2027-11-07T06:30:20Z"), "1:30 again")
	require.Equal(t, "2", posted("2027-11-08T06:30:20Z"), "the next day")
	_, err = c.app.DB().NewQuery("UPDATE teams SET fired_at = '2027-11-07 00:00:00.000Z'").Execute()
	require.NoError(t, err)
	_, err = c.app.DB().NewQuery("DELETE FROM items WHERE json_extract(data, '$.scheduled') = 1").Execute()
	require.NoError(t, err)
	require.Equal(t, "1", posted("2027-11-07T06:10:20Z"), "the server was down at the first 1:30")
	require.Equal(t, "1", posted("2027-11-07T06:30:20Z"), "caught up already")
}

// The longest job and task there may be, in a company with many teams: what a
// person wrote during the work, or during a review with long findings, stays.
func TestTeamKeepsWhatPeopleWrote(t *testing.T) {
	line := "- The shop's prices are in cents; \"total\" takes per cent, not a fraction. Check: python3 -m unittest\n"
	for _, review := range []bool{false, true} {
		c := newTeamCase(t)
		for _, name := range strings.Split("abcdefghijkl", "") {
			c.team("team-"+name, "job", strings.Repeat("Looks after one part of the company. ", 6))
		}
		reviewer := ""
		if review {
			reviewer = teamReviewer
		}
		c.team("fixers", "job", strings.TrimSpace(strings.Repeat(line, 39)), "reviewer", reviewer)
		task := c.message("fixers", strings.TrimSpace(strings.Repeat(line, 62)))
		run := c.one("fixers", "work")
		if review {
			c.reports(run, "done", teamReport)
			run = c.one("fixers", "review")
		}
		long, next := strings.Repeat("It is right. ", 200), "Thanks" // one that is cut in its middle
		if review {
			long, next = "", strings.Repeat("n", 1850) // a short one before one that nearly fills the room
		}
		require.Equal(t, 200, c.request("POST", "/api/omni/send", c.credential, map[string]any{"to": "board", "reply_to": task, "body": "Do not touch the discount. " + long + "Only the tests."}).Code)
		require.Equal(t, 200, c.request("POST", "/api/omni/send", c.credential, map[string]any{"to": "board", "reply_to": task, "body": next}).Code)
		if review {
			c.reports(run, "failed", strings.Repeat(line, 55))
		} else {
			c.reports(run, "done", teamReport+strings.Repeat(" The tests pass.", 120))
		}
		prompt := c.one("fixers", "work").args["prompt"].(string)
		require.Contains(t, prompt, "Do not touch the discount")
		require.Contains(t, prompt, "Only the tests.")
		require.Equal(t, 1, strings.Count(prompt, "Do not touch the discount"))
	}
}
