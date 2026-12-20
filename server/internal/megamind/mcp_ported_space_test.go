//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// spaceSessions is read_space's list of the sessions linked to a Space.
func spaceSessions(t *testing.T, a *omniTestAPI, token, session, space string) []map[string]any {
	t.Helper()
	out := a.tool(t, token, "read_space", map[string]any{"session_id": session, "space": space})
	detail, _ := out["space"].(map[string]any)
	raw, _ := detail["sessions"].([]any)
	list := []map[string]any{}
	for _, r := range raw {
		list = append(list, r.(map[string]any))
	}
	return list
}

// A session linked to a Space publishes its goal and tasks there
// (set_space_work): only its own, only when linked, bounded and checked
// for secrets, the whole snapshot replaced; read_space lists the linked
// sessions' work to members only (never to outsiders, guests or in
// list_sessions); bye and leaving withdraw it; a hello re-checks
// membership; work expires with the heartbeats. (TestSpaceSessionsWorkAndLists)
func TestPortedSpaceSessionsWorkAndLists(t *testing.T) {
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	a, owner, member, outsider, sp1, _ := spaceSessionsFixture(t)
	mine, theirs, unlinked := uuid.NewString(), uuid.NewString(), uuid.NewString()
	a.tool(t, owner, "hello", spaceHello(mine, "alpha", map[string]any{"space_id": sp1, "branch": "feat/alpha"}))
	a.tool(t, member, "hello", spaceHello(theirs, "alpha", map[string]any{"space_id": sp1}))
	a.tool(t, owner, "hello", spaceHello(unlinked, "alpha", map[string]any{"branch": "feat/alpha"}))
	// set_space_work takes the whole snapshot: goal and tasks.
	work := func(token, session string, args map[string]any) map[string]any {
		call := map[string]any{"session_id": session, "goal": "", "tasks": []any{}}
		for k, v := range args {
			call[k] = v
		}
		return call
	}
	require.Equal(t, "space_required", a.toolError(t, owner, "set_space_work", work(owner, unlinked, map[string]any{"goal": "x"})))
	require.Equal(t, "forbidden", a.toolError(t, member, "set_space_work", work(member, mine, map[string]any{"goal": "x"})))
	require.Equal(t, "secret_detected", a.toolError(t, owner, "set_space_work", work(owner, mine, map[string]any{"goal": "token=ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"})))
	tooMany := make([]any, 11)
	for i := range tooMany {
		tooMany[i] = map[string]any{"title": "task", "state": "working"}
	}
	require.Equal(t, "invalid_request", a.toolError(t, owner, "set_space_work", work(owner, mine, map[string]any{"tasks": tooMany})))
	long := make([]rune, 281)
	for i := range long {
		long[i] = 'g'
	}
	require.Equal(t, "invalid_request", a.toolError(t, owner, "set_space_work", work(owner, mine, map[string]any{"goal": string(long)})))
	for _, bad := range []any{
		[]any{"plain string"},
		[]any{map[string]any{"title": "x", "state": "paused"}},
		[]any{map[string]any{"title": "", "state": "done"}},
		[]any{map[string]any{"title": "x", "state": "done", "extra": 1}},
	} {
		require.Equal(t, "invalid_request", a.toolError(t, owner, "set_space_work", work(owner, mine, map[string]any{"tasks": bad})), bad)
	}
	set := a.tool(t, owner, "set_space_work", work(owner, mine, map[string]any{"goal": "Ship login", "tasks": []any{
		map[string]any{"title": "tests", "state": "working"}, map[string]any{"title": " docs ", "state": "blocked"}}}))
	require.Equal(t, []any{map[string]any{"title": "tests", "state": "working"}, map[string]any{"title": "docs", "state": "blocked"}}, set["tasks"])
	a.tool(t, owner, "set_space_work", work(owner, mine, map[string]any{"goal": "Ship login v2"}))

	list := spaceSessions(t, a, member, theirs, sp1)
	require.Len(t, list, 2)
	byID := map[string]map[string]any{}
	for _, m := range list {
		byID[m["session_id"].(string)] = m
	}
	require.Equal(t, "Ship login v2", byID[mine]["goal"])
	require.Empty(t, byID[mine]["tasks"])
	require.NotContains(t, byID, unlinked)
	outsiderSession := uuid.NewString()
	a.tool(t, outsider, "hello", spaceHello(outsiderSession, "alpha", nil))
	require.Contains(t, []string{"space_forbidden", "forbidden", "not_found"}, a.toolError(t, outsider, "read_space", map[string]any{"session_id": outsiderSession, "space": sp1}))

	detail := omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+sp1, owner, nil), 200)
	require.Len(t, detail["sessions"], 2)
	res := a.request("GET", "/api/omni/person/spaces/"+sp1, outsider, nil)
	require.Contains(t, res.Header().Get("Megamind-Person-Features"), "space_sessions_v1")
	require.NotContains(t, omniJSON(t, res, 200), "sessions")
	pass := omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/passes", owner, map[string]any{"guest_name": "Guest", "ttl_hours": 1}), 201)
	guest := omniJSON(t, a.request("POST", "/api/omni/person/passes/exchange", "", map[string]any{"invite_token": pass["invite_token"]}), 200)["bearer"].(string)
	require.NotContains(t, omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+sp1, guest, nil), 200), "sessions")
	for _, p := range a.tool(t, owner, "list_sessions", map[string]any{"session_id": mine})["people"].([]any) {
		for _, s := range p.(map[string]any)["sessions"].([]any) {
			require.NotContains(t, s, "goal")
			require.NotContains(t, s, "space_id")
		}
	}

	a.tool(t, member, "set_space_work", work(member, theirs, map[string]any{"goal": "Review"}))
	a.tool(t, member, "bye", map[string]any{"session_id": theirs, "summary": "done"})
	agent, err := a.app.FindFirstRecordByData("mm_agents", "session_id", theirs)
	require.NoError(t, err)
	require.Contains(t, []string{"", "null"}, agent.GetString("work"))
	require.Len(t, spaceSessions(t, a, owner, mine, sp1), 1)
	require.Equal(t, "space_required", a.toolError(t, member, "set_space_work", work(member, theirs, map[string]any{"goal": "x"})))

	omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/join", member, nil), 200)
	a.tool(t, member, "hello", spaceHello(theirs, "alpha", map[string]any{"space_id": sp1}))
	a.tool(t, member, "set_space_work", work(member, theirs, map[string]any{"goal": "before leaving"}))
	omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/leave", member, nil), 200)
	require.Len(t, spaceSessions(t, a, owner, mine, sp1), 1)
	require.Equal(t, "space_forbidden", a.toolError(t, member, "set_space_work", work(member, theirs, map[string]any{"goal": "x"})))
	agent, err = a.app.FindFirstRecordByData("mm_agents", "session_id", theirs)
	require.NoError(t, err)
	require.Contains(t, []string{"", "null"}, agent.GetString("work"), "leaving withdraws the work")
	f := a.toolFailure(t, member, "hello", spaceHello(theirs, "alpha", map[string]any{"space_id": sp1}))
	require.Equal(t, "not_member", spaceFailureReason(f))
	a.tool(t, member, "hello", spaceHello(theirs, "alpha", nil))

	a.tool(t, owner, "hello", spaceHello(mine, "alpha", map[string]any{"idle": true}))
	list = spaceSessions(t, a, owner, unlinked, sp1)
	require.Equal(t, "Ship login v2", list[0]["goal"])
	omniChatAge(t, a, mine, 3*time.Minute)
	list = spaceSessions(t, a, owner, unlinked, sp1)
	require.Len(t, list, 1)
	require.Empty(t, list[0]["goal"])
}
