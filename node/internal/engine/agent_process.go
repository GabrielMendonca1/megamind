package engine

import (
	"context"
	"math"
	"time"
)

type processInfo struct {
	parent int
	birth  time.Time
}

type processLookup func(context.Context, int) (processInfo, error)

// hosts is ownsProcess for the host of root, which began it and has not reaped
// it: the number can be nobody else's. Its birth is not asked again, because ps on
// Linux counts it from the clock, and a computer that slept sets its clock.
func (root agentIdentity) hosts(ctx context.Context, want agentIdentity, lookup processLookup) bool {
	return root.matches(want) || root.ownsProcess(ctx, want, lookup)
}

// ownsProcess checks the reported birth at the leaf, then follows live PPIDs
// to the exact launch identity captured by the host. A newer parent cannot be
// the process that created its child (notably, Windows keeps stale PPIDs).
func (root agentIdentity) ownsProcess(ctx context.Context, want agentIdentity, lookup processLookup) bool {
	if want.PID <= 0 || want.PID > math.MaxInt32 || want.Birth.IsZero() {
		return false
	}
	pid := want.PID
	var childBirth time.Time
	for depth := 0; depth < 128 && pid > 0 && ctx.Err() == nil; depth++ {
		info, err := lookup(ctx, pid)
		if err != nil || info.birth.IsZero() || (!childBirth.IsZero() && info.birth.After(childBirth)) {
			return false
		}
		if depth == 0 && !(agentIdentity{PID: pid, Birth: info.birth}).matches(want) {
			return false
		}
		if pid == root.PID {
			return root.Birth.Equal(info.birth)
		}
		if info.birth.Before(root.Birth) || info.parent == pid {
			return false
		}
		pid, childBirth = info.parent, info.birth
	}
	return false
}
