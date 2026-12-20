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
	require.Equal(t, "invalid_request", a.toolError(t, owner, "set_space_work", map[string]any{"session_id": s}))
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
