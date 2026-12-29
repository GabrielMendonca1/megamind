package engine

import (
	"context"
	"os"
	"testing"
	"time"
)

// A clock set while the Agent ran moves every birth ps tells, not whose child it is.
func TestHostKnowsItsAgentAfterTheClockMoved(t *testing.T) {
	root := agentIdentity{PID: 10, Birth: time.Unix(100, 0)}
	moved := func(context.Context, int) (processInfo, error) {
		return processInfo{parent: 1, birth: root.Birth.Add(11 * time.Second)}, nil
	}
	if !root.hosts(t.Context(), root, moved) {
		t.Fatal("its own Agent is a stranger")
	}
	for _, want := range []agentIdentity{{11, root.Birth}, {10, root.Birth.Add(time.Minute)}, {10, time.Time{}}} {
		if root.hosts(t.Context(), want, moved) {
			t.Fatalf("%v is not its Agent", want)
		}
	}
}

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
