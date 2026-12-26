package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

const hubTask = "taskfixture0001"

// companyCase has a session a company's server opened with a task. Its opener
// is nowhere on this computer.
type companyCase struct {
	*harness
	t      *testing.T
	desk   *fakeDesk
	clock  *lineageClock
	runner *runner
	child  string
	web    string
}

func newCompanyCase(t *testing.T) *companyCase {
	h, desk, clock := lineageHarness(t)
	h.site.Members[accA] = []string{"lumen"}
	h.login()
	web, err := h.e.MapProject(accA, "lumen", "web", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lease, err := h.e.OpenHubProxy(context.Background(), accA, "lumen")
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	return &companyCase{harness: h, t: t, desk: desk, clock: clock, child: mcp.NewUUID(), web: web,
		runner: &runner{account: accA, slug: "lumen", bearer: lease.bearer, company: lease.Company, seen: map[string]time.Time{}}}
}

// open runs the server's open command; task is "" for an older server.
func (c *companyCase) open(task string, owner *remote.OwnerInput) remote.Result {
	c.t.Helper()
	args, _ := json.Marshal(map[string]any{"harness": "pi", "project_id": "web", "prompt": "do it"})
	cmd := remote.Command{ID: "commandfixture1", Kind: "open", Args: args, Task: task, OwnerInput: owner}
	deadline := c.clock.Now().Add(10 * time.Minute)
	result := c.e.runners.execute(context.Background(), c.runner, cmd, deadline)
	if !result.OK && task != "" {
		c.e.dropTask(task)
	}
	return result
}

func (c *companyCase) start() {
	c.t.Helper()
	if r := c.open(hubTask, nil); !r.OK {
		c.t.Fatalf("open: %+v", r)
	}
	openPi(c.t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Command: "commandfixture1", Results: true})
}

func (c *companyCase) report(outcome, text string) {
	c.t.Helper()
	if err := c.e.ReportResult(context.Background(), c.child, SessionResult{Outcome: outcome, Text: text}); err != nil {
		c.t.Fatal(err)
	}
}

func (c *companyCase) sweep() {
	c.e.sweepResults()
	c.e.sendTaskResults(context.Background())
}

// restart drops what is only in memory.
func (c *companyCase) restart() {
	c.e.sessions.mu.Lock()
	c.e.sessions.started = nil
	c.e.sessions.mu.Unlock()
	c.e.loadStartedTasks()
}

func (c *companyCase) task() *startedTask {
	c.e.sessions.mu.Lock()
	defer c.e.sessions.mu.Unlock()
	if t := c.e.sessions.started[hubTask]; t != nil {
		copied := *t
		return &copied
	}
	return nil
}

// said is every reply_request the server got, as "status ended_by text".
func (c *companyCase) said(want ...string) {
	c.t.Helper()
	got, seq := []string{}, 0.0
	c.site.Lock(func() {
		for _, d := range c.site.Devices {
			for _, args := range d.Calls["reply_request"] {
				meta := args["_meta"].(map[string]any)
				if args["id"] != hubTask || meta["megamind/session_id"] != c.child {
					c.t.Errorf("not from the child about its task: %v", args)
				}
				end := meta["megamind/task"].(map[string]any)
				if n := end["seq"].(float64); n < seq {
					c.t.Errorf("seq %v after %v", n, seq)
				} else {
					seq = n
				}
				line := strings.TrimSpace(fmt.Sprintf("%v %v %v", args["status"], or(end["ended_by"]), or(args["result"])))
				for _, k := range []string{"interrupted", "excerpt", "stopped"} {
					if end[k] == true {
						line += " " + k
					}
				}
				got = append(got, line)
			}
			delete(d.Calls, "reply_request")
		}
	})
	if !slices.Equal(got, want) {
		c.t.Fatalf("the server heard %q, want %q", got, want)
	}
}

func or(v any) any {
	if v == nil {
		return "-"
	}
	return v
}

// The opener is told through the server, never through this computer's inbox,
// and each change once.
func TestCompanyTaskIsAnsweredThere(t *testing.T) {
	c := newCompanyCase(t)
	c.start()
	page, err := c.e.LocalInbox(context.Background(), c.child, "", 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != hubTask || !strings.Contains(page.Items[0].Label, "finish with reply_request") {
		t.Fatalf("the child got %+v, %v", page, err)
	}
	c.sweep()
	c.said()
	c.report("ended", "Which database?")
	c.report("ended", "Which database?") // the client sends it again
	c.sweep()
	c.sweep()
	c.said("in_progress turn_ended Which database?")
	beat(t, c.harness, c.child, true)
	c.sweep()
	c.said("in_progress - Which database?")
	beat(t, c.harness, c.child, false)
	c.report("interrupted", "half")
	c.report("error", "model error") // before mm sent the first
	c.sweep()
	c.said("in_progress error model error")
	if err := c.e.ReportResult(context.Background(), c.child, SessionResult{Outcome: "done", Task: hubTask, Text: "PR 12"}); err != nil {
		t.Fatal(err)
	}
	c.sweep()
	c.report("ended", "I reported.")
	c.sweep()
	c.said("done reported PR 12")
}

// The child reported to the server itself: mm's word about its turn is refused,
// and mm has nothing more to say.
func TestCompanyTaskReportedByTheChild(t *testing.T) {
	c := newCompanyCase(t)
	c.start()
	c.site.Lock(func() { c.site.ReplyRefusal = "conflict" })
	c.report("ended", "I reported.")
	c.sweep()
	if c.task() != nil {
		t.Fatal("still tracked")
	}
	if err := c.e.CloseSession(context.Background(), c.child); err != nil {
		t.Fatal(err)
	}
	c.clock.add(taskGoneGrace)
	c.sweep()
	c.said("in_progress turn_ended I reported.")
}

// The server is away and mm restarts: the answer waits, and goes once.
func TestCompanyTaskRetries(t *testing.T) {
	c := newCompanyCase(t)
	c.start()
	c.site.Lock(func() { c.site.Down = 503 })
	c.report("ended", "first")
	for range 5 {
		c.sweep()
	}
	if got := c.task(); got.tries != 1 || !got.Unsent {
		t.Fatalf("asked at every sweep: %+v", got)
	}
	c.restart()
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Results: true}) // its client registers again
	c.sweep()
	c.site.Lock(func() { c.site.Down = 0 })
	c.sweep()
	c.said()
	c.clock.add(time.Minute)
	c.sweep()
	c.restart()
	c.sweep()
	c.said("in_progress turn_ended first")
	if err := c.e.CloseSession(context.Background(), c.child); err != nil {
		t.Fatal(err)
	}
	c.clock.add(taskRestartGrace)
	c.sweep()
	c.restart()
	c.sweep()
	c.said("failed closed first")
}

func TestCompanyTaskGone(t *testing.T) {
	c := newCompanyCase(t)
	c.start()
	ctx := context.Background()
	// A reload is not an end.
	if err := c.e.CloseSession(ctx, c.child); err != nil {
		t.Fatal(err)
	}
	c.sweep()
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Results: true})
	c.clock.add(time.Hour)
	c.sweep()
	c.said()
	c.e.sessions.mu.Lock()
	s := c.e.sessions.all[c.child]
	s.gone = endedCrashed
	c.e.sessions.mu.Unlock()
	c.e.removeSession(ctx, s)
	c.clock.add(taskGoneGrace)
	c.sweep()
	c.said("failed crashed -")
	// It comes back and reports after all.
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Results: true})
	c.report("ended", "a turn")
	c.sweep()
	c.said()
	if err := c.e.ReportResult(ctx, c.child, SessionResult{Outcome: "done", Task: hubTask, Text: "after all"}); err != nil {
		t.Fatal(err)
	}
	c.sweep()
	c.said("done reported after all")
}

// An opener on this computer that stops the child is not told by the server.
func TestCompanyTaskStoppedByItsOpener(t *testing.T) {
	c := newCompanyCase(t)
	opener := mcp.NewUUID()
	openPi(t, c.harness, SessionOpen{ID: opener, Cwd: c.web})
	if r := c.open(hubTask, nil); !r.OK {
		t.Fatalf("open: %+v", r)
	}
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Command: "commandfixture1", Origin: opener, Results: true})
	c.e.sessions.mu.Lock()
	c.e.sessions.all[c.child].terminal = "tc1"
	c.e.sessions.mu.Unlock()
	if list, err := c.e.SessionTasks(context.Background(), opener); err != nil || len(list) != 0 {
		t.Fatalf("the company's task is also a local one: %+v %v", list, err)
	}
	if _, err := c.e.CloseLocalSession(context.Background(), c.child, opener); err != nil {
		t.Fatal(err)
	}
	c.sweep()
	c.said("failed closed - stopped")
	if page, err := c.e.LocalInbox(context.Background(), opener, "", 0); err != nil || len(page.Items) != 0 {
		t.Fatalf("told on this computer too: %+v %v", page.Items, err)
	}
}

func TestCompanyTaskRefusals(t *testing.T) {
	c := newCompanyCase(t)
	c.start()
	refuse := func(code string) { c.site.Lock(func() { c.site.ReplyRefusal = code }) }
	// The hello that binds the child is late.
	refuse("not_found")
	c.report("ended", "early")
	c.sweep()
	refuse("")
	c.clock.add(time.Minute)
	c.sweep()
	c.said("in_progress turn_ended early", "in_progress turn_ended early")
	// The server finds a credential mm does not know.
	refuse("secret_detected")
	c.report("ended", "a new kind of key")
	c.sweep()
	refuse("")
	c.sweep()
	c.said("in_progress turn_ended a new kind of key", "in_progress turn_ended "+resultWithheld)
	// A hello that never came: mm gives up once none can.
	refuse("not_found")
	c.clock.add(3 * taskStartLimit)
	c.report("ended", "nobody")
	c.sweep()
	if c.task() != nil {
		t.Fatal("asks for ever")
	}
}

// What was changed while the server answered goes next.
func TestCompanyTaskChangesInFlight(t *testing.T) {
	c := newCompanyCase(t)
	c.start()
	c.report("ended", "old")
	sent := *c.task()
	c.report("ended", "new")
	c.e.taskResultSent(sent, nil)
	if got := c.task(); !got.Unsent || got.Text != "new" {
		t.Fatalf("lost: %+v", got)
	}
	c.e.taskResultSent(sent, &remote.ToolError{Code: "conflict"})
	c.sweep()
	c.said("in_progress turn_ended new")
}

// The server answers for a session that never opened; mm only forgets it.
func TestCompanyTaskNeverStarted(t *testing.T) {
	c := newCompanyCase(t)
	c.e.opt.Desk, c.e.opt.Launcher = nil, nil
	if r := c.open(hubTask, nil); r.OK || c.task() != nil {
		t.Fatalf("result %+v, task %+v", r, c.task())
	}
	c.e.opt.Desk = c.desk
	if r := c.open(hubTask, nil); !r.OK || c.task() == nil {
		t.Fatalf("result %+v", r)
	}
	c.clock.add(taskStartLimit + time.Second)
	c.sweep()
	if c.task() != nil {
		t.Fatal("still tracked")
	}
	c.said()
}

// An older server names no task: nothing changes.
func TestCompanyTaskOlderServer(t *testing.T) {
	c := newCompanyCase(t)
	for _, id := range []string{"", "NOT A TASK"} {
		if r := c.open(id, nil); !r.OK {
			t.Fatalf("open: %+v", r)
		}
	}
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Command: "commandfixture1", Results: true})
	page, err := c.e.LocalInbox(context.Background(), c.child, "", 0)
	if err != nil || len(page.Items) != 1 || !strings.HasPrefix(page.Items[0].Label, "[megamind] task from the lumen hub · id ") {
		t.Fatalf("%+v %v", page.Items, err)
	}
	c.report("ended", "bye")
	c.sweep()
	c.said()
}

// What the owner opens through their own agent is one message of theirs, with
// the id its answer goes back with, in a Desk and headless.
func TestCompanyTaskOwnerWords(t *testing.T) {
	want := "[megamind] message from ana [person] · company lumen · project web · your last message goes back to them; finish with reply_request (done or failed, with the result) · id " + hubTask
	owner := &remote.OwnerInput{Account: accA, Name: "ana"}
	c := newCompanyCase(t)
	if r := c.open(hubTask, owner); !r.OK {
		t.Fatalf("open: %+v", r)
	}
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Command: "commandfixture1", Results: true})
	page, err := c.e.LocalInbox(context.Background(), c.child, "", 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].Label != want || page.Items[0].Body != "do it" {
		t.Fatalf("the child got %+v, %v", page.Items, err)
	}
	h := newCompanyCase(t)
	h.e.opt.Desk = nil
	if r := h.open(hubTask, owner); !r.OK {
		t.Fatalf("open: %+v", r)
	}
	if l := h.launch.all(); len(l) != 1 || l[0].Input != want+"\n\ndo it" {
		t.Fatalf("launches %+v", l)
	}
}

// Over the wire: the computer says it reports, and the id comes beside args.
func TestCompanyTaskOverTheWire(t *testing.T) {
	c := newCompanyCase(t)
	c.e.opt.Now = time.Now
	runDaemon(t, c.harness)
	eventually(t, "SSE connected", func() bool { return c.e.Status().Streams["lumen"] == "sse" })
	eventually(t, "the feature", func() (ok bool) {
		c.site.Lock(func() {
			for _, d := range c.site.Devices {
				for _, hello := range d.Hellos {
					list, _ := hello["features"].([]any)
					ok = ok || slices.Contains(list, any(SessionResultsFeature))
				}
			}
		})
		return
	})
	cmd, err := c.site.QueueTask(accA, "lumen", map[string]any{"harness": "pi", "project_id": "web", "prompt": "do it"}, hubTask)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the launch", func() bool { return commandResult(c.site, cmd) != nil })
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Command: cmd.ID, Results: true})
	c.report("ended", "from the sweep")
	eventually(t, "the result", func() (ok bool) {
		c.site.Lock(func() {
			for _, d := range c.site.Devices {
				ok = ok || len(d.Calls["reply_request"]) > 0
			}
		})
		return
	})
	c.said("in_progress turn_ended from the sweep")
}

// A new credential of the company ends its registrations, not its sessions: the
// child still runs, and its client registers again at its next heartbeat (30 s).
func TestCompanyTaskOutlivesACredential(t *testing.T) {
	c := newCompanyCase(t)
	c.start()
	if err := c.e.Rotate(context.Background(), "lumen"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.findSession(context.Background(), c.child); err == nil {
		t.Fatal("still registered: this test proves nothing")
	}
	c.clock.add(35 * time.Second)
	c.sweep()
	openPi(t, c.harness, SessionOpen{ID: c.child, Cwd: c.web, Results: true})
	c.report("ended", "Which database?")
	c.sweep()
	c.said("in_progress turn_ended Which database?")
	// One that does not come back is gone.
	if err := c.e.Rotate(context.Background(), "lumen"); err != nil {
		t.Fatal(err)
	}
	c.clock.add(taskRestartGrace)
	c.sweep()
	c.said("failed closed Which database?")
}
