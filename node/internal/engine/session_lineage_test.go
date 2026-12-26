package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

type fakeDesk struct {
	mu     sync.Mutex
	terms  []DeskTerminal
	runs   []DeskRun
	killed []string
	next   int
}

func (d *fakeDesk) List(context.Context) ([]DeskTerminal, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.terms), nil
}

func (d *fakeDesk) Run(_ context.Context, r DeskRun) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.next++
	address := fmt.Sprintf("tc%d", d.next)
	d.runs = append(d.runs, r)
	d.terms = append(d.terms, DeskTerminal{Address: address, State: "live", Parent: r.Parent, Labels: r.Labels})
	return address, nil
}

func (d *fakeDesk) Kill(_ context.Context, address string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.killed = append(d.killed, address)
	d.terms = slices.DeleteFunc(d.terms, func(t DeskTerminal) bool { return t.Address == address })
	return nil
}

func (d *fakeDesk) label(address, k, v string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.terms {
		if d.terms[i].Address == address {
			if d.terms[i].Labels == nil {
				d.terms[i].Labels = map[string]string{}
			}
			d.terms[i].Labels[k] = v
		}
	}
}

func (d *fakeDesk) snapshot() ([]DeskRun, []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.runs), slices.Clone(d.killed)
}

type lineageClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *lineageClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *lineageClock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// lineageHarness has a Desk where the test process runs in terminal t1.
func lineageHarness(t *testing.T) (*harness, *fakeDesk, *lineageClock) {
	h := newHarness(t, newSite(t), accA)
	desk := &fakeDesk{terms: []DeskTerminal{{Address: "t1", State: "live", PID: os.Getpid()}}}
	clock := &lineageClock{now: time.Now()}
	h.e.opt.Desk, h.e.opt.Now = desk, clock.Now
	h.e.opt.ProcessParent = func(int) int { return 1 }
	h.e.deskAnyRoot = true
	return h, desk, clock
}

func startChild(t *testing.T, h *harness, desk *fakeDesk, from, prompt string) (string, DeskRun) {
	t.Helper()
	ctx := context.Background()
	zero := 0
	out, err := h.e.StartLocalSession(ctx, LocalStart{From: from, Cwd: t.TempDir(), Prompt: prompt, WaitS: &zero})
	if err != nil {
		t.Fatal(err)
	}
	runs, _ := desk.snapshot()
	if len(h.launch.all()) != 0 || len(runs) == 0 {
		t.Fatalf("not a Desk launch: headless %v, desk %v", h.launch.all(), runs)
	}
	run := runs[len(runs)-1]
	child := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: child, Harness: "pi", Cwd: run.Cwd, PID: os.Getpid(), Command: out.CommandID, Origin: from}); err != nil {
		t.Fatal(err)
	}
	return child, run
}

func sessionView(h *harness, id string) (LocalSession, bool) {
	for _, s := range h.e.LocalSessionList().Items {
		if s.ID == id {
			return s, true
		}
	}
	return LocalSession{}, false
}

func beat(t *testing.T, h *harness, id string, busy bool) {
	t.Helper()
	if err := h.e.HeartbeatSession(context.Background(), id, SessionHeartbeat{Busy: &busy}); err != nil {
		t.Fatal(err)
	}
}

// session_start runs the child as a terminal under its origin's terminal;
// the prompt reaches it as its first local message, never through argv.
func TestLineageChildRunsUnderOriginTerminal(t *testing.T) {
	h, desk, _ := lineageHarness(t)
	ctx := context.Background()
	from := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: from, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid(), Label: "pi · origin"}); err != nil {
		t.Fatal(err)
	}
	child, run := startChild(t, h, desk, from, "secret-free task text")
	if run.Parent != "t1" || !run.OutliveParent || run.Labels[deskLabelOrigin] != from || run.Labels[deskLabelCommand] == "" {
		t.Fatalf("run %+v", run)
	}
	if strings.Contains(strings.Join(run.Argv, " "), "task text") || run.Env["MEGAMIND_ORIGIN_SESSION"] != from || run.Env["MEGAMIND_OPEN_COMMAND_ID"] == "" {
		t.Fatalf("argv %v env %v", run.Argv, run.Env)
	}
	page, err := h.e.LocalInbox(ctx, child, "", 0)
	if err != nil || len(page.Items) != 1 || page.Items[0].Body != "secret-free task text" || !strings.HasPrefix(page.Items[0].Label, "[megamind] task from session pi · origin") {
		t.Fatalf("task %+v %v", page, err)
	}
	v, _ := sessionView(h, child)
	o, _ := sessionView(h, from)
	if v.Visibility != VisibilityDesk || v.Terminal != "tc1" || v.OpenedBy != "session" || v.Origin != from || v.Depth != 1 || o.Terminal != "t1" || o.OpenedBy != "person" {
		t.Fatalf("child %+v origin %+v", v, o)
	}
}

// A child that delivered closes after the idle time; before delivering, or
// when the person kept it, it stays.
func TestLineageIdleChildCloses(t *testing.T) {
	h, desk, clock := lineageHarness(t)
	h.e.opt.ChildIdleClose = time.Minute
	ctx := context.Background()
	from := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: from, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	child, _ := startChild(t, h, desk, from, "a")
	kept, _ := startChild(t, h, desk, from, "b")
	waiting, _ := startChild(t, h, desk, from, "c")
	beat(t, h, child, true)
	beat(t, h, kept, true)
	clock.add(time.Second)
	beat(t, h, child, false)
	beat(t, h, kept, false)
	if v, _ := sessionView(h, child); v.Activity != "done" || v.AutoCloseAt == nil {
		t.Fatalf("view %+v", v)
	}
	desk.label("tc2", deskLabelKeep, "1")
	h.e.refreshKept(ctx)
	clock.add(2 * time.Minute)
	h.e.sweepChildren(ctx)
	_, killed := desk.snapshot()
	if !slices.Equal(killed, []string{"tc1"}) {
		t.Fatalf("killed %v", killed)
	}
	if _, ok := sessionView(h, child); ok {
		t.Fatal("closed child still listed")
	}
	for _, id := range []string{kept, waiting, from} {
		if _, ok := sessionView(h, id); !ok {
			t.Fatalf("%s closed", id)
		}
	}
	list := h.e.LocalSessionList()
	if len(list.Closed) != 1 || list.Closed[0].ID != child || list.Closed[0].Reason != "idle" || strings.Join(list.Closed[0].Resume, " ") != "pi --session "+child {
		t.Fatalf("closed %+v", list.Closed)
	}
}

// When the origin closes, idle children close at once; a working one when it stops.
func TestLineageOriginClosesChildren(t *testing.T) {
	h, desk, clock := lineageHarness(t)
	h.e.opt.ChildIdleClose = -1
	ctx := context.Background()
	from := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: from, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	idle, _ := startChild(t, h, desk, from, "a")
	working, _ := startChild(t, h, desk, from, "b")
	beat(t, h, idle, true)
	beat(t, h, idle, false)
	beat(t, h, working, true)
	clock.add(time.Hour)
	h.e.sweepChildren(ctx)
	if _, killed := desk.snapshot(); len(killed) != 0 {
		t.Fatalf("idle close disabled, yet killed %v", killed)
	}
	if err := h.e.CloseSession(ctx, from); err != nil {
		t.Fatal(err)
	}
	h.e.sweepChildren(ctx)
	if _, killed := desk.snapshot(); !slices.Equal(killed, []string{"tc1"}) {
		t.Fatalf("killed %v", killed)
	}
	beat(t, h, working, false)
	h.e.sweepChildren(ctx)
	if _, killed := desk.snapshot(); !slices.Equal(killed, []string{"tc1", "tc2"}) {
		t.Fatalf("killed %v", killed)
	}
	if c := h.e.LocalSessionList().Closed; len(c) != 2 || c[0].Reason != "origin_closed" {
		t.Fatalf("closed %+v", c)
	}
}

// Without a parent terminal the Desktop picks a space; without one, the
// Background group. An operator App never takes session_open.
func TestLineageSessionOpenOffer(t *testing.T) {
	h, desk, _ := lineageHarness(t)
	ctx := context.Background()
	operator := h.e.Bus.Subscribe(HandleOperator)
	defer h.e.Bus.Unsubscribe(operator)
	l := Launch{CommandID: "local-aaa", Cwd: t.TempDir(), Operator: true}
	if _, err := h.e.launchAgent(ctx, l); err != nil {
		t.Fatal(err)
	}
	app := h.e.Bus.Subscribe(HandleSessionOpen)
	defer h.e.Bus.Unsubscribe(app)
	go func() {
		for m := range app.C {
			if m.Kind != HandleSessionOpen {
				continue
			}
			var ev SessionOpenEvent
			_ = json.Unmarshal(m.Data, &ev)
			_ = h.e.AppResult(ev.ID, remote.Result{OK: true, Terminal: "herdr-space:sp1"})
			return
		}
	}()
	l.CommandID = "local-bbb"
	if _, err := h.e.launchAgent(ctx, l); err != nil {
		t.Fatal(err)
	}
	runs, _ := desk.snapshot()
	if len(runs) != 2 || runs[0].Labels[deskLabelBackground] != "1" || runs[0].Parent != "" || runs[1].Labels["herdr.space"] != "sp1" || deskKept(DeskTerminal{Labels: runs[1].Labels}) || !deskKept(DeskTerminal{Labels: map[string]string{"herdr.space": "sp2", deskLabelBackground: "1"}}) {
		t.Fatalf("runs %+v", runs)
	}
	for len(operator.C) > 0 {
		if m := <-operator.C; m.Kind == HandleSessionOpen {
			t.Fatal("operator App got session_open")
		}
	}
}

// Agents close only the sessions they opened.
func TestLineageCloseOnlyOwnChildren(t *testing.T) {
	h, desk, _ := lineageHarness(t)
	ctx := context.Background()
	from, other := mcp.NewUUID(), mcp.NewUUID()
	for _, id := range []string{from, other} {
		if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
			t.Fatal(err)
		}
	}
	child, _ := startChild(t, h, desk, from, "a")
	if _, err := h.e.CloseLocalSession(ctx, child, other); err != ErrNotYourChild {
		t.Fatalf("other: %v", err)
	}
	if c, err := h.e.CloseLocalSession(ctx, child, from); err != nil || c.ID != child {
		t.Fatalf("origin: %+v %v", c, err)
	}
}

func TestParseChildIdleClose(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 0, "off": -1, "0": -1, "45": 45 * time.Minute, "2h": 2 * time.Hour} {
		if got, ok := ParseChildIdleClose(in); !ok || got != want {
			t.Errorf("%q: %v %v", in, got, ok)
		}
	}
	if _, ok := ParseChildIdleClose("soon"); ok {
		t.Error("soon accepted")
	}
}

type owningLauncher struct{ fakeLauncher }

func (o *owningLauncher) Owns(_ context.Context, pid int, _ time.Time) bool {
	return pid == os.Getpid()
}

// A child mm started headless is listed as background and closes through the launcher.
func TestLineageHeadlessChildIsBackground(t *testing.T) {
	h := newHarness(t, newSite(t), accA)
	h.e.opt.Launcher = &owningLauncher{}
	ctx := context.Background()
	child := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: child, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid(), Command: "local-abc", Origin: mcp.NewUUID()}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "background", func() bool { v, _ := sessionView(h, child); return v.Visibility == VisibilityBackground })
}
