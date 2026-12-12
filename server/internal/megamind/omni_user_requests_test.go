//go:build testing

package megamind_test

import (
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func omniUserRequestsSetup(t *testing.T) (*omniTestAPI, string, string, string) {
	t.Helper()
	a := newOmniTestAPI(t)
	source, _ := a.enroll(t)
	target, device := a.enrollLabeled(t, "Other Mac with Pi")
	for session, token := range map[string]string{sessionOne: source, sessionTwo: target} {
		a.tool(t, token, "register_agent", map[string]any{"session_id": session, "project_id": "mainframe", "harness": "pi", "label": "Session for user requests"})
	}
	return a, source, target, device
}

func omniUserRequestCreate(t *testing.T, a *omniTestAPI, token, session, to string, n int) map[string]any {
	t.Helper()
	return a.tool(t, token, "request_create", map[string]any{"from_session": session, "to": to, "title": "User request", "body": "Please review", "request_id": omniUUIDn(n)})
}

func TestOmniUserRequestsList(t *testing.T) {
	a, source, target, device := omniUserRequestsSetup(t)
	init := omniJSON(t, a.request("POST", "/api/omni/mcp", source, omniRPCBody("initialize", map[string]any{})), 200)
	require.Equal(t, true, init["result"].(map[string]any)["capabilities"].(map[string]any)["omni"].(map[string]any)["user_requests"])
	ids := []string{}
	for i, to := range []string{sessionTwo, "device:" + device, "actor:pb:" + a.user.Id} {
		item := omniUserRequestCreate(t, a, source, sessionOne, to, i+1)
		require.Equal(t, a.user.Id, item["to_owner"])
		ids = append(ids, item["id"].(string))
	}
	reverse := omniUserRequestCreate(t, a, target, sessionTwo, sessionOne, 4)
	ids = append(ids, reverse["id"].(string))
	// Equal timestamps are common in imported data; pagination must not skip rows.
	for _, id := range ids {
		_, err := a.app.DB().NewQuery("UPDATE mm_requests SET created = '2026-01-01 00:00:00.123Z' WHERE id = {:id}").Bind(map[string]any{"id": id}).Execute()
		require.NoError(t, err)
	}
	for _, auth := range []string{a.token, source} {
		listed := omniJSON(t, a.request("GET", "/api/omni/me/requests?box=inbox&status=open", auth, nil), 200)
		require.Len(t, listed["items"], 4)
		require.Nil(t, listed["next_cursor"])
		for _, item := range listed["items"].([]any) {
			request := item.(map[string]any)
			require.Equal(t, "omni-user", request["to_owner_name"])
			label := ""
			if request["id"] == ids[0] || request["id"] == ids[3] {
				label = "Session for user requests"
			}
			require.Equal(t, label, request["to_label"])
		}
	}
	for _, box := range []string{"inbox", "outbox", "all"} {
		seen := []string{}
		path := "/api/omni/me/requests?box=" + box + "&limit=1"
		for {
			page := omniJSON(t, a.request("GET", path, a.token, nil), 200)
			for _, item := range page["items"].([]any) {
				seen = append(seen, item.(map[string]any)["id"].(string))
			}
			if page["next_cursor"] == nil {
				break
			}
			require.Less(t, len(seen), 5)
			path = "/api/omni/me/requests?box=" + box + "&limit=1&cursor=" + url.QueryEscape(page["next_cursor"].(string))
		}
		require.ElementsMatch(t, ids, seen)
	}
	_, otherToken, _ := omniChatPartner(t, a, "other-inbox@example.com", "other-inbox", "Other user Mac")
	for _, box := range []string{"inbox", "outbox", "all"} {
		require.Empty(t, omniJSON(t, a.request("GET", "/api/omni/me/requests?box="+box, otherToken, nil), 200)["items"])
	}
	// A purged recipient session must not remove requests from the owner's inbox.
	agent, err := a.app.FindFirstRecordByData("mm_agents", "session_id", sessionTwo)
	require.NoError(t, err)
	require.NoError(t, a.app.Delete(agent))
	listed := omniJSON(t, a.request("GET", "/api/omni/me/requests?box=inbox", source, nil), 200)
	require.Len(t, listed["items"], 4)
	for _, item := range listed["items"].([]any) {
		if item.(map[string]any)["id"] == ids[0] {
			require.Empty(t, item.(map[string]any)["to_label"])
		}
	}
	// readonly reads but current roles and device status are never cached.
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	omniJSON(t, a.request("GET", "/api/omni/me/requests", source, nil), 200)
	for _, query := range []string{"box=other", "status=bogus", "limit=0", "limit=101", "limit=x", "cursor=bad", "cursor=2026-13-40"} {
		omniJSON(t, a.request("GET", "/api/omni/me/requests?"+query, source, nil), 400)
	}
	omniJSON(t, a.request("GET", "/api/omni/me/requests?cursor=2027-01-01T00:00:00Z", source, nil), 200)
	omniJSON(t, a.request("GET", "/api/omni/me/requests", "", nil), 401)
	wrongTenant := a.request("GET", "/api/arca/me/requests", source, nil)
	require.Contains(t, wrongTenant.Header().Get("Content-Type"), "text/html")
	require.NotContains(t, wrongTenant.Body.String(), ids[0])
	omniJSON(t, a.request("POST", "/api/omni/devices/"+device+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("GET", "/api/omni/me/requests", target, nil), 401)
}

func TestOmniUserRequestHumanReply(t *testing.T) {
	a, source, target, _ := omniUserRequestsSetup(t)
	created := omniUserRequestCreate(t, a, source, sessionOne, sessionTwo, 1)
	id := created["id"].(string)
	path := "/api/omni/me/requests/" + id + "/reply"
	otherUser, otherToken, otherDevice := omniChatPartner(t, a, "other-reply@example.com", "other-reply", "Other user Mac")
	for _, auth := range []string{otherToken, otherDevice} {
		omniJSON(t, a.request("POST", path, auth, map[string]any{"status": "accepted"}), 403)
	}
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	for _, auth := range []string{a.token, source} {
		omniJSON(t, a.request("POST", path, auth, map[string]any{"status": "accepted"}), 403)
	}
	a.user.Set("role", "user")
	require.NoError(t, a.app.Save(a.user))
	omniJSON(t, a.request("POST", path, "", map[string]any{"status": "accepted"}), 401)
	omniJSON(t, a.request("POST", "/api/omni/me/requests/abcdefghijklmno/reply", a.token, map[string]any{"status": "accepted"}), 404)
	for _, body := range []any{map[string]any{"status": "sent"}, map[string]any{"status": "done", "result": strings.Repeat("x", 8193)}, map[string]any{"status": "accepted", "result": "bad\x00"}, map[string]any{"status": "accepted", "unknown": true}, `{"status":"accepted"} {}`} {
		omniJSON(t, a.request("POST", path, a.token, body), 400)
	}
	omniJSON(t, a.request("POST", path, a.token, map[string]any{"status": "done"}), 409)
	accepted := omniJSON(t, a.request("POST", path, a.token, map[string]any{"status": "accepted"}), 200)
	require.Equal(t, "session", accepted["reply_via"])
	require.Equal(t, a.user.Id, accepted["handled_by"])
	require.Equal(t, "omni-user", accepted["handled_by_name"])
	require.Empty(t, accepted["handled_by_session"])
	items := a.tool(t, source, "read", map[string]any{"session_id": sessionOne})["items"].([]any)
	require.Len(t, items, 1)
	reply := items[0].(map[string]any)
	require.Equal(t, "reply", reply["kind"])
	from := reply["from"].(map[string]any)
	require.Equal(t, "human", from["kind"])
	require.Equal(t, "omni-user", from["label"])
	require.NotContains(t, from, "session_id")
	// The same state machine serves human, device and session calls.
	progress := a.tool(t, target, "request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": "in_progress"})
	require.Empty(t, progress["handled_by"])
	require.Empty(t, progress["handled_by_name"])
	require.Equal(t, sessionTwo, progress["handled_by_session"])
	done := omniJSON(t, a.request("POST", path, source, map[string]any{"status": "done", "result": "Device completed the work"}), 200)
	require.Equal(t, "Device completed the work", done["result"])
	require.NotContains(t, done, "handoff_id")
	require.Equal(t, "device", done["reply_via"])
	updates := a.tool(t, source, "read", map[string]any{"session_id": sessionOne})["items"].([]any)
	require.Len(t, updates, 1)
	deviceFrom := updates[0].(map[string]any)["from"].(map[string]any)
	require.Equal(t, "agent", deviceFrom["kind"])
	require.Equal(t, "omni-user", deviceFrom["handle"])
	require.NotContains(t, deviceFrom, "session_id")
	count, err := a.app.CountRecords("mm_handoffs")
	require.NoError(t, err)
	require.Zero(t, count)
	omniJSON(t, a.request("POST", path, a.token, map[string]any{"status": "failed"}), 409)
	require.Len(t, omniJSON(t, a.request("GET", "/api/omni/me/requests?status=closed", a.token, nil), 200)["items"], 1)
	require.Empty(t, omniJSON(t, a.request("GET", "/api/omni/me/requests?status=open", a.token, nil), 200)["items"])
	listed := omniJSON(t, a.request("GET", "/api/omni/me/requests?status=done", a.token, nil), 200)["items"].([]any)
	require.Len(t, listed, 1)
	// The list carries reply_via exactly like the reply response.
	require.Equal(t, "device", listed[0].(map[string]any)["reply_via"])
	// Admin is not an override for a different user's inbox.
	a.user.Set("role", "admin")
	require.NoError(t, a.app.Save(a.user))
	foreign := omniUserRequestCreate(t, a, source, sessionOne, "actor:pb:"+otherUser.Id, 2)
	foreignPath := "/api/omni/me/requests/" + foreign["id"].(string) + "/reply"
	omniJSON(t, a.request("POST", foreignPath, a.token, map[string]any{"status": "accepted"}), 403)
	omniJSON(t, a.request("POST", foreignPath, otherToken, map[string]any{"status": "declined", "result": "Not available"}), 200)
	legacy, err := a.app.FindRecordById("mm_requests", foreign["id"].(string))
	require.NoError(t, err)
	legacy.Set("reply_via", "")
	require.NoError(t, a.app.Save(legacy))
	foreignItems := a.tool(t, source, "read", map[string]any{"session_id": sessionOne})["items"].([]any)
	found := false
	for _, item := range foreignItems {
		entry := item.(map[string]any)
		if entry["id"] == foreign["id"] {
			found = true
			require.Equal(t, "human", entry["from"].(map[string]any)["kind"])
			require.Equal(t, "other-reply", entry["from"].(map[string]any)["handle"])
			require.Equal(t, "Not available", entry["body"])
		}
	}
	require.True(t, found)
	// Legacy rows with an empty reply_via omit the field from the list.
	listedLegacy := false
	for _, item := range omniJSON(t, a.request("GET", "/api/omni/me/requests?box=outbox", a.token, nil), 200)["items"].([]any) {
		if entry := item.(map[string]any); entry["id"] == foreign["id"] {
			listedLegacy = true
			require.NotContains(t, entry, "reply_via")
		}
	}
	require.True(t, listedLegacy)
	// When the re-read misses (row changed or gone), the reply keeps the
	// legacy human attribution instead of defaulting to agent.
	missing := megamind.OmniInboxItemForTest(a.app, map[string]any{"kind": "request_update", "id": "missingrequest1",
		"status": "done", "handled_by": a.user.Id, "handled_by_name": "omni-user", "result": "Done in the browser"}, sessionOne)
	require.Equal(t, "human", missing["from"].(map[string]any)["kind"])
	stale := megamind.OmniInboxItemForTest(a.app, map[string]any{"kind": "request_update", "id": id,
		"status": "accepted", "handled_by": a.user.Id, "handled_by_name": "omni-user"}, sessionOne)
	require.Equal(t, "human", stale["from"].(map[string]any)["kind"])
	adminRequest := omniUserRequestCreate(t, a, source, sessionOne, sessionTwo, 3)
	adminPath := "/api/omni/me/requests/" + adminRequest["id"].(string) + "/reply"
	for _, status := range []string{"accepted", "in_progress", "failed"} {
		omniJSON(t, a.request("POST", adminPath, a.token, map[string]any{"status": status}), 200)
	}
}

func TestOmniUserRequestReplyConcurrencyAndExpiry(t *testing.T) {
	a, source, target, _ := omniUserRequestsSetup(t)
	created := omniUserRequestCreate(t, a, source, sessionOne, sessionTwo, 1)
	id := created["id"].(string)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		codes[0] = a.request("POST", "/api/omni/me/requests/"+id+"/reply", a.token, map[string]any{"status": "accepted"}).Code
	}()
	go func() {
		defer wg.Done()
		res := a.request("POST", "/api/omni/mcp", target, omniCall("request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": "accepted"}))
		payload := omniToolPayload(t, omniJSON(t, res, 200))
		if payload["error"] != nil {
			require.Equal(t, "conflict", payload["error"].(map[string]any)["code"])
			codes[1] = 409
		} else {
			codes[1] = 200
		}
	}()
	wg.Wait()
	require.ElementsMatch(t, []int{200, 409}, codes)
	expired := omniUserRequestCreate(t, a, source, sessionOne, sessionTwo, 2)
	r, err := a.app.FindRecordById("mm_requests", expired["id"].(string))
	require.NoError(t, err)
	r.Set("expires_at", time.Now().Add(-time.Minute))
	require.NoError(t, a.app.Save(r))
	omniJSON(t, a.request("POST", "/api/omni/me/requests/"+r.Id+"/reply", a.token, map[string]any{"status": "accepted"}), 409)
	r, err = a.app.FindRecordById("mm_requests", r.Id)
	require.NoError(t, err)
	require.Equal(t, "expired", r.GetString("status"))
}

func TestOmniUserRequestsMigration(t *testing.T) {
	a, source, _, device := omniUserRequestsSetup(t)
	ids := []string{}
	for i, to := range []string{sessionTwo, "device:" + device, "actor:pb:" + a.user.Id} {
		ids = append(ids, omniUserRequestCreate(t, a, source, sessionOne, to, i+1)["id"].(string))
	}
	orphan := omniUserRequestCreate(t, a, source, sessionOne, sessionTwo, 4)["id"].(string)
	_, err := a.app.DB().NewQuery("UPDATE mm_requests SET to_value = 'missing-session' WHERE id = {:id}").Bind(map[string]any{"id": orphan}).Execute()
	require.NoError(t, err)
	var migration *core.Migration
	for _, m := range core.AppMigrations.Items() {
		if m.File == "omni_megamind_requests_to_owner.go" {
			migration = m
		}
	}
	require.NotNil(t, migration)
	require.NoError(t, a.app.RunInTransaction(migration.Down))
	col, err := a.app.FindCollectionByNameOrId("mm_requests")
	require.NoError(t, err)
	for _, field := range []string{"to_owner", "handled_by", "handled_by_name"} {
		require.Nil(t, col.Fields.GetByName(field))
	}
	require.NoError(t, a.app.RunInTransaction(migration.Up))
	require.NoError(t, a.app.RunInTransaction(migration.Up))
	for _, id := range ids {
		r, err := a.app.FindRecordById("mm_requests", id)
		require.NoError(t, err)
		require.Equal(t, a.user.Id, r.GetString("to_owner"))
	}
	r, err := a.app.FindRecordById("mm_requests", orphan)
	require.NoError(t, err)
	require.Empty(t, r.GetString("to_owner"))
	// Backfill reruns never overwrite the owner persisted before a session purge.
	agent, err := a.app.FindFirstRecordByData("mm_agents", "session_id", sessionTwo)
	require.NoError(t, err)
	require.NoError(t, a.app.Delete(agent))
	require.NoError(t, a.app.RunInTransaction(migration.Up))
	r, err = a.app.FindRecordById("mm_requests", ids[0])
	require.NoError(t, err)
	require.Equal(t, a.user.Id, r.GetString("to_owner"))
}

func TestOmniUserRequestsWakeOtherMac(t *testing.T) {
	a, source, target, _ := omniUserRequestsSetup(t)
	appToken, appDevice := a.enrollLabeled(t, "App on third Mac")
	_, _, stranger := omniChatPartner(t, a, "stranger-stream@example.com", "stranger-stream", "Stranger Mac")
	third, _ := a.openStream(t, appToken)
	destination, _ := a.openStream(t, target)
	unrelated, _ := a.openStream(t, stranger)
	created := omniUserRequestCreate(t, a, source, sessionOne, sessionTwo, 1)
	for _, stream := range []*syncRecorder{third, destination} {
		require.Eventually(t, func() bool { return len(omniStreamEvents(t, stream)) == 1 }, time.Second, 10*time.Millisecond)
		require.Equal(t, map[string]any{"kind": "request", "id": created["id"]}, omniStreamEvents(t, stream)[0])
	}
	omniJSON(t, a.request("POST", "/api/omni/me/requests/"+created["id"].(string)+"/reply", a.token, map[string]any{"status": "accepted"}), 200)
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, third)) == 2 }, time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]any{"kind": "request_update", "id": created["id"]}, omniStreamEvents(t, third)[1])
	require.Empty(t, omniStreamEvents(t, unrelated))
	omniJSON(t, a.request("POST", "/api/omni/devices/"+appDevice+"/revoke", a.token, nil), 200)
	omniUserRequestCreate(t, a, source, sessionOne, sessionTwo, 2)
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, destination)) == 3 }, time.Second, 10*time.Millisecond)
	require.Len(t, omniStreamEvents(t, third), 2) // revoked devices get no user-inbox hints
}

func TestOmniUserRequestsArca(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "arca")
	a := newOmniTestAPI(t)
	credential := omniSecretTest(t)
	start := omniJSON(t, a.request("POST", "/api/arca/devices/enrollments", "", map[string]any{"label": "ARCA laptop", "credential_hash": omniHashTest(credential)}), 200)
	omniJSON(t, a.request("POST", "/api/arca/devices/enrollments/approve", a.token, map[string]any{"user_code": start["user_code"], "confirm": true}), 200)
	init := omniJSON(t, a.request("POST", "/api/arca/mcp", credential, omniRPCBody("initialize", map[string]any{})), 200)["result"].(map[string]any)
	require.Equal(t, true, init["capabilities"].(map[string]any)["arca"].(map[string]any)["user_requests"])
	call := func(name string, args map[string]any) map[string]any {
		response := omniJSON(t, a.request("POST", "/api/arca/mcp", credential, omniCall(name, args)), 200)
		require.NotContains(t, response["result"], "isError")
		return omniToolPayload(t, response)
	}
	call("register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "ARCA request session"})
	created := call("request_create", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + a.user.Id, "title": "ARCA request", "body": "Please review", "request_id": requestIDOne})
	require.Len(t, omniJSON(t, a.request("GET", "/api/arca/me/requests", credential, nil), 200)["items"], 1)
	omniJSON(t, a.request("POST", "/api/arca/me/requests/"+created["id"].(string)+"/reply", a.token, map[string]any{"status": "declined"}), 200)
	require.Equal(t, 404, a.request("POST", "/api/omni/me/requests/"+created["id"].(string)+"/reply", a.token, map[string]any{"status": "declined"}).Code)
}

func TestOmniUserRequestReplyRevalidatesTransaction(t *testing.T) {
	for _, change := range []string{"readonly", "revoked", "expired", "owner", "rotated"} {
		t.Run(change, func(t *testing.T) {
			a, source, _, deviceID := omniUserRequestsSetup(t)
			created := omniUserRequestCreate(t, a, source, sessionOne, sessionTwo, 1)
			// These represent the identity read during auth, before body decoding.
			staleUser, err := a.app.FindRecordById("users", a.user.Id)
			require.NoError(t, err)
			staleDevice, err := a.app.FindRecordById("mm_devices", deviceID)
			require.NoError(t, err)
			expected := "unauthenticated"
			switch change {
			case "readonly":
				a.user.Set("role", "readonly")
				require.NoError(t, a.app.Save(a.user))
				expected = "forbidden"
			default:
				device, err := a.app.FindRecordById("mm_devices", deviceID)
				require.NoError(t, err)
				switch change {
				case "revoked":
					device.Set("revoked_at", time.Now())
				case "expired":
					device.Set("expires_at", time.Now().Add(-time.Minute))
				case "rotated":
					device.Set("credential_hash", omniHashTest(omniSecretTest(t)))
				case "owner":
					other, _, _ := omniChatPartner(t, a, "changed-owner@example.com", "changed-owner", "Changed owner Mac")
					device.Set("owner", other.Id)
				}
				require.NoError(t, a.app.Save(device))
			}
			identities := []*core.Record{staleDevice}
			if change == "readonly" {
				identities = append(identities, nil) // browser token path too
			}
			for _, device := range identities {
				require.NoError(t, a.app.RunInTransaction(func(tx core.App) error {
					r, err := tx.FindRecordById("mm_requests", created["id"].(string))
					require.NoError(t, err)
					require.Equal(t, expected, megamind.OmniUserRequestTransitionForTest(tx, r, staleUser, device))
					return nil
				}))
			}
			r, err := a.app.FindRecordById("mm_requests", created["id"].(string))
			require.NoError(t, err)
			require.Equal(t, "sent", r.GetString("status"))
			require.Empty(t, r.GetString("handled_by"))
		})
	}
}

func TestOmniRequestCreateByHandleReachesPersonalInbox(t *testing.T) {
	a := newOmniTestAPI(t)
	source, _ := a.enroll(t)
	partner, _, target := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, source, map[string]any{"session_id": sessionOne, "label": "First session"})
	item := omniUserRequestCreate(t, a, source, sessionOne, "@ENZO", 1)
	require.Equal(t, partner.Id, item["to_owner"])
	listed := omniJSON(t, a.request("GET", "/api/omni/me/requests?box=inbox", target, nil), 200)
	require.Len(t, listed["items"], 1)
	require.Equal(t, item["id"], listed["items"].([]any)[0].(map[string]any)["id"])
	require.Equal(t, "not_found", a.toolError(t, source, "request_create", map[string]any{
		"from_session": sessionOne, "to": "@unknown", "title": "User request", "body": "Please review", "request_id": requestIDTwo,
	}))
}

// A retry with the same request_id replays even after the handle changed.
func TestOmniRequestCreateByHandleReplaysAfterHandleChange(t *testing.T) {
	a := newOmniTestAPI(t)
	source, _ := a.enroll(t)
	partner, _, _ := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, source, map[string]any{"session_id": sessionOne, "label": "First session"})
	first := omniUserRequestCreate(t, a, source, sessionOne, "@enzo", 1)
	require.Equal(t, false, first["replayed"])
	partner.Set("handle", "enzo2")
	require.NoError(t, a.app.Save(partner))
	retry := omniUserRequestCreate(t, a, source, sessionOne, "@enzo", 1)
	require.Equal(t, true, retry["replayed"])
	require.Equal(t, first["id"], retry["id"])
}

// A person accepting a request in the app must still hand it to one of their
// sessions; the accept alone used to ack it out of every inbox.
func TestOmniUserRequestAppAcceptDeliversToSession(t *testing.T) {
	for _, mode := range []string{"legacy", "v7"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "v7" {
				t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
			}
			a := newOmniTestAPI(t)
			sender, _ := a.enroll(t)
			_, _, receiver := omniChatPartner(t, a, "accept-target@example.com", "accept-target", "Recipient Mac")
			omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
			recipient := map[string]any{"session_id": sessionTwo, "label": "Recipient session"}
			if mode == "v7" {
				recipient["agent_protocol"] = "v7"
			}
			omniHello(t, a, receiver, recipient)
			created := omniUserRequestCreate(t, a, sender, sessionOne, "@accept-target", 1)
			id := created["id"].(string)
			accepted := omniJSON(t, a.request("POST", "/api/omni/me/requests/"+id+"/reply", receiver, map[string]any{"status": "accepted"}), 200)
			require.Equal(t, "device", accepted["reply_via"])
			require.Equal(t, "accepted", accepted["status"])

			var ids []string
			if mode == "v7" {
				batch := a.tool(t, receiver, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
				for _, raw := range batch["items"].([]any) {
					ids = append(ids, raw.(map[string]any)["reply_ref"].(string))
				}
				require.Equal(t, []string{"request:" + id}, ids)
				a.tool(t, receiver, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
			} else {
				batch := a.tool(t, receiver, "inbox", map[string]any{"session_id": sessionTwo})
				for _, raw := range batch["items"].([]any) {
					item := raw.(map[string]any)
					ids = append(ids, item["id"].(string))
					require.Equal(t, "accepted", item["status"])
				}
				require.Equal(t, []string{id}, ids)
				a.tool(t, receiver, "acknowledge", map[string]any{"session_id": sessionTwo, "ids": []string{id}})
			}
			r, err := a.app.FindRecordById("mm_requests", id)
			require.NoError(t, err)
			require.False(t, r.GetDateTime("delivered_at").IsZero())
			require.False(t, r.GetDateTime("acked_at").IsZero())
			require.Equal(t, sessionTwo, r.GetString("inbox_handled_by_session"))
			require.Equal(t, "accepted", r.GetString("status"))
			// The session carries the accepted work forward.
			done := a.tool(t, receiver, "request_update", map[string]any{"session_id": sessionTwo, "id": id, "status": "done", "result": "Finished"})
			require.Equal(t, sessionTwo, done["handled_by_session"])
		})
	}
}
