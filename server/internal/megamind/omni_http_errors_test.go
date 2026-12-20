//go:build testing

package megamind_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/apis"

	"github.com/stretchr/testify/require"
)

func TestLumenStatusDisplayName(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "lumen")
	t.Setenv("MEGAMIND_API_PREFIX", "/api/omni") // shared test client routes

	t.Setenv("MEGAMIND_NAME", "Lumen") // legacy deploy override
	a := newOmniTestAPI(t)
	device, _ := a.enroll(t)
	result, _ := a.v8(t, device, "get_status", nil)
	require.Equal(t, "Personal", result["company"])
}

func TestOmniDisabledProjectAndOpsRoutes(t *testing.T) {
	t.Setenv("MEGAMIND_PROJECTS_V1", "0")
	t.Setenv("MEGAMIND_OPS_V1", "0")
	a := newOmniTestAPI(t)
	for _, route := range []struct{ method, path, flag string }{
		{"GET", "/projects", "MEGAMIND_PROJECTS_V1"}, {"GET", "/projects/status", "MEGAMIND_PROJECTS_V1"},
		{"POST", "/projects", "MEGAMIND_PROJECTS_V1"}, {"PUT", "/projects/example/hidden", "MEGAMIND_PROJECTS_V1"},
		{"DELETE", "/projects/example", "MEGAMIND_PROJECTS_V1"},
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
			t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "")
			t.Setenv("MEGAMIND_DEVICE_PREFS", "")
			t.Setenv("MEGAMIND_REGISTRATION_SECRET", "")
			t.Setenv("MEGAMIND_REGISTRATION_SECRET_FILE", "")
			a := newOmniTestAPI(t)
			for _, route := range []struct {
				method, path string
				status       int
				code         string
			}{
				{"POST", "/directory/verify", 404, "not_found"},
				{"GET", "/directory/members", 501, "feature_disabled"},
				{"PUT", "/directory/members/account", 501, "feature_disabled"},
				{"POST", "/directory/members/account/sessions/revoke", 501, "feature_disabled"},
				{"POST", "/devices/exchange", 501, "feature_disabled"},
				{"GET", "/me/device-prefs", 501, "feature_disabled"},
				{"PUT", "/me/device-prefs", 501, "feature_disabled"},
				{"GET", "/auth/oidc/start", 404, "not_found"},
				{"GET", "/auth/oidc/callback", 404, "not_found"},
				{"GET", "/me/requests", 401, "unauthenticated"},
			} {
				t.Run(route.method+route.path, func(t *testing.T) {
					body := omniJSON(t, a.request(route.method, "/api/"+tenant+route.path, "", nil), route.status)
					e, ok := body["error"].(map[string]any)
					require.True(t, ok, "%v", body)
					require.Equal(t, route.code, e["code"])
					require.NotEmpty(t, e["message"])
					if route.code == "feature_disabled" {
						require.Len(t, body, 2)
						detail := e["detail"].(map[string]any)
						require.NotEmpty(t, detail["flag"])
						require.Equal(t, detail["flag"], body["flag"])
						require.NotEmpty(t, detail["feature"])
					} else {
						require.Len(t, body, 1)
					}
				})
			}
			// The signed control plane still expects a string at error.
			require.Equal(t, "bad_signature", omniJSON(t, a.request("POST", "/api/"+tenant+"/directory/deregister", "", nil), 401)["error"])
			// PocketBase rejects a declared body larger than its limit before the handler runs.
			req := httptest.NewRequest("POST", "https://mainframe.example/api/"+tenant+"/me/requests/abcdefghijklmno/reply", strings.NewReader("{}"))
			req.ContentLength = apis.DefaultMaxBodySize + 1
			rec := httptest.NewRecorder()
			a.mux.ServeHTTP(rec, req)
			e := omniJSON(t, rec, 413)["error"].(map[string]any)
			require.Equal(t, "payload_too_large", e["code"])
			require.NotEmpty(t, e["message"])
		})
	}
}
