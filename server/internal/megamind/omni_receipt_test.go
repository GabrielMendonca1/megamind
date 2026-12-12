//go:build testing

package megamind_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOmniConfirmedReadRedeliversUntilAcknowledged(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	two, _ := a.enrollLabeled(t, "Second device")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	a.tool(t, one, "send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "First", "request_id": requestIDOne})
	read := func(cursor string) map[string]any {
		return a.tool(t, two, "read", map[string]any{"session_id": sessionTwo, "cursor": cursor})
	}
	lost := read("")
	require.Len(t, lost["items"], 1)
	retry := read("")
	require.Equal(t, lost, retry)
	cursor := retry["cursor"].(string)
	require.NotEmpty(t, cursor)
	require.Equal(t, "invalid_request", a.toolError(t, one, "read", map[string]any{"session_id": sessionOne, "cursor": cursor}))
	require.Equal(t, "invalid_request", a.toolError(t, two, "read", map[string]any{"session_id": sessionTwo, "cursor": "a" + cursor}))
	require.Empty(t, read(cursor)["items"])
	require.Empty(t, read(cursor)["items"])
}

func TestOmniConfirmedReadDoesNotAckNewerRequestStatus(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	two, _ := a.enrollLabeled(t, "Second device")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	id := a.tool(t, one, "request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo, "title": "Task", "body": "Work", "request_id": requestIDOne})["id"]
	update := func(status string) {
		a.tool(t, two, "reply", map[string]any{"session_id": sessionTwo, "id": id, "status": status})
	}
	read := func() map[string]any {
		return a.tool(t, one, "read", map[string]any{"session_id": sessionOne, "cursor": ""})
	}
	ack := func(cursor any) {
		a.tool(t, one, "acknowledge", map[string]any{"session_id": sessionOne, "cursor": cursor})
	}
	update("accepted")
	first := read()
	require.Len(t, first["items"], 1)
	update("done")
	ack(first["cursor"])
	second := read()
	require.Len(t, second["items"], 1)
	require.Equal(t, "done", second["items"].([]any)[0].(map[string]any)["ask"].(map[string]any)["status"])
	ack(second["cursor"])
	ack(first["cursor"])
	require.Empty(t, read()["items"])
}

func TestOmniConfirmedReadAcknowledgesFullBatchOfUpdates(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	two, _ := a.enrollLabeled(t, "Second device")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	for i := range 50 {
		id := a.tool(t, one, "request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo, "title": "Task", "body": "Work",
			"request_id": fmt.Sprintf("c0ffee00-dead-4bee-8fed-%012d", i)})["id"]
		a.tool(t, two, "reply", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
		a.tool(t, two, "reply", map[string]any{"session_id": sessionTwo, "id": id, "status": "in_progress"})
	}
	first := a.tool(t, one, "read", map[string]any{"session_id": sessionOne, "cursor": ""})
	require.Len(t, first["items"], 50)
	cursor := first["cursor"].(string)
	require.Greater(t, len(cursor), 4096)
	acked := a.tool(t, one, "acknowledge", map[string]any{"session_id": sessionOne, "cursor": cursor})
	require.Len(t, acked["acknowledged"], 50)
	require.Empty(t, a.tool(t, one, "read", map[string]any{"session_id": sessionOne, "cursor": ""})["items"])
}

// Without cursor, read keeps the fcd7729 contract: only items, acknowledged by ID.
func TestOmniReadWithoutCursorAcknowledgesByID(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	two, _ := a.enrollLabeled(t, "Second device")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	id := a.tool(t, one, "request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo, "title": "Task", "body": "Work", "request_id": requestIDOne})["id"]
	read := func(token string, session string) map[string]any {
		return a.tool(t, token, "read", map[string]any{"session_id": session})
	}
	box := read(two, sessionTwo)
	require.Equal(t, []string{"items"}, slices.Collect(maps.Keys(box)))
	require.Len(t, box["items"], 1)
	require.Empty(t, read(two, sessionTwo)["items"])

	a.tool(t, two, "reply", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
	box = read(one, sessionOne)
	require.Equal(t, []string{"items"}, slices.Collect(maps.Keys(box)))
	require.Len(t, box["items"], 1)
	require.Empty(t, read(one, sessionOne)["items"])
}
