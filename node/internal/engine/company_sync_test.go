package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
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

// An invite accepted while the site is still delivering the membership
// (pending), or blocked on a reviewed link (link_required), must not make mm
// try to enroll, fail the sign-in, or touch the other company. Once the site
// reports ready, the next sync enrolls without a new sign-in.
func TestDirectoryBlockedCompanyWaitsThenRecovers(t *testing.T) {
	for _, state := range []string{remote.SyncPending, remote.SyncLinkRequired} {
		t.Run(state, func(t *testing.T) {
			site := newSite(t)
			site.Members[accA] = []string{"arca-test", "lumen"}
			site.SetSyncState("lumen", remote.SyncReady)
			site.SetSyncState("arca-test", state)
			site.SetHubUnknown(accA, "arca-test", true)
			h := newHarness(t, site, accA)
			h.login() // fails the test on any error, including a sync-incomplete warning

			arca, lumen := companyView(t, h.e, "arca-test"), companyView(t, h.e, "lumen")
			if arca.Enrolled || arca.DirectoryState != state || arca.SyncError != "" {
				t.Fatalf("blocked company view: %+v", arca)
			}
			if !lumen.Enrolled || lumen.DirectoryState != remote.SyncReady || lumen.SyncError != "" || h.companyFile(accA, "lumen") == nil {
				t.Fatalf("the other company must be unaffected: %+v", lumen)
			}
			if h.companyFile(accA, "arca-test") != nil {
				t.Fatal("a blocked company must not get Agent files")
			}
			assertions := site.Count("assertion")
			for range 3 {
				if err := h.e.Sync(context.Background()); err != nil {
					t.Fatalf("sync with a blocked company: %v", err)
				}
				if err := h.e.SyncNow(context.Background()); err != nil {
					t.Fatalf("explicit sync with a blocked company: %v", err)
				}
			}
			if got := site.Count("assertion"); got != assertions || site.Count("exchange") != 1 {
				t.Fatalf("blocked company must not be enrolled again and again: assertions %d→%d, exchanges %d", assertions, got, site.Count("exchange"))
			}

			// An owner reviews the link; the site delivers and reports ready.
			site.SetHubUnknown(accA, "arca-test", false)
			site.SetSyncState("arca-test", remote.SyncReady)
			if err := h.e.Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
			if arca := companyView(t, h.e, "arca-test"); !arca.Enrolled || arca.DirectoryState != remote.SyncReady || arca.SyncError != "" || h.companyFile(accA, "arca-test") == nil {
				t.Fatalf("after review the company must connect without a new sign-in: %+v", arca)
			}
		})
	}
}

// A site that omits sync_state (older control) behaves as before, but a
// hub refusal is retried on a growing schedule instead of every loop.
func TestOldSiteRefusalBacksOffAndExplicitSyncRetries(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test", "lumen"}
	site.SetHubUnknown(accA, "arca-test", true)
	h := newHarness(t, site, accA)
	clock := withClock(h)
	_, done, err := h.e.StartLogin(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	var inc *SyncIncompleteError
	if err := <-done; !errors.As(err, &inc) || !strings.Contains(err.Error(), "not_a_member") {
		t.Fatalf("old site + hub refusal: login err = %v, want a sync-incomplete warning", err)
	}
	arca := companyView(t, h.e, "arca-test")
	if arca.Enrolled || arca.DirectoryState != "" || !strings.Contains(arca.SyncError, "not_a_member") {
		t.Fatalf("refused company view: %+v", arca)
	}
	if !companyView(t, h.e, "lumen").Enrolled {
		t.Fatal("the other company must be enrolled")
	}
	exchanges := site.Count("exchange")

	// The loop keeps running but does not ask the hub again before the
	// schedule, and keeps reporting the last cause.
	for range 3 {
		clock.advance(10 * time.Second)
		if err := h.e.Sync(context.Background()); err != nil {
			t.Fatalf("deferred company must not fail the loop: %v", err)
		}
	}
	if got := site.Count("exchange"); got != exchanges {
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
	if got := site.Count("exchange"); got != exchanges+1 {
		t.Fatalf("due retry exchanges: %d, want %d", got, exchanges+1)
	}
	if d := h.e.nextRetry(); d <= time.Minute || d > 2*time.Minute {
		t.Fatalf("second wait %v, want 2 min", d)
	}

	// An explicit sync right after is throttled; a little later it retries.
	if err := h.e.SyncNow(context.Background()); err != nil {
		t.Fatalf("throttled explicit sync: %v", err)
	}
	if got := site.Count("exchange"); got != exchanges+1 {
		t.Fatalf("explicit sync within %v must not retry: %d", forcedRetryGap, got)
	}
	site.SetHubUnknown(accA, "arca-test", false) // an owner fixed the hub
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

// A directory state change (here none → ready) retries at once even when the
// company is waiting on its schedule.
func TestDirectoryStateChangeRetriesAtOnce(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test"}
	site.SetHubUnknown(accA, "arca-test", true)
	h := newHarness(t, site, accA)
	withClock(h)
	_, done, _ := h.e.StartLogin(context.Background(), true)
	if err := <-done; err == nil {
		t.Fatal("want a warning")
	}
	site.SetHubUnknown(accA, "arca-test", false)
	site.SetSyncState("arca-test", remote.SyncReady)
	if err := h.e.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !companyView(t, h.e, "arca-test").Enrolled {
		t.Fatal("ready must retry at once")
	}
}

// failed is retried only on an explicit request, never by the loop.
func TestDirectoryFailedRetriedOnlyOnRequest(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test"}
	site.SetSyncState("arca-test", remote.SyncFailed)
	h := newHarness(t, site, accA)
	clock := withClock(h)
	// Sign-in is an explicit request: it tries once. Make the hub refuse.
	site.SetHubUnknown(accA, "arca-test", true)
	_, done, _ := h.e.StartLogin(context.Background(), true)
	var inc *SyncIncompleteError
	if err := <-done; !errors.As(err, &inc) {
		t.Fatalf("failed delivery with a refusing hub: %v", err)
	}
	n := site.Count("exchange")
	for range 3 {
		if err := h.e.Sync(context.Background()); err != nil {
			t.Fatalf("loop with failed delivery: %v", err)
		}
	}
	if site.Count("exchange") != n {
		t.Fatal("the loop must not retry a failed delivery")
	}
	if c := companyView(t, h.e, "arca-test"); c.Enrolled || c.DirectoryState != remote.SyncFailed {
		t.Fatalf("view: %+v", c)
	}
	// The hub has the member after all: an explicit sync connects.
	site.SetHubUnknown(accA, "arca-test", false)
	clock.advance(forcedRetryGap + time.Second)
	if err := h.e.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := companyView(t, h.e, "arca-test"); !c.Enrolled {
		t.Fatalf("explicit sync must enroll: %+v", c)
	}
}

// An enrolled device keeps working while a later membership change (role)
// is still being delivered, and an unknown sync_state reads as absent.
func TestEnrolledDeviceSurvivesPendingAndUnknownState(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	h := newHarness(t, site, accA)
	h.login()
	site.SetSyncState("lumen", remote.SyncPending)
	if err := h.e.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := companyView(t, h.e, "lumen"); !c.Enrolled || c.DirectoryState != remote.SyncPending || h.companyFile(accA, "lumen") == nil {
		t.Fatalf("pending must not drop an enrolled device: %+v", c)
	}
	site.SetSyncState("lumen", "something_new")
	if err := h.e.Sync(context.Background()); err != nil {
		t.Fatalf("an unknown sync_state must not fail the list: %v", err)
	}
	if c := companyView(t, h.e, "lumen"); !c.Enrolled || c.DirectoryState != "" {
		t.Fatalf("unknown sync_state: %+v", c)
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

// A restart resumes a blocked company from the saved state: it does not try
// to enroll it, keeps the other company's device, and connects it once the
// site reports ready.
func TestBlockedCompanyAcrossRestart(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"arca-test", "lumen"}
	site.SetSyncState("arca-test", remote.SyncLinkRequired)
	site.SetHubUnknown(accA, "arca-test", true)
	h := newHarness(t, site, accA)
	h.login()
	exchanges := site.Count("exchange")

	again, err := New(Options{Layout: paths.New(h.root), Vault: h.vault, HTTP: site.Client(), Site: site.URL, Hostname: "test-host", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if c := companyView(t, again, "arca-test"); c.Enrolled || c.DirectoryState != remote.SyncLinkRequired {
		t.Fatalf("restored blocked company: %+v", c)
	}
	if err := again.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if site.Count("exchange") != exchanges || !companyView(t, again, "lumen").Enrolled {
		t.Fatalf("restart must neither enroll the blocked company nor drop the other: exchanges %d→%d", exchanges, site.Count("exchange"))
	}
	site.SetHubUnknown(accA, "arca-test", false)
	site.SetSyncState("arca-test", remote.SyncReady)
	if err := again.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !companyView(t, again, "arca-test").Enrolled {
		t.Fatal("resumed company must connect once ready")
	}
}
