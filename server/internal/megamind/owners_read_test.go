//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// With OWNERS_READ_SESSIONS the owners of a company read each other's
// conversations, and nothing else: no control, no private sessions, and
// nobody who is not an owner.
func TestOwnersReadSessions(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	ana, _ := a.enroll(t)
	bobUser, _, bob := omniChatPartner(t, a, "bob@example.com", "bob", "Bob laptop")
	carlUser, _, carl := omniChatPartner(t, a, "carl@example.com", "carl", "Carl laptop")
	setMember(t, a, a.user, "owner", true)
	setMember(t, a, bobUser, "owner", true)
	setMember(t, a, carlUser, "creator", true)
	omniHello(t, a, ana, map[string]any{"session_id": sessionOne, "label": "Ana at work", "project_id": "mainframe"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Bob at work"})
	omniHello(t, a, carl, map[string]any{"session_id": coreSessionMate, "label": "Carl at work"})
	read := map[string]any{"session": sessionOne, "view": "transcript"}
	refused := func(token, session string, args map[string]any) {
		t.Helper()
		call := map[string]any{"session_id": session}
		for k, v := range args {
			call[k] = v
		}
		require.Equal(t, "not_your_session", a.toolError(t, token, "read_session", call))
	}
	refused(bob, sessionTwo, read) // off unless the operator says so

	t.Setenv("OMNI_OWNERS_READ_SESSIONS", "1")
	refused(carl, coreSessionMate, read)
	refused(bob, sessionTwo, map[string]any{"session": coreSessionMate, "view": "transcript"})
	for tool, args := range map[string]map[string]any{"stop_session": {}, "steer_session": {"input": "x"}} {
		args["session_id"], args["session"] = sessionTwo, sessionOne
		require.Equal(t, "not_your_session", a.toolError(t, bob, tool, args))
	}

	// Ana's computer answers by itself, whoever of the owners asked.
	answer := func(token, session, id string) map[string]any {
		return a.tool(t, token, "command_result", map[string]any{"session_id": session, "command_id": id, "ok": true,
			"transcript": []any{map[string]any{"role": "assistant", "at": time.Now().UTC().Format(time.RFC3339), "text": "Migrated the login"}}})
	}
	got, wait := a.heldCall(t, bob, sessionTwo, "read_session", read)
	id := pendingCommand(t, a, sessionOne, "")
	require.Empty(t, pageItems(a.inbox(t, carl, coreSessionMate)))
	require.Equal(t, "not_found", a.toolError(t, carl, "command_result", map[string]any{"session_id": coreSessionMate, "command_id": id, "ok": false}))
	page := a.inbox(t, ana, sessionOne)
	control := pageItems(page)[0]
	require.Equal(t, "transcript", control["action"])
	require.Equal(t, bobUser.Id, control["from_owner_id"])
	require.NotEqual(t, true, control["from_self"])
	require.NotContains(t, control, "owner")
	answer(ana, sessionOne, id)
	payload := omniToolPayload(t, <-got)
	wait()
	require.Equal(t, "Migrated the login", payload["items"].([]any)[0].(map[string]any)["text"], payload)
	require.NotContains(t, payload["session"], "cwd")
	audit, err := a.app.FindFirstRecordByFilter("mm_operator_audit", "actor = {:b} && action = 'read_session' && ok = true", dbx.Params{"b": bobUser.Id})
	require.NoError(t, err)
	require.Equal(t, sessionOne, audit.GetString("target_session"))
	require.Equal(t, sessionTwo, audit.GetString("via_session"))

	// Who stops being an owner loses also what they had asked for.
	again := func() map[string]any {
		return a.tool(t, bob, "wait_for", map[string]any{"session_id": sessionTwo, "ids": []any{id}, "timeout_s": 0})["ready"].([]any)[0].(map[string]any)
	}
	require.Equal(t, "done", again()["state"])
	setMember(t, a, bobUser, "creator", true)
	require.Equal(t, "forbidden", again()["state"])
	refused(bob, sessionTwo, read)
	setMember(t, a, bobUser, "owner", true)

	// What the owner keeps private stays so.
	set := func(query string, p dbx.Params) {
		_, err := a.app.DB().NewQuery(query).Bind(p).Execute()
		require.NoError(t, err)
	}
	set("UPDATE mm_projects SET private_owner = {:u} WHERE key = 'mainframe'", dbx.Params{"u": a.user.Id})
	refused(bob, sessionTwo, read)
	set("UPDATE mm_projects SET private_owner = '' WHERE key = 'mainframe'", nil)
	set("UPDATE mm_agents SET hidden = 1 WHERE session_id = {:s}", dbx.Params{"s": sessionOne})
	require.Equal(t, "unknown_session", a.toolError(t, bob, "read_session", map[string]any{"session_id": sessionTwo, "session": sessionOne, "view": "transcript"}))
}
