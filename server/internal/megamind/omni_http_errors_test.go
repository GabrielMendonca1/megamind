//go:build testing

package megamind_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOmniDisabledOpsRoutes(t *testing.T) {
	t.Setenv("MEGAMIND_OPS_V1", "0")
	a := newOmniTestAPI(t)
	for _, route := range []struct{ method, path, flag string }{
		{"GET", "/ops", "MEGAMIND_OPS_V1"}, {"PUT", "/ops/manual", "MEGAMIND_OPS_V1"}, {"GET", "/ops/activity", "MEGAMIND_OPS_V1"},
	} {
		t.Run(route.method+route.path, func(t *testing.T) {
			body := omniJSON(t, a.request(route.method, "/api/omni"+route.path, "", nil), 501)
			failure := body["error"].(map[string]any)
			require.Equal(t, "feature_disabled", failure["code"])
			require.Equal(t, route.flag, failure["detail"].(map[string]any)["flag"])
		})
	}
}

func TestOmniHTTPErrorEnvelope(t *testing.T) {
	for _, tenant := range []string{"omni", "arca", "lumen"} {
		t.Run(tenant, func(t *testing.T) {
			t.Setenv("MEGAMIND_TENANT", tenant)
			a := newOmniTestAPI(t)
			for _, route := range []struct {
				method, path string
				status       int
				code         string
			}{
				{"GET", "/me/device-prefs", 401, "unauthenticated"},
				{"PUT", "/me/device-prefs", 401, "unauthenticated"},
				{"GET", "/projects", 401, "unauthenticated"},
				{"GET", "/devices", 401, "unauthenticated"},
				{"GET", "/me/requests", 401, "unauthenticated"},
			} {
				t.Run(route.method+route.path, func(t *testing.T) {
					body := omniJSON(t, a.request(route.method, "/api/"+tenant+route.path, "", nil), route.status)
					e, ok := body["error"].(map[string]any)
					require.True(t, ok, "%v", body)
					require.Equal(t, route.code, e["code"])
					require.NotEmpty(t, e["message"])
					require.Len(t, body, 1)
				})
			}
			// A declared body larger than any limit is refused before the handler runs.
			req := httptest.NewRequest("POST", "https://mainframe.example/api/"+tenant+"/me/requests/abcdefghijklmno/reply", strings.NewReader("{}"))
			req.ContentLength = 32<<20 + 1
			rec := httptest.NewRecorder()
			a.mux.ServeHTTP(rec, req)
			e := omniJSON(t, rec, 413)["error"].(map[string]any)
			require.Equal(t, "payload_too_large", e["code"])
			require.NotEmpty(t, e["message"])
		})
	}
}
