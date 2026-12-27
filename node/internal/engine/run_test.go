package engine

import (
	"context"
	"strings"
	"testing"
	"time"
)

// What mm kept is there again when it runs, not only when somebody calls the
// function that reads it.
func TestRunRestoresWhatWasKept(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	h.e.serverSignedOut(accA, site.URL, ErrSignedOut)
	now := time.Now()
	h.e.outbox.mu.Lock()
	h.e.outbox.items = map[string]*outboxEntry{"out_1": {Item: OutboxItem{ID: "out_1", Company: "lumen", RequestID: "req_1", Status: "done", Result: "ok", CreatedAt: now}, Account: accA, Server: site.URL}}
	h.e.saveOutboxLocked()
	h.e.outbox.items = map[string]*outboxEntry{} // as in a new process
	h.e.outbox.mu.Unlock()
	run(t, h.e.Run)
	waitFor(t, func() bool { return h.e.Status().SignedIn && len(h.e.outboxFor(accA).Items) == 1 })
}

// The loop that asks for a person's commands waits long after a failure: the
// choice of a home ends that wait.
func TestAChosenHomeIsAskedAtOnce(t *testing.T) {
	site := newSite(t)
	h := newHarness(t, site, accA)
	h.login()
	must(t, h.e.SetHome(context.Background(), ""))
	personalAtOnce(t)
	wake(h.e.homeKick)
	run(t, h.e.runPersonal)
	waitFor(t, func() bool { return len(h.e.homeKick) == 0 })
}

// Two servers may each have a company and a team of one name: their runs share
// no folder.
func TestTeamFoldersAreOfOneServer(t *testing.T) {
	c := newTeamFix(t)
	folder := func(command string) string {
		c.begin(command, nil)
		run := c.live(command)
		if run == nil {
			t.Fatalf("%s did not start", command)
		}
		return strings.TrimSuffix(run.Dir, command)
	}
	first := folder("command1")
	c.e.mu.Lock()
	a := c.e.st.Accounts[accA]
	dev := a.Devices["lumen"]
	other := strings.Replace(dev.Company.Origin(), "127.0.0.1", "localhost", 1)
	for _, s := range a.Servers {
		if s.Site == dev.Company.Origin() {
			s.Site = other
		}
	}
	dev.Company.MCPURL = strings.Replace(dev.Company.MCPURL, "127.0.0.1", "localhost", 1)
	c.e.mu.Unlock()
	if second := folder("command2"); second == first {
		t.Fatalf("the teams of two servers share %s", first)
	}
}

// personalAtOnce leaves out the wait before the personal loop. Call it before
// the loop starts: cleanups run backwards, so the loop, which reads the delay,
// has ended when it is set back. A defer would come before that.
func personalAtOnce(t *testing.T) {
	delay := personalStartDelay
	t.Cleanup(func() { personalStartDelay = delay })
	personalStartDelay = 0
}

// run runs a loop of the engine until the test ends.
func run(t *testing.T, loop func(context.Context)) {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); loop(ctx) }()
	t.Cleanup(func() { stop(); <-done })
}
