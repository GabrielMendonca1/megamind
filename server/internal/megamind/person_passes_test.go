//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestPersonSpacePassLifecycleAndIsolation(t *testing.T) {
	t.Setenv("MEGAMIND_PROJECTS_V1", "1")
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, _ = omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo Mac")
	_, _, _ = omniChatPartner(t, a, "outsider@example.com", "outsider", "Outsider Mac")

	projCol, err := a.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	for _, key := range []string{"alpha", "beta"} {
		p := core.NewRecord(projCol)
		p.Set("key", key)
		p.Set("title", key)
		p.Set("status", "active")
		p.Set("synced_at", time.Now())
		require.NoError(t, a.app.Save(p))
	}

	sp1 := omniJSON(t, a.request("POST", "/api/omni/person/spaces", owner, map[string]any{
		"project": "alpha", "name": "Alpha Feature", "branch": "feat/alpha",
	}), 200)["id"].(string)
	sp2 := omniJSON(t, a.request("POST", "/api/omni/person/spaces", owner, map[string]any{
		"project": "beta", "name": "Beta Internal", "branch": "main",
	}), 200)["id"].(string)

	// 1. Member creates a single-use Space Pass invite for sp1.
	created := omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/passes", owner, map[string]any{
		"guest_name": "João (Prolitq)",
		"ttl_hours":  12,
	}), 201)
	passID := created["id"].(string)
	inviteToken := created["invite_token"].(string)
	require.NotEmpty(t, passID)
	require.Contains(t, inviteToken, "mm_invite_")
	require.Contains(t, created["join_url"].(string), "/api/omni/person/passes/exchange?token=")

	// 2. Single-use exchange succeeds once and returns a mm_pass_ bearer.
	exchanged := omniJSON(t, a.request("POST", "/api/omni/person/passes/exchange", "", map[string]any{
		"invite_token": inviteToken,
		"device_label": "Joao-Linux",
	}), 200)
	guestBearer := exchanged["bearer"].(string)
	require.Contains(t, guestBearer, "mm_pass_")
	require.Equal(t, "guest", exchanged["role"])
	require.Equal(t, sp1, exchanged["space_id"])
	require.Equal(t, "Alpha Feature", exchanged["space_name"])

	// Replaying the same invite token MUST fail.
	omniJSON(t, a.request("POST", "/api/omni/person/passes/exchange", "", map[string]any{
		"invite_token": inviteToken,
	}), 401)

	// 3. Guest sees ONLY sp1 in /spaces, /conversations, and /people (no sp2, no #geral, no outsider).
	spRes := a.request("GET", "/api/omni/person/spaces", guestBearer, nil)
	require.Contains(t, spRes.Header().Get("Megamind-Person-Features"), "space_pass")
	spBody := omniJSON(t, spRes, 200)
	spItems := spBody["items"].([]any)
	require.Len(t, spItems, 1)
	require.Equal(t, sp1, spItems[0].(map[string]any)["id"])

	// Member also sees guest in spaceList members with role:"guest".
	memberSp := omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+sp1, owner, nil), 200)
	foundGuestRole := false
	for _, m := range memberSp["members"].([]any) {
		mm := m.(map[string]any)
		if mm["role"] == "guest" && mm["name"] == "João (Prolitq)" {
			foundGuestRole = true
		}
	}
	require.True(t, foundGuestRole, "member must see active guest in space members")

	convs := omniJSON(t, a.request("GET", "/api/omni/person/conversations", guestBearer, nil), 200)["items"].([]any)
	require.Len(t, convs, 1)
	require.Equal(t, "space:"+sp1, convs[0].(map[string]any)["id"])
	require.Equal(t, "guest", convs[0].(map[string]any)["role"])

	people := omniJSON(t, a.request("GET", "/api/omni/person/people", guestBearer, nil), 200)["items"].([]any)
	require.Len(t, people, 2, "guest only sees sp1 member(s) + active guest, never full company directory")

	// Find owner handle from the guest's /people response.
	var ownerHandle string
	for _, p := range people {
		pm := p.(map[string]any)
		if pm["role"] == "owner" {
			ownerHandle = pm["handle"].(string)
		}
	}
	require.NotEmpty(t, ownerHandle)

	// 4. Guest posts and reads in sp1; secret scan still blocks credentials.
	omniJSON(t, a.request("POST", "/api/omni/person/messages", guestBearer, map[string]any{
		"to":   "space:" + sp1,
		"body": "token=ghp_1234567890abcdefghijklmnopqrstuvwxyz1234",
	}), 400)
	posted := omniJSON(t, a.request("POST", "/api/omni/person/messages", guestBearer, map[string]any{
		"to":   "space:" + sp1,
		"body": "oi pessoal da alpha!",
	}), 200)
	require.NotEmpty(t, posted["message_id"])

	msgs := omniJSON(t, a.request("GET", "/api/omni/person/conversations/space:"+sp1+"/messages", owner, nil), 200)["items"].([]any)
	require.Len(t, msgs, 1)
	msg0 := msgs[0].(map[string]any)
	require.Equal(t, "guest", msg0["author_role"])
	require.Equal(t, "João (Prolitq)", msg0["author_name"])

	// 5. Strict isolation: guest is forbidden on #geral, sp2, DMs, space mutations, and pass management;
	// and completely unauthenticated on non-person company routes (/devices, /projects, /me/requests).
	omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+sp2, guestBearer, nil), 403)
	omniJSON(t, a.request("GET", "/api/omni/person/conversations/%23geral/messages", guestBearer, nil), 403)
	omniJSON(t, a.request("GET", "/api/omni/person/conversations/space:"+sp2+"/messages", guestBearer, nil), 403)
	omniJSON(t, a.request("POST", "/api/omni/person/messages", guestBearer, map[string]any{"to": "#geral", "body": "hi"}), 403)
	omniJSON(t, a.request("POST", "/api/omni/person/messages", guestBearer, map[string]any{"to": "space:" + sp2, "body": "hi"}), 403)
	omniJSON(t, a.request("POST", "/api/omni/person/spaces", guestBearer, map[string]any{"project": "alpha", "name": "x", "branch": "main"}), 403)
	omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/passes", guestBearer, map[string]any{"guest_name": "evil"}), 403)
	omniJSON(t, a.request("GET", "/api/omni/person/spaces/"+sp1+"/passes", guestBearer, nil), 403)
	omniJSON(t, a.request("GET", "/api/omni/devices", guestBearer, nil), 401)
	omniJSON(t, a.request("GET", "/api/omni/projects", guestBearer, nil), 401)
	omniJSON(t, a.request("GET", "/api/omni/me/requests", guestBearer, nil), 401)
	omniJSON(t, a.request("POST", "/api/omni/mcp", guestBearer, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}), 401)

	// 6. Guest tracked request: only allowed for sp1 members, tagged from_role:"guest".
	omniJSON(t, a.request("POST", "/api/omni/person/requests", guestBearer, map[string]any{
		"to": "@outsider", "space_id": sp1, "title": "blocked", "body": "not in space",
	}), 403)
	omniJSON(t, a.request("POST", "/api/omni/person/requests", guestBearer, map[string]any{
		"to": "@" + ownerHandle, "space_id": sp2, "title": "blocked", "body": "wrong space",
	}), 403)

	reqItem := omniJSON(t, a.request("POST", "/api/omni/person/requests", guestBearer, map[string]any{
		"to":       "@" + ownerHandle,
		"space_id": sp1,
		"title":    "Revisar endpoint",
		"body":     "Pode olhar o diff da alpha?",
	}), 200)
	require.Equal(t, "guest", reqItem["from_role"])
	require.Equal(t, sp1, reqItem["space_id"])

	// 7. Instant revocation causes 410 guest_expired immediately.
	omniJSON(t, a.request("DELETE", "/api/omni/person/spaces/"+sp1+"/passes/"+passID, owner, nil), 200)
	revokedBody := omniJSON(t, a.request("GET", "/api/omni/person/spaces", guestBearer, nil), 410)
	require.Equal(t, "guest_expired", revokedBody["error"].(map[string]any)["code"])

	// 8. Self-revoke and expiry also produce 410 guest_expired.
	created2 := omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/passes", owner, map[string]any{
		"guest_name": "Maria (Uni)",
		"ttl_hours":  2,
	}), 201)
	ex2 := omniJSON(t, a.request("POST", "/api/omni/person/passes/exchange", "", map[string]any{
		"invite_token": created2["invite_token"].(string),
	}), 200)
	bearer2 := ex2["bearer"].(string)
	omniJSON(t, a.request("POST", "/api/omni/person/passes/self/revoke", bearer2, nil), 200)
	omniJSON(t, a.request("GET", "/api/omni/person/conversations", bearer2, nil), 410)

	created3 := omniJSON(t, a.request("POST", "/api/omni/person/spaces/"+sp1+"/passes", owner, map[string]any{
		"guest_name": "Temp Guest",
		"ttl_hours":  1,
	}), 201)
	ex3 := omniJSON(t, a.request("POST", "/api/omni/person/passes/exchange", "", map[string]any{
		"invite_token": created3["invite_token"].(string),
	}), 200)
	passRec3, err := a.app.FindRecordById("mm_space_passes", created3["id"].(string))
	require.NoError(t, err)
	passRec3.Set("expires_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(passRec3))
	expBody := omniJSON(t, a.request("GET", "/api/omni/person/people", ex3["bearer"].(string), nil), 410)
	require.Equal(t, "guest_expired", expBody["error"].(map[string]any)["code"])
}
