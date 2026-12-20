//go:build testing

package megamind_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// seedRequest writes an mm_requests row directly, bypassing the tools: the
// starvation and quantity limits need dozens of records and the tool path is
// rate limited per device.
func (a *omniTestAPI) seedRequest(t *testing.T, fields map[string]any) *core.Record {
	t.Helper()
	col, err := a.app.FindCollectionByNameOrId("mm_requests")
	require.NoError(t, err)
	record := core.NewRecord(col)
	record.Set("from_session", sessionOne)
	record.Set("to_kind", "session")
	record.Set("to_value", sessionTwo)
	record.Set("title", "seeded")
	record.Set("body", "seeded")
	record.Set("status", "done")
	record.Set("expires_at", time.Now().Add(time.Hour))
	record.Set("updated_at", time.Now().Add(-time.Hour))
	for k, v := range fields {
		record.Set(k, v)
	}
	require.NoError(t, a.app.Save(record))
	return record
}

// M3: the MCP route itself is windowed per device (120 requests per minute).
func TestOmniMCPRateLimitPerDevice(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")

	limited := 0
	for range 130 {
		if a.request("POST", "/api/omni/mcp", tokenOne, omniRPCBody("ping", nil)).Code == 429 {
			limited++
		}
	}
	require.Positive(t, limited, "device never hit the /mcp window")
	require.LessOrEqual(t, limited, 10)
	// The window is per device: another credential of the same user is free.
	response := a.request("POST", "/api/omni/mcp", tokenTwo, omniRPCBody("ping", nil))
	require.Equal(t, 200, response.Code)
	require.Equal(t, "60", a.request("POST", "/api/omni/mcp", tokenOne, omniRPCBody("ping", nil)).Header().Get("Retry-After"))
}

// L1: an expired request is a conflict even before the 5-minute cron sweeps it.
func TestOmniRequestUpdateRejectsExpiredBeforeCron(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "hello", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "hello", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

	created := a.tool(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "About to expire", "body": "hurry", "request_id": requestIDOne})
	record, err := a.app.FindRecordById("mm_requests", created["id"].(string))
	require.NoError(t, err)
	record.Set("expires_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(record))

	require.Equal(t, "conflict", a.toolError(t, tokenTwo, "request_update", map[string]any{
		"session_id": sessionTwo, "id": record.Id, "status": "accepted"}))
	record, err = a.app.FindRecordById("mm_requests", record.Id)
	require.NoError(t, err)
	require.Equal(t, "expired", record.GetString("status"), "the update marks the deadline it found")
}

// L1/L2: concurrent updates of the same request never produce two winners, and
// concurrent creates with the same request_id always replay the first record.
func TestOmniConcurrentUpdateAndIdempotency(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "hello", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "hello", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

	// Eight parallel creates with the same (from_session, request_id).
	ids := make(chan string, 8)
	var start, done sync.WaitGroup
	start.Add(1)
	for range 8 {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			response := omniJSON(t, a.request("POST", "/api/omni/mcp", tokenOne,
				omniCall("request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo,
					"title": "Race", "body": "same request id", "request_id": requestIDOne})), 200)
			payload := omniToolPayload(t, response)
			if _, isError := payload["error"]; isError {
				ids <- "error:" + payload["error"].(map[string]any)["code"].(string)
				return
			}
			ids <- payload["id"].(string)
		}()
	}
	start.Done()
	done.Wait()
	close(ids)
	unique := map[string]struct{}{}
	for id := range ids {
		unique[id] = struct{}{}
	}
	require.Len(t, unique, 1, "concurrent request_create must always answer the same record: %v", unique)
	for id := range unique {
		require.NotContains(t, id, "error:")
	}
	count, err := a.app.CountRecords("mm_requests")
	require.NoError(t, err)
	require.EqualValues(t, 1, count)

	// Eight parallel updates: one accepted, the rest conflict.
	var id string
	for key := range unique {
		id = key
	}
	results := make(chan string, 8)
	var startUpdate, doneUpdate sync.WaitGroup
	startUpdate.Add(1)
	for i := range 8 {
		doneUpdate.Add(1)
		status := "accepted"
		if i%2 == 1 {
			status = "declined"
		}
		go func() {
			defer doneUpdate.Done()
			startUpdate.Wait()
			response := omniJSON(t, a.request("POST", "/api/omni/mcp", tokenTwo,
				omniCall("request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": status})), 200)
			payload := omniToolPayload(t, response)
			if _, isError := payload["error"]; isError {
				results <- "error"
				return
			}
			results <- payload["status"].(string)
		}()
	}
	startUpdate.Done()
	doneUpdate.Wait()
	close(results)
	winners := 0
	for result := range results {
		if result == "accepted" || result == "declined" {
			winners++
		}
	}
	require.Equal(t, 1, winners, "only one concurrent transition may win")
}

// L5/L6: an empty catalogue is rejected, and a source that cannot be read is
// upstream_unavailable without leaking the configured path.
func TestOmniProjectsSyncRejectsEmptyAndHidesSource(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	path := omniProjectsFile(t, omniProjectsSample)
	adminToken := omniAdminToken(t, a)
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 200)
	require.Len(t, a.tool(t, token, "projects_list", map[string]any{})["items"], 2)

	// Valid JSON, no projects: the previous catalogue stays.
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"projects":[]}`), 0o600))
	failed := omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 502)
	require.Contains(t, failed["error"].(map[string]any)["detail"], "no projects")
	require.Len(t, a.tool(t, token, "projects_list", map[string]any{})["items"], 2)

	// Missing version is still rejected.
	require.NoError(t, os.WriteFile(path, []byte(`{"projects":[{"id":"mainframe","title":"Mainframe","repos":[]}]}`), 0o600))
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 502)
	require.Len(t, a.tool(t, token, "projects_list", map[string]any{})["items"], 2)

	// Unreadable source: 503 and no path in the payload.
	secret := filepath.Join(t.TempDir(), "secret-catalogue.json")
	t.Setenv("OMNI_PROJECTS_FILE", secret)
	unavailable := omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 503)
	detail, _ := unavailable["error"].(map[string]any)["detail"].(string)
	require.NotContains(t, detail, secret)
	require.NotContains(t, detail, "secret-catalogue")
	require.Len(t, a.tool(t, token, "projects_list", map[string]any{})["items"], 2)

	// Same for an unreachable URL: the host never shows up in the answer.
	t.Setenv("OMNI_PROJECTS_FILE", "")
	t.Setenv("OMNI_PROJECTS_URL", "https://projects.invalid/private/catalogue.json")
	unavailable = omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 503)
	body := fmt.Sprint(unavailable)
	require.NotContains(t, body, "projects.invalid")
	require.NotContains(t, body, "catalogue.json")
}

// L7: Windows absolute paths are absolute paths.
func TestOmniPathsRejectWindowsAbsolute(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	for _, path := range []string{`C:\repo\x`, `c:/repo/x`, `\\server\share\x`, `\repo\x`, `Z:\x`} {
		require.Equal(t, "invalid_request", a.toolError(t, token, "hello", map[string]any{
			"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
			"label": "Gateway rewrite work", "paths": []any{path}}), path)
	}
	// Relative paths that merely look similar stay valid.
	item := a.register(t, token, map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
		"label": "Gateway rewrite work", "paths": []any{`docs/c:notes.md`, `internal/hub/omni_store.go`}})
	require.Len(t, item["paths"], 2)
}
