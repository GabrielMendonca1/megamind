//go:build testing

package megamind

import (
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// A burst of writes must not turn into one probe per write: after the prompt
// debounced probe, wake-driven probes keep omniWakeMinGap between them.
func TestOmniWaitCoalescesWrites(t *testing.T) {
	app := StateForTest(core.NewBaseApp(core.BaseAppConfig{DataDir: t.TempDir()}), "omni")
	var probes atomic.Int32
	first := make(chan struct{})
	done := make(chan struct{})
	const window = 600 * time.Millisecond
	go func() {
		defer close(done)
		start := time.Now()
		probe := func() bool {
			if probes.Add(1) == 1 {
				close(first)
			}
			return false
		}
		probe()
		// The idle poll is past the deadline, so only wakes and the deadline probe.
		omniWaitWake(app, eventsChanged(app), start.Add(time.Minute), start.Add(window), nil, probe)
	}()
	<-first
	for range 20 {
		eventsWake(app)
		time.Sleep(10 * time.Millisecond)
	}
	<-done
	// First probe, the debounced one, at most window/omniWakeMinGap more for
	// the rest of the burst, and the final one at the deadline.
	got := probes.Load()
	require.GreaterOrEqual(t, got, int32(3))
	require.LessOrEqual(t, got, int32(3+window/omniWakeMinGap))
}

// A write that lands right after a probe read its rows must still wake the
// waiter promptly instead of waiting for the idle poll.
func TestOmniWaitKeepsWakeDuringProbe(t *testing.T) {
	app := StateForTest(core.NewBaseApp(core.BaseAppConfig{DataDir: t.TempDir()}), "omni")
	var ready atomic.Bool
	start := time.Now()
	probes := 0
	ok := omniWaitWake(app, eventsChanged(app), start.Add(50*time.Millisecond), start.Add(4*time.Second), nil, func() bool {
		probes++
		was := ready.Load()
		if probes == 1 {
			// The write commits after this probe looked.
			ready.Store(true)
			eventsWake(app)
		}
		return was
	})
	require.True(t, ok)
	require.Less(t, time.Since(start), time.Second)
}

func TestOmniHeldWaitGlobalCap(t *testing.T) {
	releases := make([]func(), 0, omniHeldGlobal)
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for i := range omniHeldGlobal {
		release := omniAcquireHold(strconv.Itoa(i))
		require.NotNil(t, release)
		releases = append(releases, release)
	}
	require.Nil(t, omniAcquireHold("overflow"))
	releases[len(releases)-1]()
	releases = releases[:len(releases)-1]
	release := omniAcquireHold("overflow")
	require.NotNil(t, release)
	release()
}
