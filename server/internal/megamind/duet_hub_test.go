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
