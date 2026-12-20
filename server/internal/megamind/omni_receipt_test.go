//go:build testing

package megamind_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOmniConfirmedReadRedeliversUntilAcknowledged(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	two, _ := a.enrollLabeled(t, "Second device")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	a.tool(t, one, "send_message", map[string]any{"session_id": sessionOne, "to": sessionTwo, "body": "First", "request_id": requestIDOne})
	read := func(cursor string) map[string]any {
		return a.tool(t, two, "read_inbox", map[string]any{"session_id": sessionTwo, "cursor": cursor})
	}
	lost := read("")
	require.Len(t, lost["items"], 1)
	retry := read("")
	require.Equal(t, lost, retry)
	cursor := retry["cursor"].(string)
	require.NotEmpty(t, cursor)
	require.Equal(t, "invalid_request", a.toolError(t, one, "read_inbox", map[string]any{"session_id": sessionOne, "cursor": cursor}))
	require.Equal(t, "invalid_request", a.toolError(t, two, "read_inbox", map[string]any{"session_id": sessionTwo, "cursor": "a" + cursor}))
	require.Empty(t, read(cursor)["items"])
	require.Empty(t, read(cursor)["items"])
}

func TestOmniConfirmedReadDoesNotAckNewerRequestStatus(t *testing.T) {
	a := newOmniTestAPI(t)
	one, _ := a.enroll(t)
	two, _ := a.enrollLabeled(t, "Second device")
	omniHello(t, a, one, map[string]any{"session_id": sessionOne, "label": "First session"})
	omniHello(t, a, two, map[string]any{"session_id": sessionTwo, "label": "Second session"})
	id := a.tool(t, one, "delegate_task", map[string]any{"session_id": sessionOne, "to": sessionTwo, "title": "Task", "body": "Work", "request_id": requestIDOne})["id"]
	update := func(status string) {
		a.tool(t, two, "reply_request", map[string]any{"session_id": sessionTwo, "id": id, "status": status})
	}
	read := func() map[string]any {
		return a.tool(t, one, "read_inbox", map[string]any{"session_id": sessionOne})
	}
	ack := func(cursor any) {
		a.tool(t, one, "read_inbox", map[string]any{"session_id": sessionOne, "cursor": cursor})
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
