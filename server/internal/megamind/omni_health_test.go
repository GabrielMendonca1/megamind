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
			for _, path := range []string{"/api/health", "/api/" + tenant + "/health"} {
				got := omniJSON(t, a.request("GET", path, "", nil), 200)
				require.Equal(t, map[string]any{
					"code": float64(200), "message": "API is healthy.", "data": map[string]any{},
					"version": "dev", "built_at": "dev",
					"directory": map[string]any{"enforced": false, "features": []any{}},
				}, got)
			}
		})
	}
}
