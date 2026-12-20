//go:build testing

package megamind_test

import (
	"testing"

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
