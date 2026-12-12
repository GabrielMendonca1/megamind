package engine

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestAgentOwnsReportedProcess(t *testing.T) {
	start := time.Unix(100, 0)
	root := agentIdentity{PID: 10, Birth: start}
	childBirth := start.Add(time.Minute) // outside the root's birth tolerance
	for _, tc := range []struct {
		name                   string
		want                   agentIdentity
		rootBirth, parentBirth time.Time
		ok                     bool
	}{
		{"launch pid", root, start, start, true},
		{"grandchild", agentIdentity{12, childBirth}, start, start, true},
		{"wrong reported birth", agentIdentity{12, start}, start, start, false},
		{"missing parent", agentIdentity{12, childBirth}, start, time.Time{}, false},
		{"reused parent pid", agentIdentity{12, childBirth}, start, childBirth.Add(time.Second), false},
		{"reused launch pid", agentIdentity{12, childBirth}, start.Add(time.Second), start.Add(time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := map[int]processInfo{10: {1, tc.rootBirth}, 11: {10, tc.parentBirth}, 12: {11, childBirth}}
			lookup := func(_ context.Context, pid int) (processInfo, error) {
				if info := table[pid]; !info.birth.IsZero() {
					return info, nil
				}
				return processInfo{}, os.ErrProcessDone
			}
			if got := root.ownsProcess(context.Background(), tc.want, lookup); got != tc.ok {
				t.Fatalf("ownsProcess = %v, want %v", got, tc.ok)
			}
		})
	}
}
