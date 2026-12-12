//go:build testing

package megamind_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniPrioritiesList(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	omniProjectsFile(t, `{"version":1,"projects":[
 {"id":"blocked","title":"Blocked","repos":[{"url":"https://github.com/a/blocked"}]},
 {"id":"zero","title":"Zero","repos":[{"url":"https://github.com/a/zero"}]},
 {"id":"done","title":"Done","repos":[{"url":"https://github.com/a/done"}]},
 {"id":"empty","title":"Empty","repos":[{"url":"https://github.com/a/empty"}]}]}`)
	var upstreamFailed atomic.Bool
	var version atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if upstreamFailed.Load() {
			w.WriteHeader(500)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "STATUS.md") {
			w.WriteHeader(404)
			return
		}
		text := ""
		switch {
		case strings.Contains(r.URL.Path, "/blocked/"):
			text = fmt.Sprintf("## Prioridade: B%d\n- [x] A\n- [ ] B (bloq. WGS)", version.Load())
		case strings.Contains(r.URL.Path, "/zero/"):
			text = "## Prioridade: Z\n- [ ] A"
		case strings.Contains(r.URL.Path, "/done/"):
			text = "## Prioridade: D\n- [x] A"
		}
		_, _ = w.Write([]byte(text))
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()
	t.Setenv("OMNI_GITHUB_TOKEN", "test-token")
	admin := omniAdminToken(t, a)
	sync := func() { omniJSON(t, a.request("POST", "/api/omni/projects/sync", admin, nil), 200) }
	stream, _ := a.openStream(t, token)
	sync()
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, stream)) == 5 }, 3*time.Second, 10*time.Millisecond)
	for _, event := range omniStreamEvents(t, stream) {
		require.Equal(t, "priority", event["kind"])
		require.NotEmpty(t, event["id"])
	}
	omniJSON(t, a.request("POST", "/api/omni/mcp", "", omniCall("priorities_list", nil)), 401)
	omniJSON(t, a.request("POST", "/api/omni/mcp", a.token, omniCall("priorities_list", nil)), 401)
	require.Equal(t, "invalid_request", a.toolError(t, token, "priorities_list", map[string]any{"project": "blocked"}))
	a.tool(t, token, "time_report", map[string]any{"days": []any{map[string]any{"project_id": "blocked", "date": time.Now().UTC().Format("2006-01-02"), "seconds": 3600},
		map[string]any{"project_id": "blocked", "date": time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02"), "seconds": 3600},
		map[string]any{"project_id": "blocked", "date": time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02"), "seconds": 3600}}})
	items := a.tool(t, token, "priorities_list", nil)["projects"].([]any)
	require.Len(t, items, 4)
	for i, id := range []string{"blocked", "zero", "done", "empty"} {
		require.Equal(t, id, items[i].(map[string]any)["project_id"])
	}
	first := items[0].(map[string]any)
	require.Equal(t, 2.0, first["hours_7d_total"])
	require.NotNil(t, first["started_at"])
	require.Equal(t, 50.0, first["percent"])
	require.Len(t, first["recent_events"], 2)
	require.Nil(t, items[3].(map[string]any)["title"])
	events, err := a.app.FindAllRecords("mm_priority_events")
	require.NoError(t, err)
	require.Len(t, events, 5)
	sync()
	again, err := a.app.FindAllRecords("mm_priority_events")
	require.NoError(t, err)
	require.Len(t, again, len(events))
	require.Len(t, omniStreamEvents(t, stream), 5)
	upstreamFailed.Store(true)
	sync()
	failed, err := a.app.FindAllRecords("mm_priority_events")
	require.NoError(t, err)
	require.Len(t, failed, 5)
	require.Len(t, omniStreamEvents(t, stream), 5)
	require.Equal(t, 50.0, a.tool(t, token, "priorities_list", nil)["projects"].([]any)[0].(map[string]any)["percent"])
	// A failed history insert must roll back the context/snapshot and emit no SSE.
	upstreamFailed.Store(false)
	version.Store(1)
	hook := a.app.OnRecordCreate("mm_priority_events").BindFunc(func(e *core.RecordEvent) error { return errors.New("test history failure") })
	sync()
	a.app.OnRecordCreate("mm_priority_events").Unbind(hook)
	require.Equal(t, "B0", a.tool(t, token, "priorities_list", nil)["projects"].([]any)[0].(map[string]any)["title"])
	require.Len(t, omniStreamEvents(t, stream), 5)
	for n := int32(1); n <= 5; n++ {
		version.Store(n)
		sync()
	}
	recent := a.tool(t, token, "priorities_list", nil)["projects"].([]any)[0].(map[string]any)["recent_events"].([]any)
	require.Len(t, recent, 5)
	for _, event := range recent {
		require.NotEqual(t, "started", event.(map[string]any)["kind"])
	}
	// Human reads, locked client writes (including device credentials).
	for _, credential := range []string{"", token} {
		require.Equal(t, 0.0, omniJSON(t, a.request("GET", "/api/collections/mm_priority_events/records", credential, nil), 200)["totalItems"])
	}
	omniJSON(t, a.request("GET", "/api/collections/mm_priority_events/records", a.token, nil), 200)
	omniJSON(t, a.request("POST", "/api/collections/mm_priority_events/records", a.token, map[string]any{"project": "blocked", "kind": "started"}), 403)
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	owner, err := a.app.FindRecordById("users", device.GetString("owner"))
	require.NoError(t, err)
	owner.Set("role", "readonly")
	require.NoError(t, a.app.Save(owner))
	a.tool(t, token, "priorities_list", nil)
	omniJSON(t, a.request("POST", "/api/omni/devices/"+deviceID+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniCall("priorities_list", nil)), 401)
}
