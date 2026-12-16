//go:build testing

package megamind_test

import (
	"encoding/json"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// The Duet (OAuth with the owner grant) reaches the owner's Spaces through
// MCP tools: list, read, post, join and leave. Without the grant it cannot.
func TestSpaceToolsForOwnerGrant(t *testing.T) {
	a, owner, member, _, sp1, sp2 := spaceSessionsFixture(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	require.Equal(t, "forbidden", a.toolError(t, duet, "spaces", map[string]any{}))
	_, err := a.app.DB().Insert("mm_operator_grants", dbx.Params{"id": "ownergrant00002", "actor": a.user.Id, "oauth_client_id": client, "scopes": `["owner"]`, "expires_at": "2099-01-01 00:00:00.000Z"}).Execute()
	require.NoError(t, err)

	listed := a.tool(t, duet, "spaces", map[string]any{})["items"].([]any)
	require.Len(t, listed, 2)
	one := a.tool(t, duet, "spaces", map[string]any{"space_id": sp1})
	require.Equal(t, "Alpha", one["name"])

	posted := a.tool(t, duet, "space_post", map[string]any{"space_id": sp1, "body": "Bom dia, Space"})
	require.NotEmpty(t, posted)
	read := a.tool(t, duet, "space_read", map[string]any{"space_id": sp1})
	require.Contains(t, mustJSON(t, read), "Bom dia, Space")
	// The member sees the post on the REST route.
	require.Contains(t, a.request("GET", "/api/omni/person/conversations/space:"+sp1+"/messages", member, nil).Body.String(), "Bom dia, Space")

	// Owner of sp2 cannot leave it; joining and leaving work on a Space of someone else.
	require.Equal(t, "conflict", a.toolError(t, duet, "space_leave", map[string]any{"space_id": sp2}))
	other := omniJSON(t, a.request("POST", "/api/omni/person/spaces", member, map[string]any{"project": "beta", "name": "Enzo", "branch": "x"}), 200)["id"].(string)
	require.Equal(t, "forbidden", a.toolError(t, duet, "space_post", map[string]any{"space_id": other, "body": "oi"}))
	a.tool(t, duet, "space_join", map[string]any{"space_id": other})
	a.tool(t, duet, "space_post", map[string]any{"space_id": other, "body": "entrei"})
	a.tool(t, duet, "space_leave", map[string]any{"space_id": other})
	require.Equal(t, "forbidden", a.toolError(t, duet, "space_read", map[string]any{"space_id": other}))
	_ = owner
}

// The Duet creates, renames and deletes Spaces of its owner; a Space of
// someone else stays theirs.
func TestSpaceToolsCreateRenameDelete(t *testing.T) {
	a, _, member, _, _, _ := spaceSessionsFixture(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	_, err := a.app.DB().Insert("mm_operator_grants", dbx.Params{"id": "ownergrant00003", "actor": a.user.Id, "oauth_client_id": client, "scopes": `["owner"]`, "expires_at": "2099-01-01 00:00:00.000Z"}).Execute()
	require.NoError(t, err)

	require.Equal(t, "invalid_request", a.toolError(t, duet, "space_create", map[string]any{"project_id": "alpha", "name": ""}))
	require.Equal(t, "not_found", a.toolError(t, duet, "space_create", map[string]any{"project_id": "nope", "name": "Teste Duet"}))
	created := a.tool(t, duet, "space_create", map[string]any{"project_id": "alpha", "name": "Teste Duet"})
	id := created["id"].(string)
	require.Equal(t, "Teste Duet", created["name"])
	require.Equal(t, "main", created["branch"])
	require.Equal(t, "alpha", created["project_id"])

	a.tool(t, duet, "space_rename", map[string]any{"space_id": id, "name": "Teste Duet 2"})
	require.Equal(t, "Teste Duet 2", a.tool(t, duet, "spaces", map[string]any{"space_id": id})["name"])
	require.Equal(t, "invalid_request", a.toolError(t, duet, "space_rename", map[string]any{"space_id": id, "name": "a\nb"}))

	// A Space of someone else: no rename, no delete.
	other := omniJSON(t, a.request("POST", "/api/omni/person/spaces", member, map[string]any{"project": "beta", "name": "Enzo", "branch": "x"}), 200)["id"].(string)
	require.Equal(t, "forbidden", a.toolError(t, duet, "space_rename", map[string]any{"space_id": other, "name": "meu"}))
	require.Equal(t, "forbidden", a.toolError(t, duet, "space_delete", map[string]any{"space_id": other}))
	require.Equal(t, 200, a.request("PATCH", "/api/omni/person/spaces/"+other, member, map[string]any{"name": "Enzo 2"}).Code)

	require.Equal(t, true, a.tool(t, duet, "space_delete", map[string]any{"space_id": id})["deleted"])
	require.Equal(t, "not_found", a.toolError(t, duet, "spaces", map[string]any{"space_id": id}))
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}
