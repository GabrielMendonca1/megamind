package engine

import (
	"context"
	"errors"
	"megamind/node/internal/mcp"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const openerID = "01a28fda-f410-74ee-8bb2-8f3c6a85f140"

const shellMark = " PI_SESSION_ID=" + openerID + " "

// table is a process table for findOpener; the session is process 100.
type table map[int]startedProcess

func (h *harness) processes(rows table, attached bool, attachedErr error) {
	h.e.startedProcess = func(_ context.Context, pid int) (startedProcess, error) {
		p, ok := rows[pid]
		if !ok {
			return p, os.ErrProcessDone
		}
		return p, nil
	}
	h.e.tmuxAttached = func(context.Context, string, string) (bool, error) { return attached, attachedErr }
}

func TestFindOpener(t *testing.T) {
	const tmuxEnv = " TMUX=/private/tmp/tmux-501/x,240,0 "
	node := func(parent int, tty, env string) startedProcess {
		return startedProcess{parent: parent, tty: tty, path: "node", env: env}
	}
	pi := node(101, "ttys011", "") // it sets its title: no environment
	noTTY := node(101, "", "")
	byAgent := shellOpener{agent: true, origin: openerID}
	person := shellOpener{}
	ifMac := person
	if runtime.GOOS == "darwin" {
		ifMac = byAgent
	}
	for _, c := range []struct {
		name     string
		rows     table
		agents   map[int]string
		attached bool
		tmuxErr  error
		want     shellOpener
	}{
		{name: "script in a detached tmux an agent started", want: shellOpener{agent: true, origin: openerID, tmux: true}, rows: table{
			100: pi, 101: node(240, "ttys011", shellMark+tmuxEnv), 240: {parent: 1, path: "tmux", env: shellMark}}},
		{name: "same, as Linux names the server", want: shellOpener{agent: true, origin: openerID, tmux: true}, rows: table{
			100: pi, 101: node(240, "ttys011", shellMark+tmuxEnv), 240: {parent: 1, path: "tmux: server"}}},
		{name: "that tmux died and left the script", want: byAgent, rows: table{
			100: pi, 101: node(1, "ttys011", shellMark+tmuxEnv)}},
		{name: "the person attached to that tmux", want: person, attached: true, rows: table{
			100: pi, 101: node(240, "ttys011", shellMark+tmuxEnv), 240: {parent: 1, path: "tmux", env: shellMark}}},
		{name: "the person's own detached tmux", want: person, rows: table{
			100: pi, 101: node(102, "ttys011", tmuxEnv), 102: {parent: 240, tty: "ttys011", path: "-zsh", env: tmuxEnv}, 240: {parent: 1, path: "tmux"}}},
		{name: "Terminal or iTerm", want: person, rows: table{
			100: pi, 101: node(102, "ttys011", ""), 102: {parent: 103, tty: "ttys011", path: "-zsh"}, 103: {parent: 104, tty: "ttys011", path: "login"},
			104: {parent: 1, path: "/Applications/iTerm.app/Contents/MacOS/iTerm2"}}},
		{name: "a terminal app an agent opened, with its mark", want: person, rows: table{
			100: pi, 101: node(102, "ttys011", shellMark), 102: {parent: 104, tty: "ttys011", path: "-zsh", env: shellMark},
			104: {parent: 1, path: "/Applications/Ghostty.app/Contents/MacOS/ghostty", env: shellMark}}},
		{name: "the terminal of an editor that is itself a session", want: person, agents: map[int]string{104: openerID}, rows: table{
			100: pi, 101: node(104, "ttys011", ""), 104: {parent: 1, path: "/Applications/Antigravity.app/Contents/MacOS/Electron"}}},
		{name: "screen or ssh, with the mark", want: person, rows: table{
			100: pi, 101: node(240, "ttys011", shellMark), 240: {parent: 1, path: "SCREEN", env: shellMark}}},
		{name: "a pty library run by a live agent", want: byAgent, agents: map[int]string{300: openerID}, rows: table{
			100: pi, 101: node(240, "ttys011", shellMark), 240: {parent: 300, path: "python3", env: shellMark}, 300: node(1, "ttys002", "")}},
		{name: "child of a live agent, no mark", want: byAgent, agents: map[int]string{300: openerID}, rows: table{
			100: noTTY, 101: {parent: 300, path: "bash"}, 300: node(1, "ttys002", "")}},
		{name: "headless script an agent left behind", want: ifMac, rows: table{
			100: noTTY, 101: node(1, "", shellMark)}},
		{name: "headless in the person's editor an agent opened", want: person, rows: table{
			100: noTTY, 101: {parent: 1, path: "/Applications/Visual Studio Code.app/Contents/MacOS/Electron", env: shellMark}}},
		{name: "headless, no mark", want: person, rows: table{100: noTTY, 101: node(1, "", "")}},
		{name: "Claude Code's shell, session unknown", want: shellOpener{agent: true}, rows: table{
			100: pi, 101: node(1, "ttys011", " CLAUDECODE=1 ")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &harness{e: &Engine{}}
			h.processes(c.rows, c.attached, c.tmuxErr)
			got, err := h.e.findOpener(context.Background(), 100, c.agents)
			if err != nil || got != c.want {
				t.Fatalf("got %+v %v, want %+v", got, err, c.want)
			}
		})
	}
	// What mm cannot read is never taken for an agent's.
	h := &harness{e: &Engine{}}
	rows := table{100: pi, 101: node(240, "ttys011", shellMark+tmuxEnv), 240: {parent: 1, path: "tmux", env: shellMark}}
	h.processes(rows, false, errors.New("no tmux"))
	if got, err := h.e.findOpener(context.Background(), 100, nil); err == nil || got.agent {
		t.Fatalf("unanswered tmux: %+v %v", got, err)
	}
	delete(rows, 240)
	if got, err := h.e.findOpener(context.Background(), 100, nil); err == nil || got.agent {
		t.Fatalf("lost parent: %+v %v", got, err)
	}
}

// sleeper is a real process standing in for an Agent.
func sleeper(t *testing.T) int {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("mm does not end another terminal's Agent on Windows")
	}
	cmd := exec.Command("sleep", "120")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	return cmd.Process.Pid
}

func alive(pid int) bool {
	_, err := lookupProcess(context.Background(), pid)
	return !errors.Is(err, os.ErrProcessDone)
}

// openerHarness opens one session in a process of its own; mark is the
// environment of its launcher, which nothing hosts any more.
func openerHarness(t *testing.T, harnessName, mark string, idle time.Duration) (*harness, *lineageClock, string, int) {
	t.Helper()
	h, _, clock := lineageHarness(t)
	h.e.opt.ChildIdleClose = idle
	pid := sleeper(t)
	h.processes(table{pid: {parent: 101, tty: "ttys011", path: "node"}, 101: {parent: 1, tty: "ttys011", path: "node", env: mark}}, false, nil)
	id := mcp.NewUUID()
	if _, err := h.e.OpenSession(context.Background(), SessionOpen{ID: id, Harness: harnessName, Cwd: t.TempDir(), PID: pid}); err != nil {
		t.Fatal(err)
	}
	h.e.findOpeners(context.Background())
	return h, clock, id, pid
}

// A session an agent's script opened is not the person's, and closes after
// the idle time although it never worked.
func TestScriptSessionClosesWhenIdle(t *testing.T) {
	h, clock, id, pid := openerHarness(t, "pi", shellMark, 0)
	ctx := context.Background()
	v, _ := sessionView(h, id)
	if v.OpenedBy != "session" || v.Origin != openerID || v.Visibility != VisibilityOther || v.AutoCloseAt == nil {
		t.Fatalf("view %+v", v)
	}
	clock.add(DefaultChildIdleClose - time.Minute)
	h.e.sweepChildren(ctx)
	if _, ok := sessionView(h, id); !ok || !alive(pid) {
		t.Fatal("closed before the idle time")
	}
	beat(t, h, id, true)
	clock.add(2 * DefaultChildIdleClose)
	h.e.sweepChildren(ctx)
	if _, ok := sessionView(h, id); !ok || !alive(pid) {
		t.Fatal("closed while working")
	}
	beat(t, h, id, false)
	clock.add(DefaultChildIdleClose)
	h.e.sweepChildren(ctx)
	if _, ok := sessionView(h, id); ok || alive(pid) {
		t.Fatal("an idle script session stayed open")
	}
	if c := h.e.LocalSessionList().Closed; len(c) != 1 || c[0].ID != id || c[0].Reason != "idle" || c[0].Origin != openerID {
		t.Fatalf("closed %+v", c)
	}
}

// The person's session in another terminal stays listed and running however
// long it is idle; so does a client that does not report when it works, and
// everything with the idle close turned off.
func TestPersonSessionNeverCloses(t *testing.T) {
	for _, c := range []struct {
		name, harness, mark, by string
		idle                    time.Duration
	}{
		{"person", "pi", " TERM_PROGRAM=iTerm.app ", "person", 0},
		{"no busy report", "claude-code", shellMark, "session", 0},
		{"idle close off", "pi", shellMark, "session", -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, clock, id, pid := openerHarness(t, c.harness, c.mark, c.idle)
			beat(t, h, id, true)
			beat(t, h, id, false)
			clock.add(30 * 24 * time.Hour)
			h.e.sweepChildren(context.Background())
			v, ok := sessionView(h, id)
			if !ok || !alive(pid) || v.OpenedBy != c.by || v.AutoCloseAt != nil {
				t.Fatalf("listed %v, alive %v, view %+v", ok, alive(pid), v)
			}
		})
	}
}

// The person attaches to the agent's tmux after mm looked: mm looks again
// before closing, and leaves the session alone from then on.
func TestAttachedTmuxKeepsScriptSession(t *testing.T) {
	h, _, clock := lineageHarness(t)
	ctx := context.Background()
	pid, id := sleeper(t), mcp.NewUUID()
	rows := table{pid: {parent: 101, tty: "ttys011", path: "node"}, 101: {parent: 240, tty: "ttys011", path: "node", env: shellMark + " TMUX=/tmp/x,240,0 "}, 240: {parent: 1, path: "tmux"}}
	h.processes(rows, false, nil)
	var attached atomic.Bool
	h.e.tmuxAttached = func(context.Context, string, string) (bool, error) { return attached.Load(), nil }
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: t.TempDir(), PID: pid}); err != nil {
		t.Fatal(err)
	}
	h.e.findOpeners(ctx)
	if v, _ := sessionView(h, id); v.AutoCloseAt == nil {
		t.Fatalf("view %+v", v)
	}
	attached.Store(true)
	for range 2 {
		clock.add(2 * DefaultChildIdleClose)
		h.e.sweepChildren(ctx)
	}
	if v, ok := sessionView(h, id); !ok || !alive(pid) || !v.Kept || v.AutoCloseAt != nil {
		t.Fatalf("listed %v, view %+v", ok, v)
	}
}

// An agent runs another one from its shell inside its own Desk terminal: the
// new one is not in the Desktop, and closing it never ends its opener.
func TestAgentInsideAgentTerminal(t *testing.T) {
	h, desk, _ := lineageHarness(t)
	ctx := context.Background()
	from, id, pid := mcp.NewUUID(), mcp.NewUUID(), sleeper(t)
	h.e.opt.ProcessParent = func(p int) int {
		if p == pid {
			return os.Getpid()
		}
		return 1
	}
	h.processes(table{pid: {parent: os.Getpid(), path: "node"}, os.Getpid(): {parent: 1, tty: "ttys001", path: "node"}}, false, nil)
	for _, in := range []SessionOpen{{ID: from, PID: os.Getpid()}, {ID: id, PID: pid}} {
		in.Harness, in.Cwd = "pi", t.TempDir()
		if _, err := h.e.OpenSession(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	h.e.classifySessions(ctx, true)
	v, _ := sessionView(h, id)
	o, _ := sessionView(h, from)
	if v.Visibility != VisibilityOther || v.OpenedBy != "session" || v.Origin != from || o.Visibility != VisibilityDesk || o.OpenedBy != "person" {
		t.Fatalf("child %+v origin %+v", v, o)
	}
	if _, err := h.e.CloseLocalSession(ctx, id, mcp.NewUUID()); err == nil {
		t.Fatal("a stranger closed it")
	}
	if c, err := h.e.CloseLocalSession(ctx, id, from); err != nil || c.ID != id || alive(pid) {
		t.Fatalf("close %+v %v", c, err)
	}
	if _, killed := desk.snapshot(); len(killed) != 0 {
		t.Fatalf("killed %v", killed)
	}
}

// A child mm started passes its environment on: an agent it runs announces
// the same open command, and must not be taken for the child itself.
func TestInheritedOpenCommand(t *testing.T) {
	h, desk, _ := lineageHarness(t)
	ctx := context.Background()
	from, id, pid := mcp.NewUUID(), mcp.NewUUID(), sleeper(t)
	var mark atomic.Value
	mark.Store("")
	h.processes(nil, false, nil)
	h.e.startedProcess = func(context.Context, int) (startedProcess, error) {
		return startedProcess{parent: 1, tty: "ttys011", path: "node", env: mark.Load().(string)}, nil
	}
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: from, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	child, run := startChild(t, h, desk, from, "a")
	mark.Store(" PI_SESSION_ID=" + child + " ")
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: id, Harness: "pi", Cwd: t.TempDir(), PID: pid, Command: run.Labels[deskLabelCommand], Origin: from}); err != nil {
		t.Fatal(err)
	}
	h.e.classifySessions(ctx, true)
	v, _ := sessionView(h, id)
	if v.Terminal != "" || v.Command != "" || v.Origin != child || v.OpenedBy != "session" {
		t.Fatalf("view %+v", v)
	}
	if c, _ := sessionView(h, child); c.Terminal == "" || c.Origin != from {
		t.Fatalf("child %+v", c)
	}
}

// The real process table and tmux: an agent's shell starts a detached tmux on
// its own server; then someone attaches.
func TestFindOpenerRealTmux(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("no tmux")
	}
	dir, err := os.MkdirTemp("/tmp", "mm-opener")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(tmux, append([]string{"-S", socket, "-f", "/dev/null"}, args...)...)
		env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "TMUX") || strings.HasPrefix(kv, "PI_SESSION_ID=")
		})
		cmd.Env = append(env, "PI_SESSION_ID="+openerID)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// macOS hides the environment of system programs such as /bin/sleep: the
	// test binary stands in for node.
	run("new-session", "-d", "-s", "s", os.Args[0], "-test.run=TestOpenerStandIn", "-test.timeout=120s")
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })
	pid, err := strconv.Atoi(run("list-panes", "-a", "-F", "#{pane_pid}"))
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{}
	ctx := context.Background()
	got, err := e.findOpener(ctx, pid, nil)
	if err != nil || got != (shellOpener{agent: true, origin: openerID, tmux: true}) {
		t.Fatalf("detached: %+v %v", got, err)
	}
	// Attach from a terminal of another tmux server.
	outer := filepath.Join(dir, "o")
	attach := exec.Command(tmux, "-S", outer, "-f", "/dev/null", "new-session", "-d", "env -u TMUX "+tmux+" -S "+socket+" attach")
	if out, err := attach.CombinedOutput(); err != nil {
		t.Fatalf("attach: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", outer, "kill-server").Run() })
	eventually(t, "the person's", func() bool {
		got, err := e.findOpener(ctx, pid, nil)
		return err == nil && got == shellOpener{}
	})
}

// TestOpenerStandIn is the program TestFindOpenerRealTmux runs in its pane.
func TestOpenerStandIn(t *testing.T) {
	if os.Getenv("PI_SESSION_ID") != openerID || os.Getenv("TMUX") == "" {
		t.Skip("run by TestFindOpenerRealTmux")
	}
	time.Sleep(time.Minute)
}
