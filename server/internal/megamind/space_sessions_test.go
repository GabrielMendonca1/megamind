//go:build testing

package megamind_test

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func spaceSessionsFixture(t *testing.T) (a *omniTestAPI, owner, member, outsider, sp1, sp2 string) {
	t.Helper()
	t.Setenv("MEGAMIND_PROJECTS_V1", "1")
	a = newOmniTestAPI(t)
	owner, _ = a.enroll(t)
	_, _, member = omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo Mac")
	_, _, outsider = omniChatPartner(t, a, "outsider@example.com", "outsider", "Outsider Mac")
	projects, err := a.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	for _, key := range []string{"alpha", "beta"} {
		p := core.NewRecord(projects)
		p.Set("key", key)
		p.Set("title", key)
		p.Set("status", "active")
		p.Set("synced_at", time.Now())
		require.NoError(t, a.app.Save(p))
	}
	sp1 = omniJSON(t, a.request("POST", "/api/omni/person/spaces", owner, map[string]any{"project": "alpha", "name": "Alpha", "branch": "feat/alpha"}), 200)["id"].(string)
	sp2 = omniJSON(t, a.request("POST", "/api/omni/person/spaces", owner, map[string]any{"project": "beta", "name": "Beta", "branch": "main"}), 200)["id"].(string)
	omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/join", member, nil), 200)
	return
}

func spaceHello(session, project string, extra map[string]any) map[string]any {
	args := map[string]any{"session_id": session, "project_id": project, "harness": "pi", "label": "space session test"}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

func spaceFailureReason(f map[string]any) string {
	d, _ := f["detail"].(map[string]any)
	r, _ := d["reason"].(string)
	return r
}

func TestSpaceSessionsHelloLinksAndLocks(t *testing.T) {
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	a, owner, member, outsider, sp1, sp2 := spaceSessionsFixture(t)

	s1 := uuid.NewString()
	out := a.tool(t, owner, "hello", spaceHello(s1, "alpha", map[string]any{"space_id": sp1, "branch": "main"}))
	require.Contains(t, out["features"], "space_sessions_v1")
	session := out["session"].(map[string]any)
	require.Equal(t, sp1, session["space_id"])
	require.Equal(t, "branch_mismatch", session["space_warning"], "a divergent branch only warns")

	// A later hello without space_id keeps the stored Space; the same one is fine.
	require.Equal(t, sp1, a.tool(t, owner, "hello", spaceHello(s1, "alpha", nil))["session"].(map[string]any)["space_id"])
	a.tool(t, owner, "hello", spaceHello(s1, "alpha", map[string]any{"space_id": "omni:" + sp1}))

	// The Space is fixed for the session.
	f := a.toolFailure(t, owner, "hello", spaceHello(s1, "beta", map[string]any{"space_id": sp2}))
	require.Equal(t, "space_locked", f["code"])
	agent, err := a.app.FindFirstRecordByData("mm_agents", "session_id", s1)
	require.NoError(t, err)
	require.Equal(t, sp1, agent.GetString("space"))
	require.Equal(t, "alpha", agent.GetString("project"), "a refused hello writes nothing")

	// Validation: membership, project, company prefix, existence.
	for _, c := range []struct {
		token, project, space, reason string
	}{
		{outsider, "alpha", sp1, "not_member"},
		{member, "beta", sp1, "project_mismatch"},
		{member, "beta", sp2, "not_member"},
		{owner, "alpha", "arca:" + sp1, "not_member"},
		{owner, "alpha", "zzzzzzzzzzzzzzz", "not_member"},
	} {
		f := a.toolFailure(t, c.token, "hello", spaceHello(uuid.NewString(), c.project, map[string]any{"space_id": c.space}))
		require.Equal(t, "space_forbidden", f["code"], c)
		require.Equal(t, c.reason, spaceFailureReason(f), c)
	}
	require.Equal(t, "invalid_request", a.toolError(t, owner, "hello", spaceHello(uuid.NewString(), "alpha", map[string]any{"space_id": "../x"})))

	// Without space_id nothing is inferred from project or branch.
	s2 := uuid.NewString()
	require.NotContains(t, a.tool(t, owner, "hello", spaceHello(s2, "alpha", map[string]any{"branch": "feat/alpha"}))["session"], "space_id")
	agent, err = a.app.FindFirstRecordByData("mm_agents", "session_id", s2)
	require.NoError(t, err)
	require.Empty(t, agent.GetString("space"))
}

func TestSpaceSessionsWorkAndLists(t *testing.T) {
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	a, owner, member, outsider, sp1, _ := spaceSessionsFixture(t)
	mine, theirs, unlinked := uuid.NewString(), uuid.NewString(), uuid.NewString()
	a.tool(t, owner, "hello", spaceHello(mine, "alpha", map[string]any{"space_id": sp1, "branch": "feat/alpha"}))
	a.tool(t, member, "hello", spaceHello(theirs, "alpha", map[string]any{"space_id": sp1}))
	a.tool(t, owner, "hello", spaceHello(unlinked, "alpha", map[string]any{"branch": "feat/alpha"}))

	require.Equal(t, "space_required", a.toolError(t, owner, "space_work", map[string]any{"session_id": unlinked, "goal": "x"}))
	require.Equal(t, "forbidden", a.toolError(t, member, "space_work", map[string]any{"session_id": mine, "goal": "x"}))
	require.Equal(t, "secret_detected", a.toolError(t, owner, "space_work", map[string]any{"session_id": mine, "goal": "token=ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"}))
	tooMany := make([]any, 11)
	for i := range tooMany {
		tooMany[i] = map[string]any{"title": "task", "state": "working"}
	}
	require.Equal(t, "invalid_request", a.toolError(t, owner, "space_work", map[string]any{"session_id": mine, "tasks": tooMany}))
	long := make([]rune, 281)
	for i := range long {
		long[i] = 'g'
	}
	require.Equal(t, "invalid_request", a.toolError(t, owner, "space_work", map[string]any{"session_id": mine, "goal": string(long)}))

	for _, bad := range []any{
		[]any{"plain string"},
		[]any{map[string]any{"title": "x", "state": "paused"}},
		[]any{map[string]any{"title": "", "state": "done"}},
		[]any{map[string]any{"title": "x", "state": "done", "extra": 1}},
	} {
		require.Equal(t, "invalid_request", a.toolError(t, owner, "space_work", map[string]any{"session_id": mine, "tasks": bad}), bad)
	}
	set := a.tool(t, owner, "space_work", map[string]any{"session_id": mine, "goal": "Ship login", "tasks": []any{
		map[string]any{"title": "tests", "state": "working"}, map[string]any{"title": " docs ", "state": "blocked"}}})
	require.Equal(t, []any{map[string]any{"title": "tests", "state": "working"}, map[string]any{"title": "docs", "state": "blocked"}}, set["tasks"])
	// The whole snapshot is replaced.
	a.tool(t, owner, "space_work", map[string]any{"session_id": mine, "goal": "Ship login v2"})

	require.Equal(t, "space_required", a.toolError(t, owner, "space_work_list", map[string]any{"session_id": unlinked}))
	// Default: the caller session's own Space.
	list := a.tool(t, member, "space_work_list", map[string]any{"session_id": theirs})["sessions"].([]any)
	require.Len(t, a.tool(t, owner, "space_work_list", map[string]any{"session_id": unlinked, "space_id": sp1})["sessions"], 2)
	require.Len(t, list, 2)
	byID := map[string]map[string]any{}
	for _, item := range list {
		m := item.(map[string]any)
		byID[m["session_id"].(string)] = m
		require.ElementsMatch(t, []string{"session_id", "label", "harness", "owner_name", "last_seen", "goal", "tasks"}, mapKeys(m))
	}
	require.Equal(t, "Ship login v2", byID[mine]["goal"])
	require.Equal(t, []any{}, byID[mine]["tasks"])
	require.NotContains(t, byID, unlinked)

	outsiderSession := uuid.NewString()
	a.tool(t, outsider, "hello", spaceHello(outsiderSession, "alpha", nil))
	f := a.toolFailure(t, outsider, "space_work_list", map[string]any{"session_id": outsiderSession, "space_id": sp1})
	require.Equal(t, "space_forbidden", f["code"])

	// Person API: members get sessions; agents only by exact link.
	detail := omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+sp1, owner, nil), 200)
	require.Len(t, detail["sessions"], 2)
	agents := []string{}
	for _, m := range detail["members"].([]any) {
		for _, s := range m.(map[string]any)["agents"].([]any) {
			agents = append(agents, s.(map[string]any)["session_id"].(string))
		}
	}
	require.ElementsMatch(t, []string{mine, theirs}, agents, "the unlinked session on the same project/branch is not a Space agent")
	a.tool(t, owner, "hello", spaceHello(mine, "alpha", map[string]any{"note": "private note"}))
	notes := func(token string) []string {
		out := []string{}
		for _, m := range omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+sp1, token, nil), 200)["members"].([]any) {
			for _, s := range m.(map[string]any)["agents"].([]any) {
				out = append(out, s.(map[string]any)["note"].(string))
			}
		}
		return out
	}
	require.Contains(t, notes(owner), "private note")
	require.NotContains(t, notes(outsider), "private note", "non-members never see session notes")
	res := a.request("GET", "/api/omni/person/spaces/"+sp1, outsider, nil)
	require.Contains(t, res.Header().Get("Megamind-Person-Features"), "space_sessions_v1")
	require.NotContains(t, omniJSON(t, res, 200), "sessions")
	for _, item := range omniJSON(t, a.request("GET", "/api/omni/person/spaces", owner, nil), 200)["items"].([]any) {
		require.NotContains(t, item, "sessions")
	}

	// Guests (Space Pass) never see sessions.
	pass := omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/passes", owner, map[string]any{"guest_name": "Guest", "ttl_hours": 1}), 201)
	guest := omniJSON(t, a.request("POST", "/api/omni/person/passes/exchange", "", map[string]any{"invite_token": pass["invite_token"]}), 200)["bearer"].(string)
	require.NotContains(t, omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+sp1, guest, nil), 200), "sessions")
	require.NotContains(t, notes(guest), "private note", "guests never see session notes")

	// who does not carry Space data.
	who := a.tool(t, owner, "who", map[string]any{})
	for _, p := range who["people"].([]any) {
		for _, s := range p.(map[string]any)["sessions"].([]any) {
			require.NotContains(t, s, "goal")
			require.NotContains(t, s, "space_id")
		}
	}

	// bye clears the work and the session leaves the list.
	a.tool(t, member, "space_work", map[string]any{"session_id": theirs, "goal": "Review"})
	a.tool(t, member, "bye", map[string]any{"session_id": theirs, "summary": "done"})
	agent, err := a.app.FindFirstRecordByData("mm_agents", "session_id", theirs)
	require.NoError(t, err)
	require.Contains(t, []string{"", "null"}, agent.GetString("work"))
	list = a.tool(t, owner, "space_work_list", map[string]any{"session_id": mine})["sessions"].([]any)
	require.Len(t, list, 1)
	require.Equal(t, "space_required", a.toolError(t, member, "space_work", map[string]any{"session_id": theirs, "goal": "x"}))

	// A member who leaves stops showing up and cannot publish.
	omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/join", member, nil), 200)
	a.tool(t, member, "hello", spaceHello(theirs, "alpha", map[string]any{"space_id": sp1}))
	a.tool(t, member, "space_work", map[string]any{"session_id": theirs, "goal": "before leaving"})
	omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/leave", member, nil), 200)
	require.Len(t, a.tool(t, owner, "space_work_list", map[string]any{"session_id": mine})["sessions"], 1)
	require.Equal(t, "space_forbidden", a.toolError(t, member, "space_work", map[string]any{"session_id": theirs, "goal": "x"}))
	agent, err = a.app.FindFirstRecordByData("mm_agents", "session_id", theirs)
	require.NoError(t, err)
	require.Contains(t, []string{"", "null"}, agent.GetString("work"), "leaving withdraws the work")
	// Every hello re-checks membership: the linked hello is refused, the plain one keeps the session alive.
	f = a.toolFailure(t, member, "hello", spaceHello(theirs, "alpha", map[string]any{"space_id": sp1}))
	require.Equal(t, "not_member", spaceFailureReason(f))
	a.tool(t, member, "hello", spaceHello(theirs, "alpha", nil))

	// The work expires when heartbeats stop, before an idle session ages out.
	a.tool(t, owner, "hello", spaceHello(mine, "alpha", map[string]any{"idle": true}))
	list = a.tool(t, owner, "space_work_list", map[string]any{"session_id": unlinked, "space_id": sp1})["sessions"].([]any)
	require.Equal(t, "Ship login v2", list[0].(map[string]any)["goal"])
	omniChatAge(t, a, mine, 3*time.Minute)
	list = a.tool(t, owner, "space_work_list", map[string]any{"session_id": unlinked, "space_id": sp1})["sessions"].([]any)
	require.Len(t, list, 1)
	require.Equal(t, "", list[0].(map[string]any)["goal"])
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestSpaceSessionsOffByDefault(t *testing.T) {
	a, owner, _, _, sp1, _ := spaceSessionsFixture(t)
	s := uuid.NewString()
	out := a.tool(t, owner, "hello", spaceHello(s, "alpha", nil))
	require.NotContains(t, out["features"], "space_sessions_v1")
	require.Equal(t, "invalid_request", a.toolError(t, owner, "hello", spaceHello(s, "alpha", map[string]any{"space_id": sp1})))
	require.Equal(t, "invalid_request", a.toolError(t, owner, "space_work", map[string]any{"session_id": s}))
	tools := omniJSON(t, a.request("POST", "/api/omni/mcp", owner, omniRPCBody("tools/list", nil)), 200)["result"].(map[string]any)["tools"].([]any)
	for _, tool := range tools {
		m := tool.(map[string]any)
		require.NotContains(t, []string{"space_work", "space_work_list"}, m["name"])
		if m["name"] == "hello" {
			require.NotContains(t, m["inputSchema"].(map[string]any)["properties"], "space_id")
		}
	}
	res := a.request("GET", "/api/omni/person/spaces/"+sp1, owner, nil)
	require.NotContains(t, res.Header().Get("Megamind-Person-Features"), "space_sessions_v1")
	require.NotContains(t, omniJSON(t, res, 200), "sessions")
}

func TestSpaceSessionsListedWhenEnabled(t *testing.T) {
	t.Setenv("MEGAMIND_SPACE_SESSIONS_OMNI", "1")
	a, owner, _, _, _, _ := spaceSessionsFixture(t)
	tools := omniJSON(t, a.request("POST", "/api/omni/mcp", owner, omniRPCBody("tools/list", nil)), 200)["result"].(map[string]any)["tools"].([]any)
	names := []string{}
	for _, tool := range tools {
		m := tool.(map[string]any)
		names = append(names, m["name"].(string))
		if m["name"] == "hello" {
			require.Contains(t, m["inputSchema"].(map[string]any)["properties"], "space_id")
		}
	}
	require.Contains(t, names, "space_work")
	require.Contains(t, names, "space_work_list")
}

func TestSpaceListLastActive(t *testing.T) {
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	a, owner, member, _, sp1, sp2 := spaceSessionsFixture(t)
	active := func(id string) time.Time {
		at, err := time.Parse(time.RFC3339, omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+id, owner, nil), 200)["last_active_at"].(string))
		require.NoError(t, err)
		return at
	}
	created := active(sp2)
	require.False(t, created.IsZero())
	stale := time.Now().Add(-10 * 24 * time.Hour)
	// created is an autodate: only SQL can move it back.
	_, err := a.app.DB().NewQuery("UPDATE mm_spaces SET created = {:at}").Bind(dbx.Params{"at": stale.UTC().Format("2006-01-02 15:04:05.000Z")}).Execute()
	require.NoError(t, err)
	require.WithinDuration(t, stale, active(sp2), 2*time.Second)

	// A message in its conversation counts as use.
	omniJSON(t, a.request("POST", "/api/omni/person/messages", member, map[string]any{"to": "space:" + sp1, "body": "still here"}), 200)
	require.WithinDuration(t, time.Now(), active(sp1), time.Minute)
	require.WithinDuration(t, stale, active(sp2), 2*time.Second)

	// So does a session linked to it.
	a.tool(t, owner, "hello", spaceHello(uuid.NewString(), "beta", map[string]any{"space_id": sp2}))
	require.WithinDuration(t, time.Now(), active(sp2), time.Minute)
	items := omniJSON(t, a.request("GET", "/api/omni/person/spaces", owner, nil), 200)["items"].([]any)
	for _, it := range items {
		require.NotEmpty(t, it.(map[string]any)["last_active_at"])
	}
}
