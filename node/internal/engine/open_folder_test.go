package engine

import (
	"context"
	"megamind/node/internal/mcp"
	"os"
	"testing"
	"time"
)

// A folder the OS holds (a macOS privacy prompt) delays only its own session:
// the others still open, and it opens with the path as given.
func TestOpenSessionNotBlockedByHeldFolder(t *testing.T) {
	h := newHarness(t, newSite(t), accA)
	held, free := t.TempDir(), t.TempDir()
	release, released := make(chan struct{}), make(chan struct{})
	saved, wait := resolveFolder, canonicalWait
	resolveFolder = func(p string) (string, error) {
		if p == held {
			<-release
			defer close(released)
		}
		return CanonicalFolder(p)
	}
	canonicalWait = 2 * time.Second
	// The held lookup outlives the open (it timed out): restore the globals
	// only once it has returned, or the race detector flags the read.
	t.Cleanup(func() {
		close(release)
		<-released
		resolveFolder, canonicalWait = saved, wait
	})
	ctx := context.Background()
	slow := make(chan error, 1)
	go func() {
		_, err := h.e.OpenSession(ctx, SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: held, PID: os.Getpid()})
		slow <- err
	}()
	// lint:testclock the call is waiting by now; one that is not yet still gets its answer
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	h.open(t, SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: free, PID: os.Getpid()})
	// lint:testclock far from both: the fault it looks for takes much longer
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("an open waited for another session's folder: %s", time.Since(start))
	}
	select {
	case err := <-slow:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the held session never opened")
	}
}
