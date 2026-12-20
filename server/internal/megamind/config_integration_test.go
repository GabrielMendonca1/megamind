//go:build testing

package megamind_test

import (
	"os"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

func TestMegamindConfig(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "")
	t.Setenv("APP_URL", "")
	for _, key := range []string{"MEGAMIND_DOMAIN", "OMNI_DOMAIN", "ARCA_DOMAIN"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	require.Equal(t, "omni", megamind.Tenant())
	require.Equal(t, "Omni", megamind.Name())
	require.Equal(t, "/api/omni", megamind.APIPrefix())
	require.Equal(t, "omni-megamind", megamind.MCPServerName())
	require.Empty(t, megamind.BaseURL())
	t.Setenv("MEGAMIND_TENANT", "arca")
	require.Equal(t, "ARCA", megamind.Name())
	require.Equal(t, "/api/arca", megamind.APIPrefix())
	require.Equal(t, "arca-megamind", megamind.MCPServerName())
	require.Empty(t, megamind.BaseURL())
	for _, key := range []string{"NAME", "API_PREFIX", "DOMAIN", "MCP_SERVER_NAME", "EMAIL_CODE_LOGIN", "TRUSTED_PROXY_CIDRS", "DESKTOP_UPDATES_DIR", "DESKTOP_PUBLISH_TOKEN", "PROJECTS_FILE", "PROJECTS_URL", "PROJECTS_TOKEN", "GITHUB_TOKEN", "ALLOW_LOCAL_HTTP"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("OMNI_"+key, "wrong-tenant")
			t.Setenv("ARCA_"+key, "legacy")
			require.Equal(t, "legacy", megamind.Env(key))
			t.Setenv("MEGAMIND_"+key, "shared")
			require.Equal(t, "shared", megamind.Env(key))
			t.Setenv("MEGAMIND_"+key, "")
			require.Empty(t, megamind.Env(key))
		})
	}
	t.Setenv("APP_URL", "https://arca.example/root/")
	require.Equal(t, "https://arca.example/root", megamind.BaseURL())
	t.Setenv("MEGAMIND_DOMAIN", "custom.example")
	require.Equal(t, "https://custom.example", megamind.BaseURL())
	t.Setenv("MEGAMIND_NAME", "Custom")
	t.Setenv("MEGAMIND_API_PREFIX", "/api/custom/")
	t.Setenv("MEGAMIND_MCP_SERVER_NAME", "custom-mcp")
	require.Equal(t, "Custom", megamind.Name())
	require.Equal(t, "/api/custom", megamind.APIPrefix())
	require.Equal(t, "custom-mcp", megamind.MCPServerName())
}

func TestMegamindArcaIdentity(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "arca")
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
	messages := omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records", a.token, nil), 200)
	require.Len(t, messages["items"], 1)
	require.Equal(t, "arca", messages["items"].([]any)[0].(map[string]any)["channel"])
	require.Equal(t, "ARCA", a.app.Settings().Meta.AppName)
	a.user.Set("handle", "arca")
	require.Error(t, a.app.Save(a.user))
	require.Equal(t, 404, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", nil)).Code)
	page := a.request("GET", "/", "", nil).Body.String()
	require.Contains(t, page, "<title>ARCA</title>")
	require.Contains(t, page, `data-api="/api/arca"`)
}

func TestMegamindPresenceCapability(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	init := omniJSON(t, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", map[string]any{})), 200)["result"].(map[string]any)
	require.Equal(t, true, init["capabilities"].(map[string]any)["omni"].(map[string]any)["agent_cwd"])
	require.Equal(t, true, init["capabilities"].(map[string]any)["omni"].(map[string]any)["session_device"])
}
