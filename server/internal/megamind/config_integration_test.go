//go:build testing

package megamind_test

import (
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/stretchr/testify/require"
)

func TestCompanySettings(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "arca-test")
	t.Setenv("MEGAMIND_NAME", "ARCA")
	t.Setenv("APP_URL", "https://megamind.example")
	app := beszelTests.Open(t, t.TempDir(), nil).App
	require.Equal(t, "arca-test", megamind.Tenant(app))
	require.Equal(t, "ARCA", megamind.Name(app))
	require.Equal(t, "/api/arca-test", megamind.APIPrefix(app))
	require.Equal(t, "arca-test-megamind", megamind.MCPServerName(app))
	require.Equal(t, "https://megamind.example", megamind.BaseURL(app))
	// A company's own setting wins over the one for all; other companies' are not read.
	t.Setenv("OMNI_SSH_HOST", "omni.example")
	require.Empty(t, megamind.SSHHost(app))
	t.Setenv("MEGAMIND_SSH_HOST", "all.example")
	require.Equal(t, "all.example", megamind.SSHHost(app))
	t.Setenv("ARCA_TEST_SSH_HOST", "arca.example")
	require.Equal(t, "arca.example", megamind.SSHHost(app))
}

func TestMegamindArcaIdentity(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "arca")
	t.Setenv("MEGAMIND_NAME", "ARCA")
	a := newOmniTestAPI(t)
	credential := omniSecretTest(t)
	start := omniJSON(t, a.request("POST", "/api/arca/devices/enrollments", "", map[string]any{
		"label": "ARCA laptop", "credential_hash": omniHashTest(credential)}), 200)
	omniJSON(t, a.request("POST", "/api/arca/devices/enrollments/approve", a.token, map[string]any{
		"user_code": start["user_code"], "confirm": true}), 200)
	init := omniJSON(t, a.request("POST", "/api/arca/mcp", credential, omniRPCBody("initialize", map[string]any{})), 200)["result"].(map[string]any)
	require.Equal(t, "arca-megamind", init["serverInfo"].(map[string]any)["name"])
	require.Contains(t, init["capabilities"], "arca")
	require.NotContains(t, init["capabilities"], "omni")
	require.Equal(t, true, init["capabilities"].(map[string]any)["arca"].(map[string]any)["agent_cwd"])
	require.Equal(t, true, init["capabilities"].(map[string]any)["arca"].(map[string]any)["session_device"])
	call := func(name string, args map[string]any) map[string]any {
		response := omniJSON(t, a.request("POST", "/api/arca/mcp", credential, omniCall(name, args)), 200)
		require.NotContains(t, response["result"], "isError")
		return omniToolPayload(t, response)
	}
	call("hello", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "ARCA session"})
	sent := call("send", map[string]any{"session_id": sessionOne, "to": "#arca", "body": "oi", "request_id": requestIDOne})
	require.Equal(t, map[string]any{"kind": "channel", "label": "#arca"}, sent["to"])
	messages, err := a.app.FindRecordsByFilter("items", "place != ''", "", 0, 0)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Equal(t, "arca", messages[0].GetString("place"))
	require.Equal(t, "ARCA", a.app.Settings().Meta.AppName)
	a.user.Set("handle", "arca")
	require.Error(t, a.app.Save(a.user))
	require.Equal(t, 404, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", nil)).Code)
}

func TestMegamindPresenceCapability(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	init := omniJSON(t, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", map[string]any{})), 200)["result"].(map[string]any)
	require.Equal(t, true, init["capabilities"].(map[string]any)["omni"].(map[string]any)["agent_cwd"])
	require.Equal(t, true, init["capabilities"].(map[string]any)["omni"].(map[string]any)["session_device"])
}
