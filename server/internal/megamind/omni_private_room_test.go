//go:build testing

package megamind_test

import (
	"encoding/json"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// The prod smoke room is private to its owner: other members never see it,
// cannot act in it and never follow it, and a catalog sync keeps it (§7).
func TestOmniPrivateSmokeRoom(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	member, _, other := omniChatPartner(t, a, "teammate@example.com", "teammate", "Teammate laptop")
	ensure := func(email string) error {
		cli := megamind.DirectoryCommand(a.app)
		cli.SetArgs([]string{"smoke-room", email})
		return cli.Execute()
	}
	require.NoError(t, ensure(a.user.Email()))
	require.NoError(t, ensure(a.user.Email()), "idempotent")
	require.Error(t, ensure(member.Email()), "another user cannot take over the room")
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", omniAdminToken(t, a), map[string]any{"confirm": true}), 200)

	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Smoke sender", "agent_protocol": "v7"})
	// The teammate's session even declares the room as its project.
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Teammate session", "agent_protocol": "v7", "project_id": megamind.SmokeRoom})
	read := func(token, session string, args map[string]any) map[string]any {
		args["session_id"] = session
		return a.tool(t, token, "read", map[string]any{"v7": args})
	}
	rooms := func(token, session string) string {
		raw, err := json.Marshal(read(token, session, map[string]any{"view": "rooms"}))
		require.NoError(t, err)
		return string(raw)
	}
	require.Contains(t, rooms(owner, sessionOne), megamind.SmokeRoom)
	require.NotContains(t, rooms(other, sessionTwo), megamind.SmokeRoom)
	require.Equal(t, "not_found", a.toolError(t, other, "read", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "view": "board", "id": megamind.SmokeRoom}}))
	require.Equal(t, "not_found", a.toolError(t, other, "reply", map[string]any{"v7": map[string]any{"session_id": sessionTwo, "op": "open", "room": megamind.SmokeRoom, "title": "Not mine", "body": "x"}}))

	opened := a.tool(t, owner, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "open", "room": megamind.SmokeRoom, "title": "Smoke task", "body": "smoke-body-private"}})["task"].(map[string]any)
	require.Equal(t, megamind.SmokeRoom, opened["room"])
	board, err := json.Marshal(read(other, sessionTwo, map[string]any{"view": "board"}))
	require.NoError(t, err)
	require.NotContains(t, string(board), opened["id"].(string))
	inbox, err := json.Marshal(a.tool(t, other, "read", map[string]any{"session_id": sessionTwo, "cursor": ""}))
	require.NoError(t, err)
	require.NotContains(t, string(inbox), "smoke-body-private")

	// Control: the same teammate session in a catalog room does get its Tasks.
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Teammate session", "agent_protocol": "v7", "project_id": "mainframe"})
	a.tool(t, owner, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "open", "room": "mainframe", "title": "Catalog task", "body": "team-body-catalog"}})
	inbox, err = json.Marshal(a.tool(t, other, "read", map[string]any{"session_id": sessionTwo, "cursor": ""}))
	require.NoError(t, err)
	require.Contains(t, string(inbox), "team-body-catalog")
}
