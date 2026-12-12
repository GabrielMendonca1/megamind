//go:build testing

package hub

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/stretchr/testify/require"
)

func TestContainerRemoveRouteAvailability(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	old := dockerSocketPath
	t.Cleanup(func() { dockerSocketPath = old })
	for _, available := range []bool{false, true} {
		name := "absent"
		if available {
			name = "present"
		}
		t.Run(name, func(t *testing.T) {
			dockerSocketPath = filepath.Join(t.TempDir(), "docker.sock")
			if available {
				listener, err := net.Listen("unix", dockerSocketPath)
				require.NoError(t, err)
				t.Cleanup(func() { listener.Close() })
			}
			app, err := pbtests.NewTestApp(t.TempDir())
			require.NoError(t, err)
			defer app.Cleanup()
			collection, err := app.FindCollectionByNameOrId("users")
			require.NoError(t, err)
			user := core.NewRecord(collection)
			user.Set("role", "admin")
			router, err := apis.NewRouter(app)
			require.NoError(t, err)
			router.BindFunc(func(e *core.RequestEvent) error { e.Auth = user; return e.Next() })
			h := &Hub{}
			require.NoError(t, h.registerApiRoutes(&core.ServeEvent{App: app, Router: router}))
			mux, err := router.BuildMux()
			require.NoError(t, err)
			for _, path := range []string{"/api/containers/remove", "/api/beszel/containers/remove"} {
				for _, role := range []string{"admin", "user", ""} {
					user.Set("role", role)
					if role == "" {
						user = nil
					}
					response := httptest.NewRecorder()
					mux.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, path+"?container=invalid", nil))
					expected := http.StatusNotFound
					if available {
						expected = http.StatusBadRequest
						if role == "user" {
							expected = http.StatusForbidden
						}
						if role == "" {
							expected = http.StatusUnauthorized
						}
					}
					require.Equal(t, expected, response.Code, response.Body.String())
					if user == nil {
						user = core.NewRecord(collection)
					}
				}
			}
		})
	}
}
