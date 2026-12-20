//go:build testing

package megamind_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/stretchr/testify/require"
)

const (
	sessionOne   = "af2b15d0-7cf2-4dd2-933f-a28413f2df31"
	sessionTwo   = "b1c2d3e4-1111-4222-8333-444455556666"
	requestIDOne = "c0ffee00-dead-4bee-8fed-0123456789ab"
	requestIDTwo = "d1d2d3d4-2222-4333-8444-555566667777"
)

func omniUUIDn(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// writeProjects points OMNI_PROJECTS_FILE at a temporary projects.json.
func omniProjectsFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "projects.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	t.Setenv("OMNI_PROJECTS_FILE", path)
	return path
}

const omniProjectsSample = `{"version":1,"root_default":"~/Omni","projects":[
  {"id":"mainframe","title":"Mainframe","status":"active","repos":[{"url":"https://github.com/Omni-tech/Infra.git","path":"~/Omni/Infra"}]},
  {"id":"pi","title":"Assistente Pi","repos":[{"url":"git@github.com:omni-tech/pi.git","path":"~/Omni/pi"}]}
]}`

// admin returns a PB admin user token (the projects sync route requires it).
func omniAdminToken(t *testing.T, a *omniTestAPI) string {
	t.Helper()
	admin, err := beszelTests.CreateUserWithRole(a.app, "omni-admin@example.com", "password123", "admin")
	require.NoError(t, err)
	token, err := admin.NewAuthToken()
	require.NoError(t, err)
	return token
}

// TestOmniProjectsImport covers the projects.json import: repo_key
// normalisation, whole-file rejection on conflicts and admin-only sync.
func TestOmniProjectsImport(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	path := omniProjectsFile(t, omniProjectsSample)
	adminToken := omniAdminToken(t, a)

	omniJSON(t, a.request("POST", "/api/omni/projects/sync", a.token, nil), 403) // role user is not admin
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", "", nil), 401)
	synced := omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 200)
	require.Equal(t, float64(2), synced["projects"])

	list := a.tool(t, token, "list_projects", map[string]any{})
	items := list["items"].([]any)
	require.Len(t, items, 2)
	first := items[0].(map[string]any)
	require.Equal(t, "mainframe", first["id"])
	require.Equal(t, "Mainframe", first["title"])
	require.Equal(t, "active", first["status"])
	require.Equal(t, []any{"github.com/omni-tech/infra"}, first["repos"])
	require.Equal(t, []any{"github.com/omni-tech/pi"}, items[1].(map[string]any)["repos"])
	require.NotEmpty(t, first["synced_at"])

	// A repo claimed by two projects rejects the file; the last import stays.
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"projects":[
	  {"id":"mainframe","title":"Mainframe","repos":[{"url":"https://github.com/omni-tech/infra"}]},
	  {"id":"other","title":"Other","repos":[{"url":"https://github.com/Omni-tech/Infra"}]}]}`), 0o600))
	failed := omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 502)
	require.Contains(t, failed["error"].(map[string]any)["detail"], "belongs to projects")
	require.Len(t, a.tool(t, token, "list_projects", map[string]any{})["items"], 2)

	// No source configured at all is upstream_unavailable, not a rejected file.
	t.Setenv("OMNI_PROJECTS_FILE", "")
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 503)
	t.Setenv("OMNI_PROJECTS_FILE", path)

	// A project removed from the file disappears on the next import.
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"projects":[{"id":"pi","title":"Assistente Pi","status":"paused","repos":[]}]}`), 0o600))
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 200)
	list = a.tool(t, token, "list_projects", map[string]any{})
	require.Len(t, list["items"], 1)
	require.Equal(t, "paused", list["items"].([]any)[0].(map[string]any)["status"])
}

// syncRecorder is a ResponseWriter safe to read while the SSE handler streams.
type syncRecorder struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	header http.Header
	code   int
}

func (r *syncRecorder) Header() http.Header { return r.header }
func (r *syncRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.code = code
}
func (r *syncRecorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(b)
}
func (r *syncRecorder) Flush() {}
func (r *syncRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}
func (r *syncRecorder) status() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.code
}

// openStream starts GET /api/omni/events and returns the live recorder.
func (a *omniTestAPI) openStream(t *testing.T, token string) (*syncRecorder, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "https://mainframe.example/api/omni/events", nil).WithContext(ctx)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Authorization", "Bearer "+token)
	recorder := &syncRecorder{header: http.Header{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.mux.ServeHTTP(recorder, req)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool { return strings.Contains(recorder.body(), ": connected") }, 3*time.Second, 10*time.Millisecond,
		"SSE stream never flushed its preamble")
	return recorder, cancel
}

func omniStreamEvents(t *testing.T, r *syncRecorder) []map[string]any {
	t.Helper()
	events := []map[string]any{}
	for _, line := range strings.Split(r.body(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event))
		events = append(events, event)
	}
	return events
}
