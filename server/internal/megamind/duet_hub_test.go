//go:build testing

package megamind_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func duetOwner(t *testing.T, a *omniTestAPI) string {
	t.Helper()
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	_, err := a.app.DB().Insert("mm_operator_grants", dbx.Params{"id": "ownergrant00005", "actor": a.user.Id, "oauth_client_id": client, "scopes": `["owner"]`, "expires_at": "2099-01-01 00:00:00.000Z"}).Execute()
	require.NoError(t, err)
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "harness": "desktop", "label": "Megamind broker", "project_id": "megamind-broker", "idle": true})
	return duet
}

func TestDuetHubSpace(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "arca")
	t.Setenv("MEGAMIND_API_PREFIX", "/api/omni") // shared HTTP fixture
	t.Setenv("MEGAMIND_PUBLIC_URL", "https://mainframe.example")
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	a, owner, member, _, _, _ := spaceSessionsFixture(t)
	duet := duetOwner(t, a)
	id := a.tool(t, duet, "space_create", map[string]any{"project_id": "alpha", "name": "Duet ARCA"})["id"].(string)
	mine, theirs := uuid.NewString(), uuid.NewString()
	omniHello(t, a, owner, spaceHello(mine, "alpha", nil))
	omniHello(t, a, member, spaceHello(theirs, "alpha", nil))
	join := func(sid string) map[string]any { return map[string]any{"session_id": sid, "space_id": id} }
	t.Run("owner leave", func(t *testing.T) {
		f := a.toolFailure(t, duet, "space_leave", map[string]any{"space_id": id})
		require.Equal(t, "conflict", f["code"])
		require.Contains(t, f["message"], "owner")
	})
	t.Run("not a presence", func(t *testing.T) {
		require.Equal(t, "invalid_request", a.toolError(t, duet, "space_join", join(sessionTwo)))
	})
	t.Run("not owned", func(t *testing.T) { require.Equal(t, "forbidden", a.toolError(t, duet, "space_join", join(theirs))) })
	t.Run("project mismatch rolls back membership", func(t *testing.T) {
		other := omniJSON(t, a.request("POST", "/api/omni/person/spaces", member, map[string]any{"project": "beta", "name": "Other", "branch": "main"}), 200)["id"]
		f := a.toolFailure(t, duet, "space_join", map[string]any{"session_id": mine, "space_id": other})
		require.Contains(t, f["message"], "project")
		require.Equal(t, "forbidden", a.toolError(t, duet, "space_read", map[string]any{"space_id": other}))
	})
	require.Equal(t, "space_required", a.toolError(t, duet, "space_work", map[string]any{"session_id": mine, "goal": "x"}))
	a.tool(t, duet, "space_join", join(mine))
	a.tool(t, duet, "space_join", join(mine)) // retry
	t.Run("both lists", func(t *testing.T) {
		detail := a.tool(t, duet, "spaces", map[string]any{"space_id": id})
		require.Len(t, detail["sessions"], 1)
		require.Equal(t, mine, detail["sessions"].([]any)[0].(map[string]any)["session_id"])
		require.Contains(t, mustJSON(t, detail["members"]), mine)
	})
	t.Run("work", func(t *testing.T) {
		work := a.tool(t, duet, "space_work", map[string]any{"session_id": mine, "goal": "Publicar", "tasks": []any{map[string]any{"title": "Validar", "state": "working"}}})
		require.Equal(t, id, work["space_id"])
		omniHello(t, a, owner, spaceHello(mine, "alpha", nil))
		listed := a.tool(t, duet, "space_work_list", map[string]any{"session_id": mine})
		require.Contains(t, mustJSON(t, listed["sessions"]), "Publicar")
		require.Equal(t, "forbidden", a.toolError(t, duet, "space_work", map[string]any{"session_id": theirs, "goal": "x"}))
	})
	t.Run("unlink only the selected session", func(t *testing.T) {
		second := uuid.NewString()
		omniHello(t, a, owner, spaceHello(second, "alpha", nil))
		a.tool(t, duet, "space_join", join(second))
		assert.Equal(t, "forbidden", a.toolError(t, duet, "space_leave", join(theirs)))
		a.tool(t, duet, "space_leave", join(mine))
		a.tool(t, duet, "space_leave", join(mine))
		detail := a.tool(t, duet, "spaces", map[string]any{"space_id": id})
		require.Equal(t, a.user.Id, detail["owner"])
		require.Len(t, detail["sessions"], 1)
		require.NotContains(t, mustJSON(t, detail), mine)
		// mm repeats the launch hint until the hub refuses it.
		require.Equal(t, "space_forbidden", a.toolError(t, owner, "hello", spaceHello(mine, "alpha", map[string]any{"space_id": id})))
		omniHello(t, a, owner, spaceHello(mine, "alpha", nil))
		require.NotContains(t, mustJSON(t, a.tool(t, duet, "spaces", map[string]any{"space_id": id})), mine)
		require.Contains(t, mustJSON(t, detail["members"]), second)
		require.Equal(t, "conflict", a.toolError(t, duet, "space_leave", map[string]any{"space_id": id}))
		a.tool(t, duet, "space_join", join(mine))
		require.NotContains(t, mustJSON(t, a.tool(t, duet, "spaces", map[string]any{"space_id": id})), "Publicar")
	})
}

func TestDuetHubOwnerName(t *testing.T) {
	a := newOmniTestAPI(t)
	a.user.Set("handle", "gabriel")
	require.NoError(t, a.app.Save(a.user))
	pi, _ := a.enroll(t)
	duet := duetOwner(t, a)
	session := omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "test session"})["session"].(map[string]any)
	req := a.tool(t, duet, "request_create", map[string]any{"from_session": sessionTwo, "to": sessionOne, "title": "Check", "body": "Check", "request_id": uuid.NewString()})
	assert.Equal(t, "gabriel", session["owner_name"])
	require.Equal(t, "gabriel", req["from_owner_name"])
}

func TestDuetHubTaskSession(t *testing.T) {
	strictAddressing(t)
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	duet := duetOwner(t, a)
	matrixSession(t, a, pi, sessionOne, "mainframe", nil)
	other := uuid.NewString()
	matrixSession(t, a, pi, other, "mainframe", map[string]any{"inbox_pin": true})
	task := func(token string, args map[string]any) map[string]any {
		return a.tool(t, token, "reply", map[string]any{"v7": args})["task"].(map[string]any)
	}
	opened := task(duet, map[string]any{"session_id": sessionTwo, "op": "open", "room": "mainframe", "to": "session:" + sessionOne, "title": "Review", "body": "Review change"})
	require.Equal(t, "session:"+sessionOne, opened["to"])
	require.NotContains(t, matrixInbox(t, a, pi, other), opened["id"])
	require.Equal(t, "forbidden", a.toolError(t, pi, "reply", map[string]any{"v7": map[string]any{"session_id": other, "op": "claim", "id": opened["id"], "revision": 1, "bound_repo": opened["repo"]}}))
	require.Contains(t, matrixInbox(t, a, pi, sessionOne), opened["id"])
	claimed := task(pi, map[string]any{"session_id": sessionOne, "op": "claim", "id": opened["id"], "revision": 1, "bound_repo": opened["repo"]})
	task(pi, map[string]any{"session_id": sessionOne, "op": "handoff", "id": opened["id"], "revision": claimed["revision"], "to": other})
	require.Contains(t, matrixInbox(t, a, pi, other), opened["id"])
}

func TestDuetHubSelf(t *testing.T) {
	strictAddressing(t)
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	duet := duetOwner(t, a)
	req := map[string]any{"from_session": sessionTwo, "to": "@omni-user", "project_id": "mainframe", "title": "Check", "body": "Check", "request_id": uuid.NewString()}
	task := map[string]any{"v7": map[string]any{"session_id": sessionTwo, "op": "open", "room": "mainframe", "to": "@omni-user", "title": "Review", "body": "Review change"}}
	for tool, args := range map[string]map[string]any{"request_create": req, "reply": task} {
		t.Run(tool, func(t *testing.T) {
			f := a.toolFailure(t, duet, tool, args)
			require.Equal(t, "no_active_session", f["code"])
			require.Contains(t, f["message"], "session:<id>")
			require.Contains(t, f["message"], "session_open")
		})
	}
	n, err := a.app.CountRecords("mm_requests")
	require.NoError(t, err)
	require.Zero(t, n)
	matrixSession(t, a, pi, sessionOne, "mainframe", nil)
	a.tool(t, duet, "request_create", req)
	a.tool(t, duet, "reply", task)
}

func TestDuetHubExistingOwnerNames(t *testing.T) {
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	duet := duetOwner(t, a)
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "old session"})
	req := a.tool(t, duet, "request_create", map[string]any{"from_session": sessionTwo, "to": sessionOne, "title": "Check", "body": "Check", "request_id": uuid.NewString()})
	a.user.Set("handle", "gabriel")
	require.NoError(t, a.app.Save(a.user))
	for _, m := range core.AppMigrations.Items() {
		if strings.HasSuffix(m.File, "_owner_handles.go") {
			require.NoError(t, a.app.RunInTransaction(m.Up))
			require.NoError(t, a.app.RunInTransaction(m.Up))
		}
	}
	old, err := a.app.FindRecordById("mm_requests", req["id"].(string))
	require.NoError(t, err)
	assert.Equal(t, "gabriel", old.GetString("from_owner_name"))
	assert.Equal(t, a.user.Id, old.GetString("from_owner"))
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:sid}", dbx.Params{"sid": sessionOne})
	require.NoError(t, err)
	require.Equal(t, "gabriel", agent.GetString("owner_name"))
}
