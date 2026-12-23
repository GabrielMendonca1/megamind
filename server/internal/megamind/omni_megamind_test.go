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

// TestOmniProjectsSeed: a company without projects starts from its catalog
// file: repo_key normalisation, whole-file rejection on conflicts. After that
// only an owner reads it again, while the company has no project of its own.
func TestOmniProjectsSeed(t *testing.T) {
	path := omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	items := a.tool(t, token, "list_projects", map[string]any{})["items"].([]any)
	require.Len(t, items, 2)
	first := items[0].(map[string]any)
	require.Equal(t, "mainframe", first["id"])
	require.Equal(t, "Mainframe", first["title"])
	require.Equal(t, "active", first["status"])
	require.Equal(t, []any{"github.com/omni-tech/infra"}, first["repos"])
	require.Equal(t, []any{"github.com/omni-tech/pi"}, items[1].(map[string]any)["repos"])
	require.NotEmpty(t, first["synced_at"])
	const sync = "/api/omni/projects/sync"
	boss, err := beszelTests.CreateUser(a.app, "boss@example.com", "")
	require.NoError(t, err)
	setMember(t, a, boss, "owner", true)
	owner, err := boss.NewAuthToken()
	require.NoError(t, err)
	omniJSON(t, a.request("POST", sync, "", nil), 401)
	omniJSON(t, a.request("POST", sync, token, nil), 401)
	omniJSON(t, a.request("POST", sync, a.token, nil), 403)
	// An owner reads the file again: it is the whole list.
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"projects":[
	  {"id":"mainframe","title":"Renamed","repos":[{"url":"https://github.com/omni-tech/infra"}]},
	  {"id":"new-one","title":"New","repos":[{"url":"https://github.com/omni-tech/new"}]}]}`), 0o600))
	require.Equal(t, float64(2), omniJSON(t, a.request("POST", sync, owner, nil), 200)["projects"])
	items = a.tool(t, token, "list_projects", map[string]any{})["items"].([]any)
	require.Len(t, items, 2)
	require.Equal(t, "Renamed", items[0].(map[string]any)["title"])
	require.Equal(t, "new-one", items[1].(map[string]any)["id"])
	// A file that is wrong or gone changes nothing.
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"projects":[]}`), 0o600))
	omniJSON(t, a.request("POST", sync, owner, nil), 502)
	require.NoError(t, os.Remove(path))
	gone := a.request("POST", sync, owner, nil)
	omniJSON(t, gone, 503)
	require.NotContains(t, gone.Body.String(), path)
	require.Len(t, a.tool(t, token, "list_projects", map[string]any{})["items"], 2)
	// A project of the company's own is never lost to an import.
	require.NoError(t, os.WriteFile(path, []byte(omniProjectsSample), 0o600))
	omniJSON(t, a.request("POST", "/api/omni/projects", token, map[string]any{"repo_url": "https://github.com/omni-tech/ours"}), 200)
	omniJSON(t, a.request("POST", sync, owner, nil), 409)
	require.Len(t, a.tool(t, token, "list_projects", map[string]any{})["items"], 3)

	for name, content := range map[string]string{
		"a repo claimed by two projects": `{"version":1,"projects":[
	  {"id":"mainframe","title":"Mainframe","repos":[{"url":"https://github.com/omni-tech/infra"}]},
	  {"id":"other","title":"Other","repos":[{"url":"https://github.com/Omni-tech/Infra"}]}]}`,
		"no projects": `{"version":1,"projects":[]}`,
		"no version":  `{"projects":[{"id":"mainframe","title":"Mainframe","repos":[]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			a := newOmniTestAPI(t)
			token, _ := a.enroll(t)
			require.Empty(t, a.tool(t, token, "list_projects", map[string]any{})["items"])
		})
	}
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
