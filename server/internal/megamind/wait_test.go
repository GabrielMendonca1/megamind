//go:build testing

package megamind

import (
	"testing"
)

// A write that lands while a waiter reads wakes it. The wait is shorter than
// the time between reads without a wake, so only the wake can end it well.
func TestAWriteDuringAReadWakesTheWaiter(t *testing.T) {
	c, err := Open(t.TempDir(), Settings{Slug: "omni", Name: "Omni", URL: "https://mainframe.example"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	app := c.app
	device, err := newRecord(app, "mm_devices")
	if err != nil {
		t.Fatal(err)
	}
	device.Id = "waitingdevice01"
	s := omniScope{app: app, device: device}
	wait := int(omniIdlePollStep.Seconds()) - 1
	for during := 1; during <= 3; during++ {
		reads, written := 0, false
		if !s.waitUntil(wait, func() bool {
			reads++
			seen := written // what this read finds
			if reads <= during {
				written = reads == during
				eventAppend(app, itemEvent{Hint: "test"})
			}
			return seen
		}) {
			t.Errorf("the write during read %d was missed", during)
		}
	}
}
