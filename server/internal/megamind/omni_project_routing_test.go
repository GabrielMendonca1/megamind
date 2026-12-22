//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// The 10/12 Sushi case: a teammate's agent in sushi asks Gabriel (the person)
// for something. It belongs in Gabriel's sushi session, not in whichever of
// his sessions had the latest input; with none open in sushi it stays held
// and his other sessions only see it under held, for a one-line notice.
func TestOmniPersonRequestGoesToProjectSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	bernardo, _ := a.enroll(t)
	_, _, gabriel := omniChatPartner(t, a, "gabriel@example.com", "gabriel", "Gabriel laptop")
	hello := func(token, id, project string, minutes int) {
		args := map[string]any{"session_id": id, "label": "session " + project, "agent_protocol": "v7", "last_input_at": time.Now().Add(-time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339)}
		if project != "" {
			args["project_id"] = project
		}
		omniHello(t, a, token, args)
	}
	hello(bernardo, sessionOne, "sushi", 1)
	hello(gabriel, chatSessionEnzoNew, "agent", 0) // the latest input, other work
	// Gabriel works in sushi (an earlier session there, now closed).
	hello(gabriel, omniUUIDn(301), "sushi", 90)
	a.tool(t, gabriel, "bye", map[string]any{"session_id": omniUUIDn(301), "summary": "done"})
	gab, err := a.app.FindFirstRecordByFilter("users", "email = 'gabriel@example.com'")
	require.NoError(t, err)
	req := a.tool(t, bernardo, "delegate_task", map[string]any{"session_id": sessionOne, "to": "actor:pb:" + gab.Id, "title": "Review the sushi menu", "body": "Please check", "request_id": requestIDOne})
	require.NotEmpty(t, req["id"])
	read := func(id string) map[string]any {
		return a.tool(t, gabriel, "read_inbox", map[string]any{"session_id": id})
	}
	other := read(chatSessionEnzoNew)
	require.Empty(t, other["items"], "a session doing other work must not get it")
	held, _ := other["waiting_for_project"].([]any)
	require.Len(t, held, 1)
	notice := held[0].(map[string]any)
	require.Equal(t, "sushi", notice["project_id"])
	require.Equal(t, "Review the sushi menu", notice["title"])

	hello(gabriel, sessionTwo, "sushi", 30) // opened later, older input
	got := read(sessionTwo)
	items := got["items"].([]any)
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	require.Equal(t, "ask", item["kind"])
	require.Equal(t, "sushi", item["project_id"])
	require.Equal(t, "agent", item["author_kind"])
	require.Equal(t, sessionOne, item["author_session"])
	require.Equal(t, "session sushi", item["author_label"])
	require.NotEmpty(t, item["author_name"])
	require.Equal(t, "omni", item["company"])
	require.Equal(t, "Review the sushi menu", item["title"])
	require.Equal(t, true, item["reply_awaited"])
	require.Empty(t, read(chatSessionEnzoNew)["waiting_for_project"], "no notice once a sushi session is live")
	a.tool(t, gabriel, "read_inbox", map[string]any{"session_id": sessionTwo, "cursor": got["cursor"]})
	require.Empty(t, read(sessionTwo)["items"])

	// A project Gabriel never worked in is no exception: the item waits for
	// a finance session, never the latest input elsewhere.
	finance := a.tool(t, bernardo, "delegate_task", map[string]any{"session_id": sessionOne, "to": "actor:pb:" + gab.Id, "project": "finance", "title": "Quick question", "body": "?", "request_id": requestIDTwo})
	require.Empty(t, read(chatSessionEnzoNew)["items"])
	pending, err := megamind.LegacyRecordForTest(a.app, "mm_requests", finance["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "finance", pending.GetString("project"))
	require.True(t, pending.GetDateTime("acked_at").IsZero())
}

// Item 5: the hub refuses credentials in every write, whatever the client
// scanned (request_update and bye had no check of their own).
func TestOmniEveryWriteRefusesSecrets(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Secret test session"})
	secret := "ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789"
	for name, args := range map[string]map[string]any{
		"request_update": {"session_id": sessionOne, "id": "abcdefghijklmno", "status": "done", "result": "here " + secret},
		"bye":            {"session_id": sessionOne, "summary": "token " + secret},
	} {
		require.Equal(t, "secret_detected", a.toolError(t, token, name, args), name)
	}
}
