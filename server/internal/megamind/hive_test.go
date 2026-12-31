//go:build testing

package megamind_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

const (
	hiveCommit = "2222222222222222222222222222222222222222"
	hiveBefore = "3333333333333333333333333333333333333333"
	hiveMain   = "4444444444444444444444444444444444444444"
	hiveChat   = "chat_00000000000000000000000000000001"
)

// hiveCase is a company whose hive runs on the computer of its owner. It plays
// the mm of that computer.
type hiveCase struct {
	*workCase
	acts []map[string]any // what mm was given to land
}

var hiveFeatures = []string{"teams_v1", "workers_v1", "hive_v1", "operator_open_project"}

func newHiveCase(t *testing.T) *hiveCase {
	c := &hiveCase{workCase: newWorkCase(t)}
	c.desktop(c.credential, hiveFeatures)
	c.on()
	return c
}

func (c *hiveCase) desktop(credential string, features []string) {
	c.t.Helper()
	omniHello(c.t, c.omniTestAPI, credential, map[string]any{"session_id": uuid.NewString(), "harness": "desktop", "label": "The hive's VM", "features": features, "mapped_projects": []any{"mainframe"}})
}

func (c *hiveCase) on() {
	c.t.Helper()
	c.submit(c.t, url.Values{"action": {"hive"}, "device": {c.device}, "model": {teamWorker}, "reviewer": {teamReviewer}})
}

func (c *hiveCase) sql(q string) { c.t.Helper(); c.reviewSQL(q) }

// pull is what mm gets now: runs, and landings into acts.
func (c *hiveCase) pull() (runs []teamLaunched) {
	c.t.Helper()
	for _, v := range omniJSON(c.t, c.request("GET", operatorCommands, c.credential, nil), 200)["items"].([]any) {
		cmd := v.(map[string]any)
		args := cmd["args"].(map[string]any)
		if run, ok := args["team_run"].(map[string]any); ok {
			runs = append(runs, teamLaunched{cmd["task_id"].(string), cmd["id"].(string), run})
		}
		if act, ok := args["team_act"].(map[string]any); ok {
			c.acts = append(c.acts, act)
		}
		require.Equal(c.t, 204, c.request("POST", operatorCommands+"/"+cmd["id"].(string)+"/result", c.credential, map[string]any{"ok": true}).Code)
	}
	return runs
}

// wakes is the one session of the hive that starts now, as it said hello.
func (c *hiveCase) wakes() (teamLaunched, string) {
	c.t.Helper()
	runs := c.pull()
	require.Len(c.t, runs, 1)
	require.Equal(c.t, []any{"hive", "work", true, ""}, []any{runs[0].args["team"], runs[0].args["run"], runs[0].args["hive"], runs[0].args["project"]})
	id := uuid.NewString()
	omniHello(c.t, c.omniTestAPI, c.credential, map[string]any{"session_id": id, "label": "The hive session", "agent_protocol": "v7", "open_command_id": runs[0].command, "project_id": nil})
	return runs[0], id
}

func (c *hiveCase) act() map[string]any {
	c.t.Helper()
	c.pull()
	require.Len(c.t, c.acts, 1)
	act := c.acts[0]
	c.acts = nil
	return act
}

func (c *hiveCase) idle() {
	c.t.Helper()
	require.Empty(c.t, c.pull())
	require.Empty(c.t, c.acts)
}

func issue(n int, title string, outside bool) map[string]any {
	return map[string]any{"key": fmt.Sprintf("github:omni/mainframe:issue:%d", n), "kind": "github_issue", "project": "mainframe", "title": title, "ref": fmt.Sprint(n), "outside": outside}
}

func broken(commit string) map[string]any {
	return map[string]any{"key": "github:omni/mainframe:check:" + commit, "kind": "github_check", "project": "mainframe", "title": "tests", "ref": commit[:7]}
}

func whatsapp(n int) map[string]any {
	return map[string]any{"key": fmt.Sprintf("ref_%032x", n), "kind": "whatsapp", "project": "mainframe", "ref": hiveChat}
}

func (c *hiveCase) signals(code int, list ...map[string]any) {
	c.t.Helper()
	w := c.request("POST", "/api/omni/hive/signals", c.credential, map[string]any{"signals": list})
	require.Equal(c.t, code, w.Code, w.Body.String())
}

func (c *hiveCase) signal(key any, column string) string {
	c.t.Helper()
	return c.text(fmt.Sprintf("SELECT %s FROM signals WHERE key = '%v'", column, key))
}

func (c *hiveCase) uses(session, name string, args map[string]any) map[string]any {
	c.t.Helper()
	args["session_id"] = session
	return c.tool(c.t, c.credential, name, args)
}

func (c *hiveCase) denies(session, name string, args map[string]any) string {
	c.t.Helper()
	args["session_id"] = session
	return c.toolError(c.t, c.credential, name, args)
}

// rule is one an owner accepted.
func (c *hiveCase) rule(live bool) {
	c.sql(fmt.Sprintf("INSERT OR REPLACE INTO land_rules VALUES ('mainframe', 'main', 'go test ./...', 0, %d, '%s', '2025-01-01 00:00:00.000Z')", map[bool]int{true: 1}[live], c.user.Id))
}

// fixes has the hive start a change, which is done and reviewed at commit.
func (c *hiveCase) fixes(run teamLaunched, session, commit string) (work string) {
	c.t.Helper()
	fix := changes("Fix")
	delete(fix, "reviewer") // the hive's own
	work = c.uses(session, "start_workers", map[string]any{"project": "mainframe", "title": "Totals", "goal": "The totals are right", "workers": []any{fix}})["task"].(string)
	c.says(run, 204, "text", "I started a worker")
	c.accepts(commit)
	return work
}

// accepts plays the change worker that starts now, and its review.
func (c *hiveCase) accepts(commit string) {
	c.t.Helper()
	runs := c.pull()
	require.Len(c.t, runs, 1)
	require.Equal(c.t, []any{true, "work"}, []any{runs[0].args["worker"], runs[0].args["run"]})
	require.NotContains(c.t, runs[0].args, "budget_usd")
	require.Equal(c.t, true, runs[0].args["hive"])
	c.reports(runs[0], "done", teamReport, "seen", runs[0].args["seq"], "commit", commit, "branch", "team/x/y")
	runs = c.pull()
	require.Len(c.t, runs, 1)
	require.Equal(c.t, []any{"review", teamReviewer}, []any{runs[0].args["run"], runs[0].args["model"]})
	c.reports(runs[0], "done", "Right.", "seen", runs[0].args["seq"])
}

// said is what mm says about a landing, and the answer.
func (c *hiveCase) said(act map[string]any, state string, more ...any) int {
	c.t.Helper()
	body := map[string]any{"state": state}
	for i := 0; i < len(more); i += 2 {
		body[more[i].(string)] = more[i+1]
	}
	return c.request("POST", "/api/omni/teams/acts/"+act["id"].(string), c.credential, body).Code
}

func (c *hiveCase) lands(act map[string]any, landed string) {
	c.t.Helper()
	before := any(hiveBefore)
	if act["act"] == "revert" { // main is what it takes back
		before = act["landed"]
	}
	require.Equal(c.t, []int{204, 204, 204}, []int{c.said(act, "started"), c.said(act, "pushing", "before", before, "landed", landed), c.said(act, "done", "exit", 0, "output", "ok")})
}

func (c *hiveCase) say(credential string, body map[string]any) int {
	return c.request("POST", "/api/omni/person/hive", credential, body).Code
}

func (c *hiveCase) decide(token, id, action string) int {
	return c.page(token, url.Values{"action": {action}, "id": {id}, "digest": {c.shownDigest(id)}}).Code
}

// shownDigest names what an owner sees of an approval now.
func (c *hiveCase) shownDigest(id string) string {
	c.t.Helper()
	for _, v := range omniJSON(c.t, c.request("GET", "/api/omni/person/work", c.credential, nil), 200)["approvals"].([]any) {
		if a := v.(map[string]any); a["id"] == id {
			return a["digest"].(string)
		}
	}
	return c.text("SELECT json_extract(data, '$.digest') FROM items WHERE id = '" + id + "'")
}

func (c *hiveCase) owner(email string) (token, credential string) {
	u, token, credential := omniChatPartner(c.t, c.omniTestAPI, email, strings.Split(email, "@")[0], "Laptop of "+email)
	setMember(c.t, c.omniTestAPI, u, "owner", true)
	return token, credential
}

// ready is a hive with a reviewed fix for a clean signal, woken again.
func (c *hiveCase) ready(sig map[string]any) (run teamLaunched, session, work string) {
	c.t.Helper()
	c.signals(204, sig)
	run, session = c.wakes()
	work = c.fixes(run, session, hiveCommit)
	run, session = c.wakes()
	return run, session, work
}

// From a failed check to main without a person, and the proof that it is gone.
func TestHiveWorks(t *testing.T) {
	c := newHiveCase(t)
	c.rule(false)
	sig := broken(hiveBefore)
	c.signals(204, sig)
	run, session := c.wakes()
	require.Contains(t, run.args["prompt"], "A failed check on GitHub")
	require.NotContains(t, run.args, "budget_usd")
	require.Equal(t, "working", c.signal(sig["key"], "state"))
	work := c.fixes(run, session, hiveCommit)
	require.Equal(t, "1", c.signal(sig["key"], "tries"))

	run, session = c.wakes() // the workers ended: not an ordinary session of the person
	require.Contains(t, run.args["prompt"], "the discount")
	require.Equal(t, "0", c.text("SELECT count(*) FROM items WHERE client_id LIKE 'open:%' AND json_extract(data, '$.run') IS NULL"))
	out := c.uses(session, "hive_land", map[string]any{"work": work, "why": "Reviewed"})
	require.Equal(t, []any{"accepted", "land", hiveCommit, "main"}, []any{out["state"], out["act"], out["commit"], out["branch"]})
	again := c.uses(session, "hive_land", map[string]any{"work": work})
	require.Equal(t, out["id"], again["id"], "asked twice: one landing")
	c.says(run, 204)
	act := c.act()
	raw, _ := json.Marshal([]string{"omni", "mainframe", c.device, hiveCommit, "go test ./...", "land", "main", "false", "0", "", "", "false"})
	sum := sha256.Sum256(raw)
	require.Equal(t, hex.EncodeToString(sum[:]), act["digest"], "mm makes the same digest")
	require.Equal(t, "landing", c.signal(sig["key"], "state"))
	c.sweep(time.Now())
	c.idle()
	c.lands(act, hiveMain)
	require.Equal(t, "checking", c.signal(sig["key"], "state"))

	run, session = c.wakes()
	require.Contains(t, run.args["prompt"], "It is on main now, as commit "+hiveMain)
	require.Equal(t, "conflict", c.denies(session, "hive_land", map[string]any{"work": work}), "it is there")
	require.Equal(t, "invalid_request", c.denies(session, "hive_settle", map[string]any{"state": "closed"}), "no proof")
	c.uses(session, "end_workers", map[string]any{"task": work, "status": "done", "result": "Fixed"})
	c.uses(session, "hive_settle", map[string]any{"state": "closed", "text": "The check passes at the new commit"})
	c.reports(run, "done", teamReport, "memory", "Totals live in sum.go")
	require.Equal(t, []string{"closed", "done"}, []string{c.signal(sig["key"], "state"), c.state(c.signal(sig["key"], "task"))})
	require.Equal(t, "Totals live in sum.go", c.text("SELECT memory FROM teams WHERE name = 'hive'"))
	c.signals(204, sig)
	c.sweep(time.Now())
	c.idle() // the same key is never taken twice
}

func TestHiveIsTurnedOnInABrowser(t *testing.T) {
	c := &hiveCase{workCase: newWorkCase(t)}
	form := url.Values{"action": {"hive"}, "device": {c.device}, "model": {teamWorker}, "reviewer": {teamReviewer}}
	require.NotContains(t, c.page(c.token, nil).Body.String(), `value="hive"`)
	require.Equal(t, 400, c.page(c.token, form).Code, "its mm cannot run the hive")
	c.desktop(c.credential, hiveFeatures)
	require.Contains(t, c.page(c.token, nil).Body.String(), `value="hive"`)
	require.Equal(t, 401, c.page(c.credential, form).Code, "a computer's credential")
	_, bob, bobs := omniChatPartner(t, c.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	require.Equal(t, 403, c.page(bob, form).Code, "no owner")
	same := url.Values{"action": {"hive"}, "device": {c.device}, "model": {teamWorker}, "reviewer": {teamWorker}}
	require.Equal(t, 400, c.page(c.token, same).Code)
	ana, _ := c.owner("ana@example.com")
	require.Equal(t, 400, c.page(ana, form).Code, "somebody else's computer")
	for _, name := range []string{"hive"} {
		lead := c.lead()
		lead.Set("name", name)
		require.Equal(t, 400, c.page(c.token, lead).Code, "the name is reserved")
	}
	require.Equal(t, 303, c.page(c.token, form).Code)
	body := c.page(c.token, nil).Body.String()
	require.Contains(t, body, "Stop the hive")
	require.NotContains(t, body, "Edit @hive")
	teams := omniJSON(t, c.request("GET", "/api/omni/teams", c.credential, nil), 200)["items"].([]any)
	require.Equal(t, []any{"hive", c.device, true}, []any{teams[0].(map[string]any)["kind"], teams[0].(map[string]any)["device"], teams[0].(map[string]any)["enabled"]})
	require.Equal(t, 200, c.say(bobs, map[string]any{"stop": true}), "any member stops it")
	require.Equal(t, "0", c.text("SELECT enabled FROM teams WHERE name = 'hive'"))
}

func TestHiveSignalsAreRefused(t *testing.T) {
	c := newHiveCase(t)
	c.secret()
	_, _, bobs := omniChatPartner(t, c.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	require.Equal(t, 403, c.request("POST", "/api/omni/hive/signals", bobs, map[string]any{"signals": []any{issue(1, "A", false)}}).Code)
	require.Equal(t, 401, c.request("POST", "/api/omni/hive/signals", c.token, map[string]any{"signals": []any{issue(1, "A", false)}}).Code)
	with := func(sig map[string]any, k string, v any) map[string]any { sig[k] = v; return sig }
	for name, sig := range map[string]map[string]any{
		"words of a chat":      with(whatsapp(1), "title", "Ana says hi"),
		"a chat by its name":   with(whatsapp(1), "ref", "+55 11 99999"),
		"a readable key":       with(whatsapp(1), "key", "whatsapp:ana"),
		"a kind of ours":       with(issue(1, "A", false), "kind", "board"),
		"a long title":         issue(1, strings.Repeat("a", 201), false),
		"an unknown project":   with(issue(1, "A", false), "project", "nothing"),
		"a private project":    with(issue(1, "A", false), "project", "secret"),
		"a check of no commit": with(broken(hiveBefore), "key", "github:omni/mainframe:check:main"),
	} {
		w := c.request("POST", "/api/omni/hive/signals", c.credential, map[string]any{"signals": []any{issue(9, "Fine", false), sig}})
		require.GreaterOrEqual(t, w.Code, 400, name)
		require.Contains(t, w.Body.String(), "signals[1].", name)
	}
	many := []any{}
	for i := range 101 {
		many = append(many, issue(i, "A", false))
	}
	require.Equal(t, 400, c.request("POST", "/api/omni/hive/signals", c.credential, map[string]any{"signals": many}).Code)
	require.Equal(t, "0", c.text("SELECT count(*) FROM signals"), "all or nothing")
	c.signals(204, with(whatsapp(1), "outside", false))
	require.Equal(t, "1", c.signal(whatsapp(1)["key"], "outside"), "whatever mm says")
}

// What the hive may call, and that nobody else has its tools.
func TestHiveTools(t *testing.T) {
	c := newHiveCase(t)
	c.signals(204, issue(1, "Totals are wrong", false))
	run, session := c.wakes()
	for name, args := range map[string]map[string]any{
		"delegate_task":    {"to": "@bob", "title": "Do", "body": "this"},
		"start_session":    {"project": "mainframe", "prompt": "Do"},
		"steer_session":    {"session": c.chat, "input": "Do"},
		"post_note":        {"kind": "decision", "text": "So it is"},
		"search_workspace": {"query": "totals"},
		"reply_request":    {"id": run.id, "status": "done", "result": "x"},
	} {
		require.Equal(t, "forbidden", c.denies(session, name, args), name)
	}
	require.Equal(t, "forbidden", c.denies(session, "send_message", map[string]any{"to": "#omni", "body": "Hi"}))
	require.Equal(t, "forbidden", c.denies(session, "send_message", map[string]any{"to": "board", "body": "Do", "ask": true}))
	c.call("correct_workers", map[string]any{"project": "mainframe", "freeze": true, "text": "Closing"})
	for _, on := range []bool{true, false} {
		require.Equal(t, "forbidden", c.denies(session, "correct_workers", map[string]any{"project": "mainframe", "freeze": on, "text": "Go"}))
	}
	mine := c.start(reads("Mine"))
	require.Equal(t, "not_found", c.denies(session, "read_workers", map[string]any{"task": mine}), "a person's task")
	require.Equal(t, "not_found", c.denies(session, "end_workers", map[string]any{"task": mine, "status": "cancelled"}))
	look := map[string]map[string]any{"hive_look": {}, "hive_settle": {"state": "dropped", "text": "x"}, "hive_steer": {"session": c.chat, "text": "x"},
		"hive_land": {"work": mine}, "hive_check": {"project": "mainframe", "command": "true", "why": "x"}}
	for name, args := range look {
		require.Equal(t, "forbidden", c.refuses(name, args), "a person's session: "+name)
	}
	work := c.uses(session, "start_workers", map[string]any{"project": "mainframe", "goal": "Look", "budget_usd": 1, "workers": []any{reads("A")}})
	require.Equal(t, true, work["no_budget"])
	require.NotContains(t, work, "budget_usd")
	require.Equal(t, "forbidden", c.refuses("start_workers", map[string]any{"task": work["task"], "workers": []any{reads("B")}}), "a work of the hive")
	for _, r := range c.pull() {
		if r.args["worker"] == true {
			worker := c.opens(r)
			for name, args := range look {
				require.Equal(t, "forbidden", c.denies(worker, name, args), "a worker: "+name)
			}
		}
	}
	c.says(run, 204)
	require.Equal(t, "forbidden", c.denies(session, "hive_look", map[string]any{}), "its run is over")
	listed := omniJSON(t, c.request("POST", "/api/omni/mcp", c.credential, omniRPCBody("tools/list", nil)), 200)
	require.NotContains(t, mustJSON(t, listed), "hive_")
}

// A private project of the person whose computer it uses is not there for the hive.
func TestHiveSeesNoPrivateProject(t *testing.T) {
	c := newHiveCase(t)
	c.secret()
	mine := uuid.NewString()
	omniHello(t, c.omniTestAPI, c.credential, map[string]any{"session_id": mine, "label": "Secret terminal", "agent_protocol": "v7", "project_id": "secret"})
	c.signals(204, issue(1, "Totals", false))
	_, session := c.wakes()
	require.Equal(t, "not_found", c.denies(session, "start_workers", map[string]any{"project": "secret", "goal": "Look", "workers": []any{reads("A")}}))
	require.Equal(t, "not_found", c.denies(session, "hive_steer", map[string]any{"session": mine, "text": "Hi"}))
	require.Equal(t, "not_found", c.denies(session, "hive_check", map[string]any{"project": "secret", "command": "true", "why": "x"}))
	seen := mustJSON(t, c.uses(session, "hive_look", map[string]any{}))
	require.Contains(t, seen, c.chat)
	require.NotContains(t, seen, "ecret")
}

// secret is a project that only the owner of the hive's computer sees.
func (c *hiveCase) secret() {
	c.t.Helper()
	require.NoError(c.t, megamind.EnsurePrivateRoomForTest(c.app, "secret", c.user.Email()))
}
