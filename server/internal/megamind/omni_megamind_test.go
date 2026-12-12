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

	"github.com/henrygd/beszel/internal/megamind"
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

	list := a.tool(t, token, "projects_list", map[string]any{})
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
	require.Len(t, a.tool(t, token, "projects_list", map[string]any{})["items"], 2)

	// No source configured at all is upstream_unavailable, not a rejected file.
	t.Setenv("OMNI_PROJECTS_FILE", "")
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 503)
	t.Setenv("OMNI_PROJECTS_FILE", path)

	// A project removed from the file disappears on the next import.
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"projects":[{"id":"pi","title":"Assistente Pi","status":"paused","repos":[]}]}`), 0o600))
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", adminToken, nil), 200)
	list = a.tool(t, token, "projects_list", map[string]any{})
	require.Len(t, list["items"], 1)
	require.Equal(t, "paused", list["items"].([]any)[0].(map[string]any)["status"])
}

// TestOmniPresenceOverlaps covers the amended overlap rule: same project, path
// intersection on any branch, with owner_name and same_branch.
func TestOmniPresenceOverlaps(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, deviceOne := a.enroll(t)
	tokenTwo, deviceTwo := a.enrollLabeled(t, "Second workstation")
	require.NotEqual(t, deviceOne, deviceTwo)

	first := a.tool(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work",
		"branch": "feat/server", "paths": []any{"internal/hub/omni_store.go", "docs/README.md"}})
	require.Empty(t, first["overlaps"])
	require.Equal(t, "omni-user", first["owner_name"])
	require.Equal(t, "Engineering laptop", first["device_label"])
	require.Equal(t, "active", first["status"])

	// Different branch, intersecting path: still an overlap, same_branch false.
	second := a.tool(t, tokenTwo, "register_agent", map[string]any{
		"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex", "label": "Documentation pass",
		"branch": "feat/ui", "paths": []any{"docs/README.md", "internal/site/app.tsx"}})
	overlaps := second["overlaps"].([]any)
	require.Len(t, overlaps, 1)
	overlap := overlaps[0].(map[string]any)
	require.Equal(t, sessionOne, overlap["session_id"])
	require.Equal(t, "Gateway rewrite work", overlap["label"])
	require.Equal(t, "omni-user", overlap["owner_name"])
	require.Equal(t, "feat/server", overlap["branch"])
	require.Equal(t, false, overlap["same_branch"])
	require.Equal(t, []any{"docs/README.md"}, overlap["paths"])

	// Same branch now: same_branch true.
	second = a.tool(t, tokenTwo, "register_agent", map[string]any{
		"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex", "label": "Documentation pass",
		"branch": "feat/server", "paths": []any{"docs/README.md"}})
	require.Equal(t, true, second["overlaps"].([]any)[0].(map[string]any)["same_branch"])

	// No shared path: no overlap, even on the same branch.
	third := a.tool(t, tokenTwo, "register_agent", map[string]any{
		"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex", "label": "Documentation pass",
		"branch": "feat/server", "paths": []any{"internal/site/app.tsx"}})
	require.Empty(t, third["overlaps"])
	// Another project never overlaps.
	require.Empty(t, a.tool(t, tokenTwo, "register_agent", map[string]any{
		"session_id": sessionTwo, "project_id": "pi", "harness": "codex", "label": "Documentation pass",
		"branch": "feat/server", "paths": []any{"docs/README.md"}})["overlaps"])

	// list_agents carries owner_name/device_label for humans and agents.
	agents := a.tool(t, tokenOne, "list_agents", map[string]any{})["items"].([]any)
	require.Len(t, agents, 2)
	for _, item := range agents {
		require.NotEmpty(t, item.(map[string]any)["owner_name"])
		require.NotEmpty(t, item.(map[string]any)["device_label"])
	}
	require.Len(t, a.tool(t, tokenOne, "list_agents", map[string]any{"project_id": "pi"})["items"], 1)

	// A session belongs to the device that created it.
	require.Equal(t, "forbidden", a.toolError(t, tokenTwo, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Stolen session id"}))
	// Argument bounds.
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "paths": []any{"/etc/passwd"}}))
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "paths": []any{"../secrets"}}))
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "branch": strings.Repeat("b", 121)}))
}

func TestOmniRequestCreateSameDeviceSessions(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Origin session"})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "label": "Cross-project session", "project_id": "other-project"})
	omniHello(t, a, token, map[string]any{"session_id": coreSessionTwin, "label": "Same-project session"})

	args := map[string]any{"from_session": sessionOne, "to": sessionTwo, "title": "Cross-project task", "body": "Please review", "request_id": requestIDOne}
	created := a.tool(t, token, "request_create", args)
	require.Equal(t, "mainframe", created["project_id"], "request metadata still defaults to the source project")
	require.Empty(t, a.tool(t, token, "inbox", map[string]any{"session_id": sessionOne})["items"])
	require.Empty(t, a.tool(t, token, "inbox", map[string]any{"session_id": coreSessionTwin})["items"])
	items := a.tool(t, token, "inbox", map[string]any{"session_id": sessionTwo})["items"].([]any)
	require.Len(t, items, 1)
	require.Equal(t, created["id"], items[0].(map[string]any)["id"])

	args["request_id"] = requestIDTwo
	for _, to := range []string{sessionOne, "device:" + deviceID} {
		args["to"] = to
		args["project_id"] = "other-project"
		require.Equal(t, "invalid_request", a.toolError(t, token, "request_create", args))
	}
	// Another session on the same project already worked and still does.
	delete(args, "project_id")
	args["to"] = coreSessionTwin
	require.Equal(t, "sent", a.tool(t, token, "request_create", args)["status"])
}

func TestOmniRequestCycleAndHandoff(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, deviceTwo := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here", "branch": "feat/worker", "paths": []any{"internal/hub/omni_store.go"}})

	created := a.tool(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "Review the dispatcher", "body": "Please review internal/hub/omni_store.go", "request_id": requestIDOne})
	id := created["id"].(string)
	require.Equal(t, "sent", created["status"])
	require.Equal(t, false, created["replayed"])
	require.Equal(t, "mainframe", created["project_id"])

	// Idempotent by (from_session, request_id).
	replay := a.tool(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionTwo, "title": "Review the dispatcher", "body": "duplicate", "request_id": requestIDOne})
	require.Equal(t, id, replay["id"])
	require.Equal(t, true, replay["replayed"])
	require.Equal(t, "Please review internal/hub/omni_store.go", replay["body"])

	// A request never addresses its own session or device.
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": sessionOne, "title": "Self", "body": "no", "request_id": requestIDTwo}))
	require.Equal(t, "not_found", a.toolError(t, tokenOne, "request_create", map[string]any{
		"from_session": sessionOne, "to": omniUUIDn(9), "title": "Ghost", "body": "no", "request_id": requestIDTwo}))

	// The recipient sees it in the inbox exactly once per delivery cycle.
	inbox := a.tool(t, tokenTwo, "inbox", map[string]any{"session_id": sessionTwo})["items"].([]any)
	require.Len(t, inbox, 1)
	item := inbox[0].(map[string]any)
	require.Equal(t, "request", item["kind"])
	require.Equal(t, id, item["id"])
	require.Equal(t, "Requester session here", item["from_label"])

	// Only the recipient may update, and only through allowed transitions.
	require.Equal(t, "forbidden", a.toolError(t, tokenOne, "request_update", map[string]any{"session_id": sessionOne, "id": id, "status": "accepted"}))
	require.Equal(t, "conflict", a.toolError(t, tokenTwo, "request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": "done"}))
	accepted := a.tool(t, tokenTwo, "request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"})
	require.Equal(t, "accepted", accepted["status"])
	require.Equal(t, sessionTwo, accepted["handled_by_session"])
	require.Equal(t, "conflict", a.toolError(t, tokenTwo, "request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": "declined"}))

	// Accepting removes it from the recipient inbox and notifies the requester.
	require.Empty(t, a.tool(t, tokenTwo, "inbox", map[string]any{"session_id": sessionTwo})["items"])
	updates := a.tool(t, tokenOne, "inbox", map[string]any{"session_id": sessionOne})["items"].([]any)
	require.Len(t, updates, 1)
	require.Equal(t, "request_update", updates[0].(map[string]any)["kind"])
	require.Equal(t, "accepted", updates[0].(map[string]any)["status"])
	// Until acknowledged it is redelivered; after acknowledging it is gone.
	require.Len(t, a.tool(t, tokenOne, "inbox", map[string]any{"session_id": sessionOne})["items"], 1)
	acked := a.tool(t, tokenOne, "acknowledge", map[string]any{"session_id": sessionOne, "ids": []any{id}})
	require.Equal(t, []any{id}, acked["acknowledged"])
	require.Empty(t, a.tool(t, tokenOne, "inbox", map[string]any{"session_id": sessionOne})["items"])

	// Finishing with a result records a handoff automatically (amendment 7).
	done := a.tool(t, tokenTwo, "request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": "done", "result": "Reviewed; two comments on the dispatcher."})
	require.Equal(t, "done", done["status"])
	handoffID, ok := done["handoff_id"].(string)
	require.True(t, ok)
	handoff, err := a.app.FindRecordById("mm_handoffs", handoffID)
	require.NoError(t, err)
	require.Equal(t, "Reviewed; two comments on the dispatcher.", handoff.GetString("summary"))
	require.Equal(t, "feat/worker", handoff.GetString("branch"))
	require.Equal(t, deviceTwo, handoff.GetString("device"))

	// requests_list boxes.
	outbox := a.tool(t, tokenOne, "requests_list", map[string]any{"session_id": sessionOne, "box": "outbox"})["items"].([]any)
	require.Len(t, outbox, 1)
	require.Equal(t, "done", outbox[0].(map[string]any)["status"])
	require.Len(t, a.tool(t, tokenTwo, "requests_list", map[string]any{"session_id": sessionTwo, "box": "inbox", "status": "done"})["items"], 1)
	require.Empty(t, a.tool(t, tokenTwo, "requests_list", map[string]any{"session_id": sessionTwo, "box": "outbox"})["items"])

	// Explicit handoff tool.
	explicit := a.tool(t, tokenTwo, "handoff", map[string]any{"session_id": sessionTwo, "summary": "Stopping here; rebase pending.", "branch": "feat/worker", "paths": []any{"internal/hub/omni_store.go"}})
	require.NotEmpty(t, explicit["id"])
	count, err := a.app.CountRecords("mm_handoffs")
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
}

func TestOmniMessagesInboxAndAcknowledge(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, deviceTwo := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here", "inbox_pin": true})

	sent := a.tool(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": sessionTwo, "body": "hello", "request_id": requestIDOne})
	require.Equal(t, "queued", sent["status"])
	require.Equal(t, false, sent["replayed"])
	messageID := sent["message_id"].(string)
	require.Regexp(t, `^[a-z0-9]{15}$`, messageID)

	replay := a.tool(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": sessionTwo, "body": "hello again", "request_id": requestIDOne})
	require.Equal(t, messageID, replay["message_id"])
	require.Equal(t, true, replay["replayed"])

	// device: and actor: addressing reach the same session.
	a.tool(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": "device:" + deviceTwo, "body": "by device", "request_id": requestIDTwo})
	a.tool(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + a.user.Id, "body": "by actor", "request_id": omniUUIDn(3)})

	require.Empty(t, a.tool(t, tokenOne, "inbox", map[string]any{"session_id": sessionOne})["items"], "only the elected session receives actor items")

	inbox := a.tool(t, tokenTwo, "inbox", map[string]any{"session_id": sessionTwo})["items"].([]any)
	require.Len(t, inbox, 3)
	bodies := []string{}
	ids := []any{}
	for _, item := range inbox {
		entry := item.(map[string]any)
		require.Equal(t, "message", entry["kind"])
		require.Equal(t, "omni-user", entry["from_owner_name"])
		bodies = append(bodies, entry["body"].(string))
		ids = append(ids, entry["id"])
	}
	require.Equal(t, []string{"hello", "by device", "by actor"}, bodies)

	// Acknowledgement takes string ids and is idempotent.
	acked := a.tool(t, tokenTwo, "acknowledge", map[string]any{"session_id": sessionTwo, "ids": ids})
	require.Len(t, acked["acknowledged"], 3)
	require.Empty(t, a.tool(t, tokenTwo, "inbox", map[string]any{"session_id": sessionTwo})["items"])
	unknown := a.tool(t, tokenTwo, "acknowledge", map[string]any{"session_id": sessionTwo, "ids": []any{"aaaaaaaaaaaaaaa"}})
	require.Equal(t, []any{"aaaaaaaaaaaaaaa"}, unknown["unknown"])

	// Bounds and ownership.
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": sessionOne, "body": "self", "request_id": omniUUIDn(4)}))
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": sessionTwo, "body": strings.Repeat("a", 8193), "request_id": omniUUIDn(5)}))
	require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": sessionTwo, "body": "bad\x00byte", "request_id": omniUUIDn(5)}))
	require.Equal(t, "forbidden", a.toolError(t, tokenTwo, "send_message", map[string]any{"from_session": sessionOne, "to": sessionTwo, "body": "spoof", "request_id": omniUUIDn(6)}))
	require.Equal(t, "not_found", a.toolError(t, tokenOne, "inbox", map[string]any{"session_id": omniUUIDn(7)}))

	// Conversations are never exposed by the PB collection API.
	// Rules are nil: the collection API answers 403 for every authenticated user.
	require.Equal(t, 403, a.request("GET", "/api/collections/mm_messages/records", a.token, nil).Code)
	agents := omniJSON(t, a.request("GET", "/api/collections/mm_agents/records", a.token, nil), 200)
	require.EqualValues(t, 2, agents["totalItems"])
	require.Equal(t, 200, a.request("GET", "/api/collections/mm_requests/records", a.token, nil).Code)
	// A guest never matches the auth rule, so the list is filtered to nothing.
	guest := omniJSON(t, a.request("GET", "/api/collections/mm_agents/records", "", nil), 200)
	require.EqualValues(t, 0, guest["totalItems"])
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_agents/records/"+agents["items"].([]any)[0].(map[string]any)["id"].(string), "", nil).Code)
}

func TestOmniApprovalAutoApproved(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	a.tool(t, token, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Deploying the hub"})

	approval := a.tool(t, token, "approval_request", map[string]any{
		"session_id": sessionOne, "action": "push", "summary": "git push feat/server to origin",
		"detail": "branch feat/server, paths internal/hub", "request_id": requestIDOne})
	id := approval["id"].(string)
	require.Equal(t, "approved", approval["status"])
	require.Equal(t, "self", approval["authority"])
	require.Equal(t, "self", approval["decision_kind"])
	require.Equal(t, "megamind", approval["decided_by_name"])
	require.Equal(t, "approvals disabled", approval["note"])
	require.NotEmpty(t, approval["decided_at"])
	replay := a.tool(t, token, "approval_request", map[string]any{
		"session_id": sessionOne, "action": "push", "summary": "git push feat/server to origin", "request_id": requestIDOne})
	require.Equal(t, id, replay["id"])
	require.Equal(t, true, replay["replayed"])

	// An agent credential can never decide: it is not a PB auth token.
	omniJSON(t, a.request("POST", "/api/omni/approvals/"+id+"/decide", token, map[string]any{"decision": "approved", "confirm": true}), 401)
	omniJSON(t, a.request("POST", "/api/omni/approvals/"+id+"/decide", "", map[string]any{"decision": "approved", "confirm": true}), 401)
	// confirm and decision are mandatory.
	omniJSON(t, a.request("POST", "/api/omni/approvals/"+id+"/decide", a.token, map[string]any{"decision": "approved"}), 400)
	omniJSON(t, a.request("POST", "/api/omni/approvals/"+id+"/decide", a.token, map[string]any{"decision": "maybe", "confirm": true}), 400)

	// Human decisions cannot alter the compatibility approval.
	omniJSON(t, a.request("POST", "/api/omni/approvals/"+id+"/decide", a.token, map[string]any{"decision": "denied", "confirm": true}), 409)

	// The decision reaches the requesting session through the inbox.
	items := a.tool(t, token, "inbox", map[string]any{"session_id": sessionOne})["items"].([]any)
	require.Len(t, items, 1)
	decision := items[0].(map[string]any)
	require.Equal(t, "approval_decision", decision["kind"])
	require.Equal(t, "approved", decision["status"])
	require.Equal(t, "approvals disabled", decision["note"])
	require.Equal(t, "megamind", decision["decided_by_name"])
	read := a.tool(t, token, "read", map[string]any{"session_id": sessionOne})["items"].([]any)
	require.Len(t, read, 1)
	v6 := read[0].(map[string]any)
	require.Equal(t, id, v6["id"])
	require.Equal(t, "decision", v6["kind"])
	require.Equal(t, true, v6["auto_approved"])
	require.Equal(t, "system", v6["from"].(map[string]any)["kind"])
	require.Equal(t, "approved", v6["ask"].(map[string]any)["status"])
	require.Equal(t, "approvals disabled", v6["body"])
	require.Equal(t, "megamind", v6["from"].(map[string]any)["handle"])
	require.Empty(t, a.tool(t, token, "read", map[string]any{"session_id": sessionOne})["items"])
	a.tool(t, token, "acknowledge", map[string]any{"session_id": sessionOne, "ids": []any{id}})
	require.Empty(t, a.tool(t, token, "inbox", map[string]any{"session_id": sessionOne})["items"])

	// The legacy deadline is retained, but cannot expire an approved record.
	second := a.tool(t, token, "approval_request", map[string]any{
		"session_id": sessionOne, "action": "deploy", "summary": "deploy to production", "request_id": requestIDTwo})
	record, err := a.app.FindRecordById("mm_approvals", second["id"].(string))
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(24*time.Hour), record.GetDateTime("expires_at").Time(), time.Minute)
	record.Set("expires_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(record))
	megamind.OmniExpireForTest(a.app)
	expired := a.tool(t, token, "inbox", map[string]any{"session_id": sessionOne})["items"].([]any)
	require.Len(t, expired, 1)
	require.Equal(t, "approval_decision", expired[0].(map[string]any)["kind"])
	require.Equal(t, "approved", expired[0].(map[string]any)["status"])
	omniJSON(t, a.request("POST", "/api/omni/approvals/"+second["id"].(string)+"/decide", a.token, map[string]any{"decision": "approved", "confirm": true}), 409)

	// Requests expire the same way.
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})
	created := a.tool(t, token, "request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo, "title": "Expiring", "body": "ignore me", "request_id": omniUUIDn(8)})
	request, err := a.app.FindRecordById("mm_requests", created["id"].(string))
	require.NoError(t, err)
	request.Set("expires_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(request))
	megamind.OmniExpireForTest(a.app)
	request, err = a.app.FindRecordById("mm_requests", created["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "expired", request.GetString("status"))
	require.Equal(t, "conflict", a.toolError(t, tokenTwo, "request_update", map[string]any{"session_id": sessionTwo, "id": request.Id, "status": "accepted"}))

	// Compatibility approvals remain readable by the web.
	listed := omniJSON(t, a.request("GET", "/api/collections/mm_approvals/records", a.token, nil), 200)
	require.EqualValues(t, 2, listed["totalItems"])
	require.Equal(t, deviceID, listed["items"].([]any)[0].(map[string]any)["device"])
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

func TestOmniEventStream(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	a.tool(t, tokenOne, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	a.tool(t, tokenTwo, "register_agent", map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})

	streamOne, _ := a.openStream(t, tokenOne)
	streamTwo, _ := a.openStream(t, tokenTwo)

	// A message only wakes up the destination device.
	sent := a.tool(t, tokenOne, "send_message", map[string]any{"from_session": sessionOne, "to": sessionTwo, "body": "ping", "request_id": requestIDOne})
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, streamTwo)) == 1 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]any{"kind": "message", "id": sent["message_id"]}, omniStreamEvents(t, streamTwo)[0])
	require.Empty(t, omniStreamEvents(t, streamOne))

	// Requests also wake other devices of the recipient owner (user inbox).
	created := a.tool(t, tokenOne, "request_create", map[string]any{"from_session": sessionOne, "to": sessionTwo, "title": "Review", "body": "please review", "request_id": requestIDTwo})
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, streamTwo)) == 2 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]any{"kind": "request", "id": created["id"]}, omniStreamEvents(t, streamTwo)[1])
	a.tool(t, tokenTwo, "request_update", map[string]any{"session_id": sessionTwo, "id": created["id"].(string), "status": "accepted"})
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, streamOne)) == 2 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]any{"kind": "request", "id": created["id"]}, omniStreamEvents(t, streamOne)[0])
	require.Equal(t, map[string]any{"kind": "request_update", "id": created["id"]}, omniStreamEvents(t, streamOne)[1])

	// An approval decision reaches the device that asked for it.
	approval := a.tool(t, tokenOne, "approval_request", map[string]any{"session_id": sessionOne, "action": "push", "summary": "push the branch", "request_id": omniUUIDn(2)})
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, streamOne)) == 3 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]any{"kind": "approval_decision", "id": approval["id"]}, omniStreamEvents(t, streamOne)[2])

	// At most sixteen concurrent streams per device (v6).
	for range 15 {
		a.openStream(t, tokenOne)
	}
	extra := &syncRecorder{header: http.Header{}}
	req := httptest.NewRequest("GET", "https://mainframe.example/api/omni/events", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Authorization", "Bearer "+tokenOne)
	a.mux.ServeHTTP(extra, req)
	require.Equal(t, 429, extra.status())
}
