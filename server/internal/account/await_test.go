package account

import (
	"context"
	"testing"
	"time"
)

// A write that lands while a waiter reads is not missed until the end of the
// wait, whichever read it lands in.
func TestAwaitSeesAWriteDuringItsRead(t *testing.T) {
	for during := 1; during <= 3; during++ {
		reads, written := 0, false
		ctx, cancel := context.WithCancel(t.Context())
		stop := time.AfterFunc(20*time.Second, cancel)
		await(ctx, "a test's key", time.Hour, func() bool {
			reads++
			seen := written // what this read finds
			if reads == during {
				written = true
				bus.wake("a test's key")
			} else if reads < during {
				bus.wake("a test's key") // something else, to have a next read
			}
			return seen
		})
		if ctx.Err() != nil {
			t.Errorf("the write during read %d was missed", during)
		}
		stop.Stop()
		cancel()
	}
}
