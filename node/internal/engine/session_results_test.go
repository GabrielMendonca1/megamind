package engine

import (
	"context"
	"errors"
	"megamind/node/internal/mcp"
	"os"
	"strings"
	"testing"
	"time"
)

type resultCase struct {
	*harness
	t           *testing.T
	desk        *fakeDesk
	clock       *lineageClock
	from, child string
	task        string
}

func openPi(t *testing.T, h *harness, in SessionOpen) {
	t.Helper()
	in.Harness, in.PID = "pi", os.Getpid()
	if in.Cwd == "" {
		in.Cwd = t.TempDir()
	}
	if _, err := h.e.OpenSession(context.Background(), in); err != nil {
		t.Fatal(err)
	}
}

// newResultCase opens a session that starts a child with a task.
func newResultCase(t *testing.T, results bool) *resultCase {
	h, desk, clock := lineageHarness(t)
	c := &resultCase{harness: h, t: t, desk: desk, clock: clock, from: mcp.NewUUID(), child: mcp.NewUUID()}
	openPi(t, h, SessionOpen{ID: c.from})
	command := c.start()
	openPi(t, h, SessionOpen{ID: c.child, Command: command, Origin: c.from, Results: results})
	return c
}

func (c *resultCase) start() string {
	c.t.Helper()
	zero := 0
	out, err := c.e.StartLocalSession(context.Background(), LocalStart{From: c.from, Cwd: c.t.TempDir(), Prompt: "do it", WaitS: &zero})
	if err != nil || out.Task == "" {
		c.t.Fatalf("start %+v: %v", out, err)
	}
	c.task = out.Task
	return out.CommandID
}

func (c *resultCase) report(outcome, task, text string) error {
	return c.e.ReportResult(context.Background(), c.child, SessionResult{Outcome: outcome, Task: task, Text: text})
}

// answers reads and acknowledges what reached the opener.
func (c *resultCase) answers() []LocalInboxItem {
	c.t.Helper()
	page, err := c.e.LocalInbox(context.Background(), c.from, "", 0)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := c.e.AckLocal(context.Background(), c.from, page.Cursor); err != nil {
		c.t.Fatal(err)
	}
	return page.Items
}

func (c *resultCase) one(state, endedBy, body string) LocalInboxItem {
	c.t.Helper()
	items := c.answers()
	if len(items) != 1 || items[0].Result == nil {
		c.t.Fatalf("answers %+v", items)
	}
	it := items[0]
	if it.ReplyTo != c.task || it.Result.State != state || it.Result.EndedBy != endedBy || !strings.Contains(it.Body, body) {
		c.t.Fatalf("answer %+v result %+v", it, it.Result)
	}
	return it
}

func (c *resultCase) none() {
	c.t.Helper()
	if items := c.answers(); len(items) != 0 {
		c.t.Fatalf("unexpected answers %+v", items)
	}
}

func (c *resultCase) view() TaskView {
	c.t.Helper()
	list, err := c.e.SessionTasks(context.Background(), c.from)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, v := range list {
		if v.ID == c.task {
			return v
		}
	}
	c.t.Fatalf("no task %s in %+v", c.task, list)
	return TaskView{}
}

// The task reaches the child with the id it reports with.
func TestResultReported(t *testing.T) {
	c := newResultCase(t, true)
	page, err := c.e.LocalInbox(context.Background(), c.child, "", 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != c.task || !strings.Contains(page.Items[0].Label, "reply_request") {
		t.Fatalf("child inbox %+v: %v", page, err)
	}
	if err := c.report("done", c.task, "PR 12 is open"); err != nil {
		t.Fatal(err)
	}
	if it := c.one("done", "reported", "PR 12"); !strings.Contains(it.Label, "is done") {
		t.Fatal(it.Label)
	}
	// The turn that reported also ends: nothing more, and one final state.
	if err := c.report("ended", "", "I reported."); err != nil {
		t.Fatal(err)
	}
	if err := c.report("done", c.task, "PR 12 is open"); err != nil {
		t.Fatal(err)
	}
	if err := c.report("failed", c.task, "no"); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("second end: %v", err)
	}
	c.none()
}

// A turn that ends is not a success: the task stays open, and a later report
// still ends it.
func TestResultTurnEnded(t *testing.T) {
	c := newResultCase(t, true)
	if err := c.report("ended", "", "Which database?"); err != nil {
		t.Fatal(err)
	}
	if it := c.one("in_progress", "turn_ended", "Which database?"); !strings.Contains(it.Label, "not a confirmed result") {
		t.Fatal(it.Label)
	}
	if _, err := c.e.SendLocal(context.Background(), LocalSend{From: c.from, To: c.child, Body: "Postgres"}); err != nil {
		t.Fatal(err)
	}
	if v := c.view(); v.EndedBy != "" {
		t.Fatalf("still ended after an answer: %+v", v)
	}
	if err := c.report("done", c.task, "Done with Postgres"); err != nil {
		t.Fatal(err)
	}
	c.one("done", "reported", "Postgres")
}

// Only the newest unread last message waits for the opener.
func TestResultReplacesUnread(t *testing.T) {
	c := newResultCase(t, true)
	for _, text := range []string{"first", "second"} {
		beat(t, c.harness, c.child, true)
		beat(t, c.harness, c.child, false)
		if err := c.report("ended", "", text); err != nil {
			t.Fatal(err)
		}
	}
	c.one("in_progress", "turn_ended", "second")
}

func TestResultErrorAndInterrupt(t *testing.T) {
	c := newResultCase(t, true)
	if err := c.report("interrupted", "", "half"); err != nil {
		t.Fatal(err)
	}
	if it := c.one("in_progress", "turn_ended", "half"); !strings.Contains(it.Label, "a person interrupted it") {
		t.Fatal(it.Label)
	}
	if err := c.report("error", "", "model error"); err != nil {
		t.Fatal(err)
	}
	if it := c.one("in_progress", "error", "model error"); !strings.Contains(it.Label, "still open") {
		t.Fatal(it.Label)
	}
	// Tried again: the report replaces the error.
	beat(t, c.harness, c.child, true)
	if v := c.view(); v.EndedBy != "" {
		t.Fatalf("still ended while it works: %+v", v)
	}
	if err := c.report("done", c.task, "second try worked"); err != nil {
		t.Fatal(err)
	}
	c.one("done", "reported", "second try worked")
}

// A child that was gone (the Mac slept) comes back and reports: the opener
// gets it. One the opener stopped cannot.
func TestResultLateReport(t *testing.T) {
	c := newResultCase(t, true)
	if err := c.e.CloseSession(context.Background(), c.child); err != nil {
		t.Fatal(err)
	}
	c.clock.add(taskGoneGrace)
	c.e.sweepResults()
	c.one("failed", "closed", "")
	openPi(t, c.harness, SessionOpen{ID: c.child, Results: true})
	if err := c.report("ended", "", "just a turn"); err != nil {
		t.Fatal(err)
	}
	c.none()
	if err := c.report("done", c.task, "finished after all"); err != nil {
		t.Fatal(err)
	}
	c.one("done", "reported", "finished after all")
	if err := c.report("failed", c.task, "no"); !errors.Is(err, ErrTaskEnded) {
		t.Fatalf("second report: %v", err)
	}
}

// Finished tasks never stop a session from starting another.
func TestResultFinishedTasksMakeRoom(t *testing.T) {
	c := newResultCase(t, true)
	if err := c.report("done", c.task, "ok"); err != nil {
		t.Fatal(err)
	}
	c.answers()
	c.e.sessions.mu.Lock()
	origin := c.e.sessions.all[c.from]
	c.e.sessions.mu.Unlock()
	for range maxLocalSessions - 1 {
		if _, err := c.e.trackTask("x", accA, origin); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.e.trackTask("x", accA, origin); err != nil {
		t.Fatalf("a finished task took the last place: %v", err)
	}
	if _, err := c.e.trackTask("x", accA, origin); !errors.Is(err, ErrSessionCapacity) {
		t.Fatalf("no limit on open tasks: %v", err)
	}
}

// A closed child fails its task after the grace period; a reload does not.
func TestResultClosedAndReloaded(t *testing.T) {
	c := newResultCase(t, true)
	ctx := context.Background()
	if err := c.e.CloseSession(ctx, c.child); err != nil {
		t.Fatal(err)
	}
	c.clock.add(5 * time.Second)
	c.e.sweepResults()
	openPi(t, c.harness, SessionOpen{ID: c.child, Results: true})
	c.clock.add(time.Hour)
	c.e.sweepResults()
	c.none()
	if err := c.e.CloseSession(ctx, c.child); err != nil {
		t.Fatal(err)
	}
	c.clock.add(taskGoneGrace)
	c.e.sweepResults()
	c.one("failed", "closed", "")
	c.e.sweepResults()
	c.none()
}

// The opener that already has the last message is not woken by the close.
func TestResultClosedAfterLastMessage(t *testing.T) {
	c := newResultCase(t, true)
	if err := c.report("ended", "", "All good."); err != nil {
		t.Fatal(err)
	}
	c.one("in_progress", "turn_ended", "All good.")
	if err := c.e.CloseSession(context.Background(), c.child); err != nil {
		t.Fatal(err)
	}
	c.clock.add(taskGoneGrace)
	c.e.sweepResults()
	c.none()
	if v := c.view(); v.State != "failed" || v.EndedBy != "closed" || v.Text != "All good." {
		t.Fatalf("task %+v", v)
	}
}

func TestResultNeverStarted(t *testing.T) {
	c := newResultCase(t, true)
	c.start()
	c.clock.add(taskStartLimit + time.Second)
	c.e.sweepResults()
	c.one("failed", "never_started", "")
}

func TestResultStoppedByOpener(t *testing.T) {
	c := newResultCase(t, true)
	c.e.sessions.mu.Lock()
	c.e.sessions.all[c.child].terminal = "tc1"
	c.e.sessions.mu.Unlock()
	if _, err := c.e.CloseLocalSession(context.Background(), c.child, c.from); err != nil {
		t.Fatal(err)
	}
	c.none()
	if v := c.view(); v.State != "failed" || v.EndedBy != "closed" {
		t.Fatalf("task %+v", v)
	}
}

// A client that sends no result: mm answers with the transcript's last words
// once the child has been quiet, and says it is an excerpt.
func TestResultFromOldClient(t *testing.T) {
	c := newResultCase(t, false)
	beat(t, c.harness, c.child, true)
	beat(t, c.harness, c.child, false)
	if err := c.e.PublishTranscript(context.Background(), c.child, []TranscriptTurn{{Role: "assistant", At: time.Now(), Text: "Finished."}}); err != nil {
		t.Fatal(err)
	}
	c.clock.add(taskQuiet / 2)
	c.e.sweepResults()
	c.none()
	c.clock.add(taskQuiet)
	c.e.sweepResults()
	if it := c.one("in_progress", "turn_ended", "Finished."); !it.Result.Excerpt || !strings.Contains(it.Label, "excerpt") {
		t.Fatalf("%+v", it)
	}
	c.e.sweepResults()
	c.none()
}

// A client that sends results is never guessed: it may have background work.
func TestResultClientIsNotGuessed(t *testing.T) {
	c := newResultCase(t, true)
	beat(t, c.harness, c.child, true)
	beat(t, c.harness, c.child, false)
	c.clock.add(20 * time.Minute)
	c.e.sweepResults()
	c.none()
}

// The answer waits for an opener that is away, and tasks survive a restart.
func TestResultSurvivesRestart(t *testing.T) {
	c := newResultCase(t, true)
	ctx := context.Background()
	if err := c.e.CloseSession(ctx, c.from); err != nil {
		t.Fatal(err)
	}
	if err := c.report("done", c.task, "ready"); err != nil {
		t.Fatal(err)
	}
	c.e.sessions.mu.Lock()
	c.e.sessions.started = nil
	c.e.sessions.mu.Unlock()
	c.e.loadStartedTasks()
	openPi(t, c.harness, SessionOpen{ID: c.from})
	c.e.sweepResults()
	c.one("done", "reported", "ready")
}

func TestResultRestartKeepsWorkingChild(t *testing.T) {
	c := newResultCase(t, true)
	c.e.sessions.mu.Lock()
	c.e.sessions.started = nil
	c.e.sessions.mu.Unlock()
	c.e.loadStartedTasks()
	c.clock.add(time.Minute)
	c.e.sweepResults()
	c.none()
	c.clock.add(taskRestartGrace)
	c.e.sweepResults()
	c.one("failed", "closed", "")
}

func TestResultText(t *testing.T) {
	long := resultText(strings.Repeat("é", maxResultBytes))
	if len(long) > maxResultBytes || !strings.HasSuffix(long, resultCut) || strings.ContainsRune(long, '\uFFFD') {
		t.Fatalf("cut to %d bytes", len(long))
	}
	secret := "ghp_" + strings.Repeat("a", 36)
	if got := resultText("token " + secret); got != resultWithheld {
		t.Fatal("credential kept")
	}
	c := newResultCase(t, true)
	if err := c.report("done", c.task, "token "+secret); !errors.Is(err, ErrLocalSecret) {
		t.Fatalf("report with a credential: %v", err)
	}
	if err := c.report("done", "", "x"); !errors.Is(err, ErrSessionInput) {
		t.Fatalf("report without a task: %v", err)
	}
	// Another session cannot end the task.
	if err := c.e.ReportResult(context.Background(), c.from, SessionResult{Outcome: "done", Task: c.task, Text: "x"}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("report by the opener: %v", err)
	}
	c.none()
}

// The Agent sends a result again when mm did not answer: one wake.
func TestResultRetryIsQuiet(t *testing.T) {
	c := newResultCase(t, true)
	for range 2 {
		if err := c.report("ended", "", "Which database?"); err != nil {
			t.Fatal(err)
		}
	}
	c.one("in_progress", "turn_ended", "Which database?")
	if err := c.report("ended", "", "Which database?"); err != nil {
		t.Fatal(err)
	}
	c.none()
	// The same words after more work are a new answer.
	beat(t, c.harness, c.child, true)
	beat(t, c.harness, c.child, false)
	if err := c.report("ended", "", "Which database?"); err != nil {
		t.Fatal(err)
	}
	c.one("in_progress", "turn_ended", "Which database?")
}
