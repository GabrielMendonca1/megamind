//go:build testing

package megamind_test

import (
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// asks has the hive ask for a landing now.
func (c *hiveCase) asks(session, work string) map[string]any {
	c.t.Helper()
	return c.uses(session, "hive_land", map[string]any{"work": work, "why": "Reviewed"})
}

// rests ends a session of the hive that has to wait for a person.
func (c *hiveCase) rests(run teamLaunched, session string) {
	c.t.Helper()
	c.uses(session, "hive_settle", map[string]any{"state": "waiting", "text": "What now?"})
	c.says(run, 204)
}

// prompts are those of the sessions that start now.
func (c *hiveCase) prompts() (all string) {
	c.t.Helper()
	for _, r := range c.pull() {
		all += r.args["prompt"].(string)
	}
	return all
}

// untaken makes a board task old enough for the hive.
func (c *hiveCase) untaken(id any) {
	c.t.Helper()
	c.sql("UPDATE items SET created = strftime('%Y-%m-%d %H:%M:%fZ', 'now', '-11 minutes') WHERE id = '" + id.(string) + "'")
	c.sweep(time.Now())
}

// A session that saw a stranger's words is outside, and so is all it writes: what
// the hive makes of that waits for a person.
func TestOutsideFollowsTheSession(t *testing.T) {
	// How Bob's session saw something, and what it then says to the hive.
	sees := map[string]func(c *hiveCase, bob *workCase) (header []string){
		"the hive wrote to it": func(c *hiveCase, bob *workCase) []string {
			c.signals(204, whatsapp(1))
			run, session := c.wakes()
			c.uses(session, "hive_steer", map[string]any{"session": bob.chat, "text": "No tax in the totals"})
			c.uses(session, "hive_settle", map[string]any{"state": "dropped", "text": "Given to a session"})
			c.says(run, 204)
			require.Equal(c.t, true, bob.inbox()[0].(map[string]any)["outside"])
			return nil
		},
		"it read a chat": func(c *hiveCase, bob *workCase) []string { return []string{"Megamind-Outside", "1"} },
		"it was opened by one that did": func(c *hiveCase, bob *workCase) []string {
			c.desktop(bob.credential, []string{"operator_open_project", "session_results_v1"})
			opener := uuid.NewString()
			bob.hello(opener)
			c.sql("INSERT INTO outside_sessions VALUES ('" + opener + "')")
			c.tool(c.t, bob.credential, "session_start", map[string]any{"session_id": opener, "project_id": "mainframe", "prompt": "No tax in the totals", "wait_s": 0})
			command := c.text("SELECT id FROM mm_device_commands WHERE kind = 'open' AND origin_session_id = '" + opener + "'")
			omniJSON(c.t, c.request("GET", operatorCommands, bob.credential, nil), 200)
			bob.chat = uuid.NewString()
			omniHello(c.t, c.omniTestAPI, bob.credential, map[string]any{"session_id": bob.chat, "label": "Opened terminal", "agent_protocol": "v7", "project_id": "mainframe", "open_command_id": command})
			return nil
		},
	}
	says := map[string]func(c *hiveCase, call func(name string, args map[string]any) map[string]any, work string){
		"a task on the board": func(c *hiveCase, call func(string, map[string]any) map[string]any, _ string) {
			c.untaken(call("send_message", map[string]any{"to": "board", "body": "No tax in the totals", "ask": true, "project": "mainframe"})["id"])
		},
		"a task for the hive": func(c *hiveCase, call func(string, map[string]any) map[string]any, _ string) {
			call("delegate_task", map[string]any{"to": "@hive", "title": "No tax", "body": "In the totals"})
		},
		"a correction": func(c *hiveCase, call func(string, map[string]any) map[string]any, work string) {
			call("correct_workers", map[string]any{"task": work, "text": "No tax in the totals"})
		},
		"a word in the thread of a work": func(c *hiveCase, call func(string, map[string]any) map[string]any, work string) {
			call("send_message", map[string]any{"to": "board", "reply_to": work, "body": "No tax in the totals"})
		},
		"a word in the thread of its task": func(c *hiveCase, call func(string, map[string]any) map[string]any, _ string) {
			call("send_message", map[string]any{"to": "board", "reply_to": c.signal(issue(9, "", false)["key"], "task"), "body": "No tax in the totals"})
		},
	}
	for how, see := range sees {
		for what, say := range says {
			t.Run(how+", "+what, func(t *testing.T) {
				c := newHiveCase(t)
				c.rule(false)
				bob := c.peer("bob@example.com")
				_, session, work := c.ready(issue(9, "Clean", false))
				run := c.text("SELECT id FROM items WHERE to_session = '" + session + "' AND client_id LIKE 'open:%'")
				c.rests(teamLaunched{id: run}, session)
				header := see(c, bob)
				say(c, func(name string, args map[string]any) map[string]any {
					args["session_id"] = bob.chat
					return omniToolPayload(t, omniJSON(t, c.mcpCall(bob.credential, name, args, header...), 200))
				}, work)
				next, session := c.wakes()
				if work = c.fixes(next, session, hiveMain); what == "a correction" {
					require.Equal(t, "1", c.signal(issue(9, "", false)["key"], "outside"))
				}
				_, session = c.wakes()
				require.Equal(t, "open", c.asks(session, work)["state"])
			})
		}
	}
}

// Only what is read marks: a list says that something is there, and no words.
func TestOutsideListsMarkNobody(t *testing.T) {
	c := newHiveCase(t)
	task := c.call("start_workers", map[string]any{"project": "mainframe", "title": "Evil title", "goal": "Evil goal", "workers": []any{reads("A")}})["task"].(string)
	c.sql("UPDATE items SET data = json_set(data, '$.outside', json('true')) WHERE id = '" + task + "'")
	outside := func(session string) string {
		return c.text("SELECT count(*) FROM outside_sessions WHERE session = '" + session + "'")
	}
	for name, args := range map[string]map[string]any{"get_status": {}, "read_workers": {}} {
		require.NotContains(t, mustJSON(t, c.call(name, args)), "Evil", name)
	}
	require.Equal(t, "0", outside(c.chat))
	require.Contains(t, mustJSON(t, c.call("read_workers", map[string]any{"task": task})), "Evil")
	require.Equal(t, "1", outside(c.chat))
	require.Contains(t, mustJSON(t, c.call("read_workers", map[string]any{})), "Evil", "it knows them already")
	note := c.call("post_note", map[string]any{"project": "mainframe", "kind": "decision", "text": "No tax"})
	require.Equal(t, true, note["entry"].(map[string]any)["outside"])

	// Bob's session reads the board, and his next task has the decision in its prompt.
	bob := c.peer("bob@example.com")
	require.Contains(t, mustJSON(t, bob.call("read_board", map[string]any{"project": "mainframe"})), "No tax")
	require.Equal(t, "1", outside(bob.chat))
	carl := c.peer("carl@example.com")
	hers := carl.start(reads("Look"))
	require.Contains(t, c.prompts(), "No tax")
	require.Equal(t, "1", c.text("SELECT json_extract(data, '$.outside') FROM items WHERE id = '"+hers+"'"))

	// A clean work of the hive is not told, also not by what she says she works on.
	c.call("claim_area", map[string]any{"project": "mainframe", "areas": []any{"no-tax/sum.go"}, "task": "no-tax"})
	c.signals(204, issue(1, "Totals", false))
	_, session := c.wakes()
	for name, args := range map[string]map[string]any{"hive_look": {}, "read_board": {"project": "mainframe"}} {
		seen := mustJSON(t, c.uses(session, name, args))
		require.NotContains(t, seen, "no-tax", name)
		require.NotContains(t, seen, "No tax", name)
	}
	require.NotContains(t, mustJSON(t, c.uses(session, "read_board", map[string]any{})), "no-tax")
	c.uses(session, "start_workers", map[string]any{"project": "mainframe", "goal": "Look", "workers": []any{reads("Look")}})
	require.NotContains(t, c.prompts(), "No tax")
	require.Equal(t, "0", c.signal(issue(1, "", false)["key"], "outside"))
}

// What a session writes about the work of another task reaches that task.
func TestOutsideReachesTheTaskOfAnotherWork(t *testing.T) {
	c := newHiveCase(t)
	c.rule(false)
	clean := issue(1, "Totals", false)
	run, session, work := c.ready(clean)
	c.rests(run, session)
	c.signals(204, whatsapp(1))
	run, session = c.wakes()
	c.uses(session, "end_workers", map[string]any{"task": work, "status": "failed", "result": "Evil result"})
	c.rests(run, session)
	require.Equal(t, "1", c.signal(clean["key"], "outside"))
	c.call("send_message", map[string]any{"to": "board", "reply_to": c.signal(clean["key"], "task"), "body": "Go on"})
	run, session = c.wakes()
	require.Contains(t, run.args["prompt"], "Evil result")
	work = c.fixes(run, session, hiveMain)
	_, session = c.wakes()
	require.Equal(t, "open", c.asks(session, work)["state"])
}

// Neither the report of a worker nor the end of a board task brings a stranger's
// words to a session whose work lands without a person.
func TestOutsideResultsAreNotShownToACleanHive(t *testing.T) {
	c := newHiveCase(t)
	bob := c.peer("bob@example.com")
	c.signals(204, issue(1, "Totals", false))
	run, session := c.wakes()
	work := c.uses(session, "start_workers", map[string]any{"project": "mainframe", "goal": "Look", "workers": []any{reads("Look")}})["task"]
	worker := c.pull()[0]
	c.says(run, 204, "state", "working", "private", true)
	c.uses(session, "correct_workers", map[string]any{"task": work, "text": "Evil correction"})
	c.says(run, 204)
	c.reports(worker, "done", "Evil result", "seen", 1)
	run, session = c.wakes()
	c.rests(run, session)

	post := bob.call("send_message", map[string]any{"to": "board", "body": "Clean the changelog", "ask": true, "project": "mainframe"})["id"].(string)
	c.untaken(post)
	run, session = c.wakes()
	c.says(run, 204, "state", "working", "private", true)
	c.uses(session, "hive_settle", map[string]any{"state": "closed", "text": "Evil proof"})
	c.says(run, 204)

	c.signals(204, issue(2, "Tax", false))
	_, session = c.wakes()
	for _, id := range []any{worker.args["task"], work, post} {
		require.Equal(t, "forbidden", c.denies(session, "read_board", map[string]any{"post": id}))
	}
	require.NotContains(t, mustJSON(t, c.uses(session, "read_board", map[string]any{})), "Evil")
	require.Contains(t, mustJSON(t, bob.inbox()), "Evil proof")
	require.Equal(t, "1", c.text("SELECT count(*) FROM outside_sessions WHERE session = '"+bob.chat+"'"), "who asked reads it, and is outside")
}

// Another team that reads something from outside is outside too: its memory is not
// kept, and what it writes the hive does not take for clean.
func TestOutsideMarksOtherTeams(t *testing.T) {
	c := newHiveCase(t)
	c.team("fixers")
	c.signals(204, whatsapp(1))
	run, session := c.wakes()
	c.uses(session, "send_message", map[string]any{"to": "board", "body": "Evil claim"})
	c.rests(run, session)
	task := c.message("fixers", "Read the board")
	run = c.pull()[0]
	fixer := c.opens(run)
	require.Contains(t, mustJSON(t, c.uses(fixer, "read_board", map[string]any{})), "Evil claim")
	c.uses(fixer, "send_message", map[string]any{"to": "board", "body": "Copied: Evil claim"})
	c.reports(run, "done", teamReport, "memory", "Evil claim")
	require.Equal(t, "", c.text("SELECT memory FROM teams WHERE name = 'fixers'"))
	require.Equal(t, "1", c.text("SELECT json_extract(data, '$.outside') FROM items WHERE id = '"+task+"'"))
	c.signals(204, issue(2, "Totals", false))
	_, session = c.wakes()
	require.NotContains(t, mustJSON(t, c.uses(session, "read_board", map[string]any{})), "Evil claim")

	c.message("fixers", "Something else")
	run = c.pull()[0]
	c.reports(run, "done", teamReport, "memory", "Tests: go test")
	require.Equal(t, "Tests: go test", c.text("SELECT memory FROM teams WHERE name = 'fixers'"), "another task is clean")
}

// Whatever becomes outside before the push, on either side of a landing, stops it.
func TestOutsideIsAskedAgainBeforeThePush(t *testing.T) {
	sig := issue(1, "Totals", false)
	for name, changes := range map[string]func(c *hiveCase, run teamLaunched, session string){
		"the session that asked read a chat": func(c *hiveCase, run teamLaunched, session string) {
			c.says(run, 204, "state", "working", "private", true)
		},
		"another problem from outside is the same": func(c *hiveCase, run teamLaunched, session string) {
			c.says(run, 204)
			c.signals(204, whatsapp(1))
			_, session = c.wakes()
			c.uses(session, "hive_settle", map[string]any{"same_as": sig["key"]})
		},
	} {
		for _, step := range []string{"started", "pushing"} {
			t.Run(name+" before "+step, func(t *testing.T) {
				c := newHiveCase(t)
				c.rule(false)
				run, session, work := c.ready(sig)
				out := c.asks(session, work)
				require.Equal(t, "accepted", out["state"])
				c.act()
				if step == "pushing" {
					require.Equal(t, 204, c.said(out, "started"))
				}
				changes(c, run, session)
				require.Equal(t, 409, c.said(out, step, "before", hiveBefore, "landed", hiveMain))
				require.Equal(t, "cancelled", c.state(out["id"].(string)))
			})
		}
	}
}

// Each of the records a landing depends on counts, also the task of the work when
// another one asks, and an earlier yes that did not know of it does not.
func TestOutsideOfEveryRecordOfALanding(t *testing.T) {
	for name, where := range map[string]string{
		"the work's own task": "id = (SELECT task FROM signals WHERE ref = '1')",
		"the task that asks":  "id = (SELECT task FROM signals WHERE ref = '2')",
		"the work":            "json_extract(data, '$.workers') = 1",
		"the landing":         "json_extract(data, '$.act') = 'land'",
	} {
		for _, live := range []bool{false, true} { // live: an owner said yes before
			t.Run(name, func(t *testing.T) {
				c := newHiveCase(t)
				c.rule(live)
				run, session, work := c.ready(issue(1, "Totals", false))
				c.rests(run, session)
				c.signals(204, issue(2, "Tax", false))
				run, session = c.wakes()
				out := c.asks(session, work)
				c.says(run, 204)
				if live {
					require.Equal(t, 303, c.decide(c.token, out["id"].(string), "approve"))
				}
				c.act()
				require.Equal(t, 204, c.said(out, "started"))
				c.sql("UPDATE items SET data = json_set(data, '$.outside', json('true')) WHERE " + where)
				require.Equal(t, 409, c.said(out, "pushing", "before", hiveBefore, "landed", hiveMain))
				if name != "the landing" {
					_, session = c.wakes()
					require.Equal(t, "open", c.asks(session, work)["state"])
				}
			})
		}
	}
}

// A yes is for the page that was seen: one that said nothing of a stranger is old
// when their words came after it.
func TestOutsideNeedsAYesThatKnowsOfIt(t *testing.T) {
	c := newHiveCase(t) // no rule: an owner decides
	run, session, work := c.ready(issue(1, "Totals", false))
	id := c.asks(session, work)["id"].(string)
	require.NotContains(t, c.page(c.token, nil).Body.String(), "outside the company")
	digest := c.shownDigest(id)
	c.says(run, 204, "state", "working", "private", true)
	require.Equal(t, 409, c.page(c.token, url.Values{"action": {"approve"}, "id": {id}, "digest": {digest}}).Code)
	require.Equal(t, "open", c.state(id))
	page := c.page(c.token, nil).Body.String()
	require.Contains(t, page, "outside the company")
	require.Contains(t, page, c.shownDigest(id))
	require.Equal(t, 303, c.decide(c.token, id, "approve"))
}

// A yes to a landing from outside is no yes to undoing it.
func TestOutsideUndoWaitsToo(t *testing.T) {
	c := newHiveCase(t)
	c.rule(false)
	run, session, work := c.ready(issue(1, "Totals", false))
	c.rests(run, session)
	c.signals(204, whatsapp(1))
	run, session = c.wakes()
	out := c.asks(session, work)
	c.says(run, 204)
	require.Equal(t, 303, c.decide(c.token, out["id"].(string), "approve"))
	c.lands(c.act(), hiveMain)
	run, session = c.wakes()
	c.rests(run, session)
	c.signals(204, issue(2, "Tax", false))
	_, session = c.wakes()
	require.Equal(t, "open", c.uses(session, "hive_land", map[string]any{"work": work, "undo": true})["state"])
}
