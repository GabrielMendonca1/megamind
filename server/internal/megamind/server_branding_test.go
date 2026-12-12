//go:build testing && !development

package megamind_test

import (
	"io/fs"
	"net/http"
	"testing"

	"github.com/henrygd/beszel/internal/site"
	"github.com/stretchr/testify/require"
)

func TestServerTenantBranding(t *testing.T) {
	for _, tc := range []struct{ tenant, brand, name string }{
		{"", "omni", "Omni"},
		{"omni", "omni", "Omni"},
		{"arca", "arca", "ARCA"},
	} {
		t.Run(tc.brand+tc.tenant, func(t *testing.T) {
			t.Setenv("MEGAMIND_TENANT", tc.tenant)
			t.Setenv("MEGAMIND_EMAIL_CODE_LOGIN", "true")
			t.Setenv("MEGAMIND_NAME", "")
			a := newOmniTestAPI(t)
			page := a.request("GET", "/", "", nil)
			require.Equal(t, http.StatusOK, page.Code)
			require.Contains(t, page.Body.String(), `"EMAIL_CODE_LOGIN":true`)
			require.NotContains(t, page.Body.String(), "OMNI_EMAIL_CODE_LOGIN")
			require.Contains(t, page.Body.String(), `"MEGAMIND":{"tenant":"`+tc.brand+`","name":"`+tc.name+`"`)
			require.Contains(t, page.Body.String(), "<title>"+tc.name+"</title>")
			for _, file := range []string{"manifest.json", "icon.svg", "icon.png"} {
				response := a.request("GET", "/static/"+file+"?v=tenant-v1", "", nil)
				require.Equal(t, http.StatusOK, response.Code)
				expected, err := fs.ReadFile(site.DistDirFS, "static/brand/"+tc.brand+"/"+file)
				require.NoError(t, err)
				require.Equal(t, expected, response.Body.Bytes())
				require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
				if file == "manifest.json" {
					require.Contains(t, response.Body.String(), tc.name)
				}
			}
		})
	}
}
