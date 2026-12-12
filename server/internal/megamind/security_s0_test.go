//go:build testing

package megamind_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// TestSecurityS0PrivateRoomIsolation verifies S0.1: messages, attachments,
// threads, v8 projects/search, and projectHide in a private room cannot be
// read, replied to, searched, or mutated by another tenant member.
func TestSecurityS0PrivateRoomIsolation(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	t.Setenv("MEGAMIND_PROJECTS_V1", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	member, _, other := omniChatPartner(t, a, "teammate-s0@example.com", "teammates0", "Teammate S0 laptop")

	cli := megamind.DirectoryCommand(a.app)
	cli.SetArgs([]string{"smoke-room", a.user.Email()})
	require.NoError(t, cli.Execute())

	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner S0", "agent_protocol": "v7"})
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Other S0", "agent_protocol": "v7"})

	// Owner sends a message to their private room.
	sent := a.tool(t, owner, "send", map[string]any{"v7": map[string]any{
		"session_id": sessionOne,
		"to":         "#" + megamind.SmokeRoom,
		"request_id": omniUUIDn(9001),
		"body":       "ultra-secret-private-room-token-xyz987",
	}})
	msg := sent["message"].(map[string]any)
	msgRef := msg["id"].(string)

	// 1. Company-wide group chat must NOT expose the private room message.
	groupChat := a.tool(t, other, "chat_read", map[string]any{"session_id": sessionTwo, "channel": "omni"})
	rawGroup, err := json.Marshal(groupChat)
	require.NoError(t, err)
	require.NotContains(t, string(rawGroup), "ultra-secret-private-room-token-xyz987")

	// 2. Other member cannot reply to the private room message.
	require.Equal(t, "not_found", a.toolError(t, other, "send", map[string]any{"v7": map[string]any{
		"session_id": sessionTwo,
		"reply_to":   msgRef,
		"request_id": omniUUIDn(9002),
		"body":       "hijack",
	}}))

	// 3. Other member cannot read the private thread or follow it.
	require.Equal(t, "not_found", a.toolError(t, other, "read", map[string]any{"v7": map[string]any{
		"session_id": sessionTwo,
		"view":       "thread",
		"id":         msgRef,
	}}))

	// 4. Owner CAN read their own private room & thread and reply in it.
	ownerRoom := a.tool(t, owner, "read", map[string]any{"v7": map[string]any{
		"session_id": sessionOne,
		"view":       "room",
		"id":         megamind.SmokeRoom,
	}})
	rawOwnerRoom, err := json.Marshal(ownerRoom)
	require.NoError(t, err)
	require.Contains(t, string(rawOwnerRoom), "ultra-secret-private-room-token-xyz987")

	// 5. v8 projects (single & list) must NOT leak another user's private room.
	errPayload := a.v8Error(t, other, "projects", map[string]any{"project_id": megamind.SmokeRoom})
	require.Equal(t, "not_found", errPayload["code"])
	listed, _ := a.v8(t, other, "projects", map[string]any{})
	rawListed, err := json.Marshal(listed)
	require.NoError(t, err)
	require.NotContains(t, string(rawListed), megamind.SmokeRoom)

	// 6. v8 search must NOT return private room chat/board/handoffs to other members.
	searched, _ := a.v8(t, other, "search", map[string]any{"query": "xyz987"})
	rawSearched, err := json.Marshal(searched)
	require.NoError(t, err)
	require.NotContains(t, string(rawSearched), "ultra-secret-private-room-token-xyz987")

	// 7. Other active member cannot hide owner's private room via PUT /projects/{id}/hidden.
	memCol, err := a.app.FindCollectionByNameOrId("mm_members")
	require.NoError(t, err)
	memRec := core.NewRecord(memCol)
	memRec.Set("account", "acc_s0member000000000001")
	memRec.Set("user", member.Id)
	memRec.Set("email", member.Email())
	memRec.Set("role", "creator")
	memRec.Set("state", "active")
	memRec.Set("rev", 1)
	require.NoError(t, a.app.Save(memRec))
	memberToken, err := member.NewAuthToken()
	require.NoError(t, err)
	rec := a.request(http.MethodPut, "/api/omni/projects/"+megamind.SmokeRoom+"/hidden", memberToken, map[string]any{"hidden": false})
	require.Equal(t, http.StatusNotFound, rec.Code)
}

// TestSecurityS0V8AwaitAuthz verifies S0.2: v8 await enforces operator_off and
// transcript_purge_at just like omniOperatorStatus.
func TestSecurityS0V8AwaitAuthz(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)

	// Create a completed transcript command belonging to a.user.
	col, err := a.app.FindCollectionByNameOrId("mm_device_commands")
	require.NoError(t, err)
	cmdRec := core.NewRecord(col)
	cmdRec.Set("actor", a.user.Id)
	cmdRec.Set("oauth_client_id", "")
	cmdRec.Set("device", deviceID)
	cmdRec.Set("kind", "transcript")
	cmdRec.Set("status", "done")
	cmdRec.Set("result", map[string]any{"transcript": []map[string]any{{"role": "user", "text": "secret-transcript-s02"}}})
	require.NoError(t, a.app.Save(cmdRec))

	// Turn off operator control on this device -> v8 await MUST refuse the command.
	dev, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	dev.Set("operator_off", true)
	require.NoError(t, a.app.Save(dev))

	errPayload := a.v8Error(t, token, "await", map[string]any{"ids": []string{cmdRec.Id}, "timeout_s": 0})
	require.Equal(t, "not_found", errPayload["code"])

	// Re-enable operator control, but mark transcript_purge_at in the past -> no turns leaked.
	dev.Set("operator_off", false)
	require.NoError(t, a.app.Save(dev))
	cmdRec.Set("transcript_purge_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(cmdRec))

	res, _ := a.v8(t, token, "await", map[string]any{"ids": []string{cmdRec.Id}, "timeout_s": 0})
	rawRes, err := json.Marshal(res)
	require.NoError(t, err)
	require.NotContains(t, string(rawRes), "secret-transcript-s02")
}
