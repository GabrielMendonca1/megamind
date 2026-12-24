package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// testClock is a settable clock for retry schedules.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func withClock(h *harness) *testClock {
	c := &testClock{now: time.Now()}
	h.e.opt.Now = c.Now
	return c
}

func companyView(t *testing.T, e *Engine, slug string) CompanyView {
	t.Helper()
	for _, c := range e.Companies() {
		if c.Slug == slug {
			return c
		}
	}
	t.Fatalf("company %s not listed: %+v", slug, e.Companies())
	return CompanyView{}
}

// A company's refusal is retried on a growing schedule instead of every loop.
func TestRefusalBacksOffAndExplicitSyncRetries(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test", "lumen"}
	site.SetHubUnknown(accA, "arca-test", true)
	h := newHarness(t, site, accA)
	clock := withClock(h)
	_, done, err := h.e.StartLogin(context.Background(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	var inc *SyncIncompleteError
	if err := <-done; !errors.As(err, &inc) || !strings.Contains(err.Error(), "not_a_member") {
		t.Fatalf("refusal: login err = %v, want a sync-incomplete warning", err)
	}
	arca := companyView(t, h.e, "arca-test")
	if arca.Enrolled || !strings.Contains(arca.SyncError, "not_a_member") {
		t.Fatalf("refused company view: %+v", arca)
	}
	if !companyView(t, h.e, "lumen").Enrolled {
		t.Fatal("the other company must be enrolled")
	}
	exchanges := site.Count("register")

	// The loop keeps running but does not ask the hub again before the
	// schedule, and keeps reporting the last cause.
	for range 3 {
		clock.advance(10 * time.Second)
		if err := h.e.Sync(context.Background()); err != nil {
			t.Fatalf("deferred company must not fail the loop: %v", err)
		}
	}
	if got := site.Count("register"); got != exchanges {
		t.Fatalf("exchanges during back-off: %d→%d", exchanges, got)
	}
	if c := companyView(t, h.e, "arca-test"); !strings.Contains(c.SyncError, "not_a_member") {
		t.Fatalf("deferred company must keep its cause: %+v", c)
	}
	if d := h.e.nextRetry(); d <= 0 || d > time.Minute {
		t.Fatalf("next retry in %v, want within a minute", d)
	}

	// Due: one more try, then twice the wait.
	clock.advance(31 * time.Second)
	if err := h.e.Sync(context.Background()); !errors.As(err, &inc) {
		t.Fatalf("due retry: %v", err)
	}
	if got := site.Count("register"); got != exchanges+1 {
		t.Fatalf("due retry exchanges: %d, want %d", got, exchanges+1)
	}
	if d := h.e.nextRetry(); d <= time.Minute || d > 2*time.Minute {
		t.Fatalf("second wait %v, want 2 min", d)
	}

	// An explicit sync right after is throttled; a little later it retries.
	if err := h.e.SyncNow(context.Background()); err != nil {
		t.Fatalf("throttled explicit sync: %v", err)
	}
	if got := site.Count("register"); got != exchanges+1 {
		t.Fatalf("explicit sync within %v must not retry: %d", forcedRetryGap, got)
	}
	site.SetHubUnknown(accA, "arca-test", false) // an owner fixed the access
	clock.advance(forcedRetryGap + time.Second)
	if err := h.e.SyncNow(context.Background()); err != nil {
		t.Fatalf("explicit sync after the fix: %v", err)
	}
	if c := companyView(t, h.e, "arca-test"); !c.Enrolled || c.SyncError != "" {
		t.Fatalf("explicit sync must recover: %+v", c)
	}
	if d := h.e.nextRetry(); d != 0 {
		t.Fatalf("schedule must be cleared after success, next %v", d)
	}
}

func TestLoopDelay(t *testing.T) {
	for _, tc := range []struct {
		failures int
		retry    time.Duration
		want     time.Duration
	}{
		{0, 0, time.Minute},
		{1, 0, 5 * time.Second},
		{2, 0, 10 * time.Second},
		{5, 0, time.Minute},
		{50, 0, time.Minute},
		{0, 20 * time.Second, 20 * time.Second},
		{0, time.Second, 5 * time.Second},
		{0, 5 * time.Minute, time.Minute},
		{1, 30 * time.Second, 5 * time.Second},
	} {
		if got := loopDelay(tc.failures, tc.retry); got != tc.want {
			t.Errorf("loopDelay(%d, %v) = %v, want %v", tc.failures, tc.retry, got, tc.want)
		}
	}
}
