//go:build testing

package megamind_test

import (
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// One capability model for every client: an owner-granted OAuth client opens
// a session by project_id on the owner's desktop that maps the project, lists
// which of the owner's devices map each project, and reads which Agents run in
// a project with who. The hub never sees a local path.
func TestOmniOperatorOpenByProject(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, device := a.enroll(t)
	_, otherBrowser, other := omniChatPartner(t, a, "project-other@example.com", "project-other", "Other laptop")
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	otherActor := operatorRedeem(t, a, client, approve(otherBrowser, ""))
	_, err := a.app.DB().Insert("mm_operator_grants", dbx.Params{"id": "projectgrant001", "actor": a.user.Id, "oauth_client_id": client, "scopes": `["owner"]`, "expires_at": "2099-01-01 00:00:00.000Z"}).Execute()
	require.NoError(t, err)
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	omniHello(t, a, otherActor, map[string]any{"session_id": coreSessionMate, "harness": "desktop", "idle": true, "label": "Megamind broker"})

	full := func(args map[string]any) map[string]any {
		out := map[string]any{"harness": "pi"}
		for k, v := range args {
			out[k] = v
		}
		return out
	}
	opened := func(token string, args map[string]any) string {
		return a.tool(t, token, "session_open", full(args))["command_id"].(string)
	}
	refused := func(token string, args map[string]any) string {
		f := a.toolFailure(t, token, "session_open", full(args))
		if detail, ok := f["detail"].(map[string]any); ok {
			return f["code"].(string) + ":" + detail["reason"].(string)
		}
		return f["code"].(string)
	}
	// A legacy desktop (App 2.0.114) opens only by cwd.
	omniHello(t, a, pi, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Owner desktop"})
	require.Equal(t, "invalid_request:project_not_mapped", refused(duet, map[string]any{"project_id": "mainframe"}), "a legacy desktop cannot resolve a project")
	require.NotEmpty(t, opened(duet, map[string]any{"cwd": "/repo/mainframe"}))

	require.Equal(t, "invalid_request", a.toolError(t, pi, "hello", map[string]any{"session_id": sessionOne, "harness": "pi", "project_id": "mainframe", "label": "Owner Pi session", "mapped_projects": []any{"mainframe"}}))
	require.Equal(t, "invalid_request", a.toolError(t, pi, "hello", map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "project_id": "desktop", "label": "Owner desktop", "mapped_projects": []any{"../etc"}}))
	// mm advertises project opens and reports mapped project ids (never folders).
	omniHello(t, a, pi, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Owner desktop",
		"features": []any{"inbox_open_v2", "operator_open_project"}, "mapped_projects": []any{"mainframe"}})
	omniHello(t, a, other, map[string]any{"session_id": coreSessionTwin, "harness": "desktop", "label": "Other desktop",
		"features": []any{"operator_open_project"}, "mapped_projects": []any{"mainframe", "pi"}})

	command, err := a.app.FindRecordById("mm_device_commands", opened(duet, map[string]any{"project_id": "mainframe", "title": "Review"}))
	require.NoError(t, err)
	require.Equal(t, device, command.GetString("device"))
	var args map[string]any
	require.NoError(t, command.UnmarshalJSONField("args", &args))
	require.Equal(t, map[string]any{"harness": "pi", "project_id": "mainframe", "title": "Review"}, args)

	require.Equal(t, "invalid_request:project_not_mapped", refused(duet, map[string]any{"project_id": "pi"}), "another person's mapping does not count")
	require.Equal(t, "invalid_request:project_not_mapped", refused(duet, map[string]any{"project_id": "unknown"}))
	require.Equal(t, "invalid_request", refused(duet, map[string]any{"project_id": "mainframe", "cwd": "/repo/mainframe"}))
	require.Equal(t, "invalid_request", refused(duet, map[string]any{}))
	require.NotEmpty(t, opened(duet, map[string]any{"project_id": "mainframe", "device": device}))
	// A member without a grant from this owner cannot open on the owner's desktop.
	require.Equal(t, "forbidden", refused(otherActor, map[string]any{"project_id": "mainframe"}))
	require.Equal(t, "forbidden", refused(duet, map[string]any{"project_id": "mainframe", "device": "otherdevice0001"}))

	projects := a.tool(t, duet, "projects_list", map[string]any{})["items"].([]any)
	devices := map[string]any{}
	for _, raw := range projects {
		p := raw.(map[string]any)
		devices[p["id"].(string)] = p["devices"]
	}
	require.Equal(t, []any{map[string]any{"id": device, "label": "Engineering laptop", "open": true}}, devices["mainframe"])
	require.Equal(t, []any{}, devices["pi"], "only the caller's devices are listed")

	// Agents in a project: the generic who, with device, status and activity.
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "harness": "pi", "project_id": "mainframe", "label": "Owner Pi session", "last_input_at": "2026-01-02T03:04:05Z"})
	who := a.tool(t, duet, "who", map[string]any{"project_id": "mainframe"})
	sessions := omniPersonByHandle(t, who, "omni-user")["sessions"].([]any)
	require.Len(t, sessions, 1)
	session := sessions[0].(map[string]any)
	require.Equal(t, sessionOne, session["session_id"])
	require.Equal(t, device, session["device_id"])
	require.Equal(t, "2026-01-02T03:04:05Z", session["last_input_at"])
	require.Contains(t, []any{"working", "idle"}, session["status"])
	require.NotEmpty(t, session["last_seen"])
}
