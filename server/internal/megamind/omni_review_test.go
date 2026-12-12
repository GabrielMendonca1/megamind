//go:build testing

package megamind_test

import (
	"bufio"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// M1: an inbox page of 50 must not be consumed by records the session already
// acknowledged, otherwise newer request updates never reach the requester.
func TestOmniInboxNoStarvationFromNotifiedRecords(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

	// 60 older requests of this session, all already notified.
	for i := range 60 {
		a.seedRequest(t, map[string]any{
			"request_id": omniUUIDn(500 + i), "status": "done", "notified_status": "done",
			"updated_at": time.Now().Add(-time.Duration(60-i) * time.Minute),
		})
	}
	// 60 approvals of this session, all already notified.
	col, err := a.app.FindCollectionByNameOrId("mm_approvals")
	require.NoError(t, err)
	for i := range 60 {
		approval := core.NewRecord(col)
		approval.Set("session", sessionOne)
		approval.Set("action", "other")
		approval.Set("summary", "seeded")
		approval.Set("status", "approved")
		approval.Set("notified_status", "approved")
		approval.Set("request_id", omniUUIDn(700+i))
		approval.Set("expires_at", time.Now().Add(time.Hour))
		require.NoError(t, a.app.Save(approval))
	}

	created := a.tool(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "Fresh request", "body": "answer me", "request_id": requestIDOne})
	a.tool(t, tokenTwo, "request_update", map[string]any{"session_id": sessionTwo, "id": created["id"].(string), "status": "accepted"})

	// A fresh approval decision on top of the 60 notified ones.
	approval := a.tool(t, tokenOne, "approval_request", map[string]any{
		"session_id": sessionOne, "action": "push", "summary": "push the branch", "request_id": requestIDTwo})

	kinds := map[string]string{}
	for _, item := range a.tool(t, tokenOne, "inbox", map[string]any{"session_id": sessionOne})["items"].([]any) {
		entry := item.(map[string]any)
		kinds[entry["kind"].(string)] = entry["id"].(string)
	}
	require.Equal(t, created["id"], kinds["request_update"], "new request update starved by notified records")
	require.Equal(t, approval["id"], kinds["approval_decision"], "new approval decision starved by notified records")
}

// M2: apis.Serve sets WriteTimeout 5 min; the stream must clear its write
// deadline or every write after it fails and the client reconnects forever.
func TestOmniEventStreamClearsWriteDeadline(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

	server := httptest.NewUnstartedServer(a.mux)
	server.Config.WriteTimeout = 300 * time.Millisecond
	server.StartTLS()
	defer server.Close()

	req, err := http.NewRequest("GET", server.URL+"/api/omni/events", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+tokenTwo)
	res, err := server.Client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	reader := bufio.NewReader(res.Body)
	preamble, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, preamble, ": connected")

	// Past the server WriteTimeout: without the deadline reset the next write
	// fails and the handler returns.
	time.Sleep(600 * time.Millisecond)
	sent := a.tool(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": sessionTwo, "body": "late hint", "request_id": requestIDOne})

	lines := make(chan string, 4)
	go func() {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				close(lines)
				return
			}
			lines <- line
		}
	}()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-lines:
			require.True(t, ok, "stream closed after the server WriteTimeout")
			if strings.HasPrefix(line, "data: ") {
				require.Contains(t, line, sent["message_id"].(string))
				return
			}
		case <-deadline:
			t.Fatal("no event delivered after the server WriteTimeout")
		}
	}
}

// M3: quantity caps per destination/session and a per-device window on /mcp.
func TestOmniQuantityLimits(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

	// 100 open requests to the same destination close the destination.
	for i := range 100 {
		a.seedRequest(t, map[string]any{"request_id": omniUUIDn(1000 + i), "status": "sent", "from_session": sessionTwo, "to_value": sessionTwo})
	}
	require.Equal(t, "rate_limited", a.toolError(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "One too many", "body": "no room", "request_id": requestIDOne}))
	// A closed request frees the slot.
	closed, err := a.app.FindFirstRecordByFilter("mm_requests", "request_id = {:r}", map[string]any{"r": omniUUIDn(1000)})
	require.NoError(t, err)
	closed.Set("status", "done")
	require.NoError(t, a.app.Save(closed))
	a.tool(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "Now it fits", "body": "room again", "request_id": requestIDOne})

	// Legacy pending rows do not block new compatibility approvals.
	col, err := a.app.FindCollectionByNameOrId("mm_approvals")
	require.NoError(t, err)
	for i := range 50 {
		approval := core.NewRecord(col)
		approval.Set("session", sessionOne)
		approval.Set("action", "other")
		approval.Set("summary", "seeded")
		approval.Set("status", "pending")
		approval.Set("request_id", omniUUIDn(2000+i))
		approval.Set("expires_at", time.Now().Add(time.Hour))
		require.NoError(t, a.app.Save(approval))
	}
	approved := a.tool(t, tokenOne, "approval_request", map[string]any{
		"session_id": sessionOne, "action": "push", "summary": "compatibility approval", "request_id": requestIDTwo})
	require.Equal(t, "approved", approved["status"])

	// 200 handoffs per session per day.
	handoffCol, err := a.app.FindCollectionByNameOrId("mm_handoffs")
	require.NoError(t, err)
	for range 200 {
		handoff := core.NewRecord(handoffCol)
		handoff.Set("session", sessionOne)
		handoff.Set("summary", "seeded")
		handoff.Set("created_at", time.Now().Add(-time.Hour))
		require.NoError(t, a.app.Save(handoff))
	}
	require.Equal(t, "rate_limited", a.toolError(t, tokenOne, "handoff", map[string]any{
		"session_id": sessionOne, "summary": "one handoff too many"}))
	// Handoffs older than the rolling day do not count.
	old, err := a.app.FindFirstRecordByFilter("mm_handoffs", "session = {:s}", map[string]any{"s": sessionOne})
	require.NoError(t, err)
	old.Set("created_at", time.Now().Add(-48*time.Hour))
	require.NoError(t, a.app.Save(old))
	require.NotEmpty(t, a.tool(t, tokenOne, "handoff", map[string]any{"session_id": sessionOne, "summary": "fits again"})["id"])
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
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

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

// Human decisions cannot change an auto-approved record, even after its deadline.
func TestOmniApprovalDecideConflicts(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	a.tool(t, token, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Deploying the hub"})

	approval := a.tool(t, token, "approval_request", map[string]any{
		"session_id": sessionOne, "action": "deploy", "summary": "deploy to production", "request_id": requestIDOne})
	record, err := a.app.FindRecordById("mm_approvals", approval["id"].(string))
	require.NoError(t, err)
	record.Set("expires_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(record))

	omniJSON(t, a.request("POST", "/api/omni/approvals/"+record.Id+"/decide", a.token, map[string]any{"decision": "approved", "confirm": true}), 409)
	record, err = a.app.FindRecordById("mm_approvals", record.Id)
	require.NoError(t, err)
	require.Equal(t, "approved", record.GetString("status"))

	// The requesting session learns about it through the inbox (same record the
	// SSE approval_decision event points at).
	items := a.tool(t, token, "inbox", map[string]any{"session_id": sessionOne})["items"].([]any)
	require.Len(t, items, 1)
	require.Equal(t, "approval_decision", items[0].(map[string]any)["kind"])
	require.Equal(t, "approved", items[0].(map[string]any)["status"])

	// Old pending rows cannot re-enable human approval after an upgrade.
	record.Set("status", "pending")
	require.NoError(t, a.app.Save(record))
	omniJSON(t, a.request("POST", "/api/omni/approvals/"+record.Id+"/decide", a.token, map[string]any{"decision": "approved", "confirm": true}), 409)
	record, err = a.app.FindRecordById("mm_approvals", record.Id)
	require.NoError(t, err)
	require.Equal(t, "pending", record.GetString("status"), "decide does not mutate legacy rows")
}

// L1/L2: concurrent updates of the same request never produce two winners, and
// concurrent creates with the same request_id always replay the first record.
func TestOmniConcurrentUpdateAndIdempotency(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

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

// L3: reply_to / related_request only accept requests the caller is part of.
func TestOmniRelatedRequestBelongsToCaller(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	_, _, tokenThree := omniChatPartner(t, a, "bystander@example.com", "bystander", "Third workstation")
	sessionThree := omniUUIDn(33)
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})
	a.tool(t, tokenThree, "register_agent", map[string]any{"session_id": sessionThree, "project_id": "mainframe", "harness": "pi", "label": "Bystander session here"})

	created := a.tool(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "Private thread", "body": "between one and two", "request_id": requestIDOne})
	id := created["id"].(string)

	// A different owner is neither creator nor addressee. Another session
	// of the addressee owner may answer (covered by the legacy reply test).
	require.Equal(t, "not_found", a.toolError(t, tokenThree, "send_message", map[string]any{
		"from_session": sessionThree, "to": sessionOne, "body": "butting in", "request_id": omniUUIDn(41), "reply_to": id}))
	require.Equal(t, "not_found", a.toolError(t, tokenThree, "approval_request", map[string]any{
		"session_id": sessionThree, "action": "push", "summary": "approve somebody else's request", "request_id": omniUUIDn(42), "related_request": id}))

	// Addressee and creator may both reference it.
	a.tool(t, tokenTwo, "send_message", map[string]any{
		"from_session": sessionTwo, "to": sessionOne, "body": "on it", "request_id": omniUUIDn(43), "reply_to": id})
	approval := a.tool(t, tokenOne, "approval_request", map[string]any{
		"session_id": sessionOne, "action": "push", "summary": "push what the thread asked", "request_id": omniUUIDn(44), "related_request": id})
	require.Equal(t, id, approval["related_request"])
}

// L4: a repeated acknowledge writes nothing (no redundant SSE/realtime event).
func TestOmniAcknowledgeOnlyWritesOnChange(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

	created := a.tool(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "Ack twice", "body": "please accept", "request_id": requestIDOne})
	id := created["id"].(string)
	a.tool(t, tokenTwo, "request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
	a.tool(t, tokenOne, "acknowledge", map[string]any{"session_id": sessionOne, "ids": []any{id}})

	request, err := a.app.FindRecordById("mm_requests", id)
	require.NoError(t, err)
	stamp := request.GetDateTime("updated").String()

	approval := a.tool(t, tokenOne, "approval_request", map[string]any{
		"session_id": sessionOne, "action": "push", "summary": "push the branch", "request_id": requestIDTwo})
	a.tool(t, tokenOne, "acknowledge", map[string]any{"session_id": sessionOne, "ids": []any{approval["id"]}})
	decided, err := a.app.FindRecordById("mm_approvals", approval["id"].(string))
	require.NoError(t, err)
	approvalStamp := decided.GetDateTime("updated").String()

	time.Sleep(1100 * time.Millisecond) // PB stores updated with second precision
	acked := a.tool(t, tokenOne, "acknowledge", map[string]any{"session_id": sessionOne, "ids": []any{id, approval["id"]}})
	require.Len(t, acked["acknowledged"], 2)

	request, err = a.app.FindRecordById("mm_requests", id)
	require.NoError(t, err)
	require.Equal(t, stamp, request.GetDateTime("updated").String(), "repeated acknowledge rewrote the request")
	decided, err = a.app.FindRecordById("mm_approvals", approval["id"].(string))
	require.NoError(t, err)
	require.Equal(t, approvalStamp, decided.GetDateTime("updated").String(), "repeated acknowledge rewrote the approval")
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
		require.Equal(t, "invalid_request", a.toolError(t, token, "register_agent", map[string]any{
			"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
			"label": "Gateway rewrite work", "paths": []any{path}}), path)
	}
	// Relative paths that merely look similar stay valid.
	item := a.tool(t, token, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi",
		"label": "Gateway rewrite work", "paths": []any{`docs/c:notes.md`, `internal/hub/omni_store.go`}})
	require.Len(t, item["paths"], 2)
}
