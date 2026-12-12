package main

import (
	"context"
	"sync"
)

const maxHubCalls = 32
const maxGrantCalls = 4
const aggregateMaxBytes = 2 << 20

// Shares one concurrency budget across all relays for a grant.
type grantHubBudget struct {
	mu      sync.Mutex
	active  map[string]int
	changed map[string]chan struct{}
}

func (l *grantHubBudget) take(grant string, want int) (int, func()) {
	l.mu.Lock()
	if l.active == nil {
		l.active = map[string]int{}
	}
	n := min(want, maxGrantCalls-l.active[grant])
	if n > 0 {
		l.active[grant] += n
	}
	l.mu.Unlock()
	return n, func() {
		if n == 0 {
			return
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if c := l.changed[grant]; c != nil {
			close(c)
			delete(l.changed, grant)
		}
		l.active[grant] -= n
		if l.active[grant] == 0 {
			delete(l.active, grant)
		}
	}
}

// waitTake waits for capacity in this grant without holding a global slot.
func (l *grantHubBudget) waitTake(ctx context.Context, grant string) (func(), bool) {
	for ctx.Err() == nil {
		l.mu.Lock()
		var changed chan struct{}
		if l.active[grant] >= maxGrantCalls {
			if l.changed == nil {
				l.changed = map[string]chan struct{}{}
			}
			changed = l.changed[grant]
			if changed == nil {
				changed = make(chan struct{})
				l.changed[grant] = changed
			}
		}
		l.mu.Unlock()
		if changed == nil {
			if n, release := l.take(grant, 1); n != 0 {
				return release, true
			}
			continue
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, false
		}
	}
	return nil, false
}
