//go:build testing

package megamind

import (
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// TestPerfAwaitWakeLatency verifies P2: waking an awaiter completes within
// ~25–80ms instead of sleeping the full 1000ms omniWakeMinWait interval.
func TestPerfAwaitWakeLatency(t *testing.T) {
	app := StateForTest(core.NewBaseApp(core.BaseAppConfig{DataDir: t.TempDir()}), "omni")
	done := make(chan struct{})
	ready := false
	start := time.Now()
	go func() {
		time.Sleep(15 * time.Millisecond)
		ready = true
		eventsWake(app)
	}()
	ok := omniWaitWake(app, eventsChanged(app), start.Add(omniIdlePollStep), start.Add(5*time.Second), done, func() bool {
		return ready
	})
	elapsed := time.Since(start)
	t.Logf("PERF_AWAIT_WAKE_MS=%d ok=%v", elapsed.Milliseconds(), ok)
	if !ok {
		t.Fatalf("expected wake to succeed")
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("await wake took %v (expected <200ms vs 1000ms baseline)", elapsed)
	}
}
