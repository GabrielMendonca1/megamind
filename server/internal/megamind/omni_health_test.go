//go:build testing

package megamind_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMegamindHealthBuildMetadata(t *testing.T) {
	for _, tenant := range []string{"omni", "arca"} {
		t.Run(tenant, func(t *testing.T) {
			t.Setenv("MEGAMIND_TENANT", tenant)
			a := newOmniTestAPI(t)
			for _, path := range []string{"/api/" + tenant + "/health"} {
				got := omniJSON(t, a.request("GET", path, "", nil), 200)
				// Calls by old MCP tool names, counted per name (alias=zero30).
				aliases := got["mcp_aliases"].(map[string]any)
				delete(got, "mcp_aliases")
				require.NotEmpty(t, aliases["since"])
				names := aliases["names"].(map[string]any)
				require.Equal(t, map[string]any{"hits": float64(0)}, names["acknowledge"])
				require.Equal(t, map[string]any{"hits": float64(0)}, names["who"])
				require.Equal(t, map[string]any{
					"code": float64(200), "message": "API is healthy.",
					"version": "dev", "built_at": "dev",
					"directory": map[string]any{"enforced": true, "features": []any{"account_login", "member_gate", "device_prefs", "inbox_open_v2", "projects_v1"}},
				}, got)
			}
		})
	}
}
