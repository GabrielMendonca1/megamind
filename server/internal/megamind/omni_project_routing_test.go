//go:build testing

package megamind_test

import (
	"testing"
	"time"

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
	req := a.tool(t, bernardo, "request_create", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + gab.Id, "title": "Review the sushi menu", "body": "Please check", "request_id": requestIDOne})
	require.NotEmpty(t, req["id"])
	read := func(id string) map[string]any {
		return a.tool(t, gabriel, "read", map[string]any{"session_id": id, "cursor": ""})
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
	a.tool(t, gabriel, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": got["cursor"]})
	require.Empty(t, read(sessionTwo)["items"])

	// A project Gabriel never worked in holds nothing back: the usual
	// election (latest input) takes it.
	finance := a.tool(t, bernardo, "request_create", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + gab.Id, "project_id": "finance", "title": "Quick question", "body": "?", "request_id": requestIDTwo})
	items = read(chatSessionEnzoNew)["items"].([]any)
	require.Len(t, items, 1)
	require.Equal(t, finance["id"], items[0].(map[string]any)["id"])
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

// The 15/12 incidents: teammates' agents DM Gabriel (the person) from a
// project he never worked in, and from a session without a project. With
// MEGAMIND_PERSON_INBOX_FIRST neither may land in his unrelated session with
// the latest input; both stay in his inbox. A session in the same project, or
// one pinned "receive here", still takes such a DM.
func TestOmniPersonInboxFirstKeepsOthersDMsOutOfUnrelatedSessions(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_PERSON_INBOX_FIRST", "1")
	a := newOmniTestAPI(t)
	danilo, _ := a.enroll(t)
	_, _, gabriel := omniChatPartner(t, a, "gabriel@example.com", "gabriel", "Gabriel laptop")
	hello := func(token, id, project string, minutes int, pin bool) {
		omniHello(t, a, token, map[string]any{"session_id": id, "label": "session " + project, "project_id": project, "agent_protocol": "v7", "inbox_pin": pin,
			"last_input_at": time.Now().Add(-time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339)})
	}
	read := func(id string) []any {
		items, _ := a.tool(t, gabriel, "read", map[string]any{"session_id": id, "cursor": ""})["items"].([]any)
		return items
	}
	hello(danilo, sessionOne, "frio-gostoso", 1, false)
	hello(danilo, omniUUIDn(402), "unscoped", 1, false)
	hello(gabriel, chatSessionEnzoNew, "milcent-agent", 0, false)

	a.tool(t, danilo, "send", map[string]any{"session_id": sessionOne, "to": "@gabriel", "body": "Teknisa PDF", "request_id": requestIDOne})
	a.tool(t, danilo, "send", map[string]any{"session_id": omniUUIDn(402), "to": "@gabriel", "body": "Tron layout is public", "request_id": requestIDTwo})
	require.Empty(t, read(chatSessionEnzoNew), "other people's DMs must not enter an unrelated session")

	// A session in the same project takes the project DM, not the unscoped one.
	hello(gabriel, sessionTwo, "frio-gostoso", 30, false)
	got := read(sessionTwo)
	require.Len(t, got, 1)
	require.Contains(t, got[0].(map[string]any)["body"], "Teknisa")
	require.Empty(t, read(chatSessionEnzoNew))

	// A pinned "receive here" session takes the remaining one.
	hello(gabriel, chatSessionEnzoOld, "inbox", 60, true)
	got = read(chatSessionEnzoOld)
	require.Len(t, got, 1)
	require.Contains(t, got[0].(map[string]any)["body"], "Tron")
}
