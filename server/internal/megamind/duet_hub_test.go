//go:build testing

package megamind_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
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
		f := a.toolFailure(t, duet, "space_leave", join(mine))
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
