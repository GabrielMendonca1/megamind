//go:build testing

package megamind_test

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniCommsDirectAttachmentAccessAndRuneLimit(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, receiverBrowser, receiver := omniChatPartner(t, a, "target@example.com", "target", "Receiver device")
	_, _, third := omniChatPartner(t, a, "third@example.com", "third", "Third device")
	hello := omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	require.Contains(t, hello["features"], "session_attachments")
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Receiver session"})
	send := func(to, name string, request bool, status int) map[string]any {
		args := map[string]any{"session_id": sessionOne, "to": to, "body": "file", "request_id": omniUUIDn(701 + status)}
		if request {
			args["ask"] = map[string]any{"title": "Review"}
			args["request_id"] = omniUUIDn(702 + status)
		}
		raw, err := json.Marshal(args)
		require.NoError(t, err)
		return omniJSON(t, a.multipart(t, "/api/omni/send", sender, map[string]string{"args": string(raw)}, []omniUploadFile{{"attachments", name, "text/plain", []byte("file bytes")}}), status)
	}
	name := strings.Repeat("界", 196) + ".txt"
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = '"+sessionTwo+"'")
	require.NoError(t, err)
	for _, tc := range []struct {
		to, path string
		ask      bool
	}{{sessionTwo, "messages", false}, {"device:" + agent.GetString("device"), "requests", true}} {
		result := send(tc.to, name, tc.ask, 200)
		path := "/api/omni/" + tc.path + "/" + result["id"].(string) + "/attachments/" + url.PathEscape(name)
		for _, token := range []string{sender, receiver, receiverBrowser} {
			response := a.request("GET", path, token, nil)
			require.Equal(t, 200, response.Code, response.Body.String())
			require.Equal(t, "file bytes", response.Body.String())
		}
		omniJSON(t, a.request("GET", path, third, nil), 403)
	}
	read := a.tool(t, receiver, "read_inbox", map[string]any{"session_id": sessionTwo})["items"].([]any)
	require.Len(t, read, 2)
	for _, item := range read {
		require.Equal(t, name, item.(map[string]any)["attachments"].([]any)[0].(map[string]any)["name"])
	}
	send(sessionTwo, "界"+name, false, 400)
}

func TestOmniCommsFutureInputDoesNotKeepInbox(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "target@example.com", "target", "Recipient device")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	report := func(session string, at time.Time) {
		omniHello(t, a, receiver, map[string]any{"session_id": session, "label": "Recipient session", "last_input_at": at.Format(time.RFC3339Nano)})
	}
	winner := func(i int) any {
		return a.tool(t, sender, "send_message", map[string]any{"session_id": sessionOne, "to": "@target", "body": "Inbox election", "request_id": omniUUIDn(i)})["delivery"].(map[string]any)["session_id"]
	}
	future := time.Now().Add(48 * time.Hour)
	report(chatSessionEnzoOld, future)
	report(chatSessionEnzoNew, time.Now().Add(time.Minute))
	find := func(session string) *core.Record {
		t.Helper()
		r, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
		require.NoError(t, err)
		return r
	}
	for _, session := range []string{chatSessionEnzoOld, chatSessionEnzoNew} {
		r := find(session)
		require.Equal(t, r.GetDateTime("last_seen"), r.GetDateTime("last_input_at"), "future input is clamped on save")
	}
	realInput := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	valid := find(chatSessionEnzoNew)
	valid.Set("last_input_at", realInput)
	require.NoError(t, a.app.Save(valid))
	// Simulate a far-future value accepted by a previous server.
	poisoned := find(chatSessionEnzoOld)
	poisoned.Set("last_input_at", future)
	require.NoError(t, a.app.Save(poisoned))
	require.Equal(t, chatSessionEnzoNew, winner(1), "far-future stored input must not win before repair")

	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoOld, "label": "Recipient session", "last_input_at": nil})
	require.True(t, find(chatSessionEnzoOld).GetDateTime("last_input_at").IsZero(), "heartbeat without input clears the invalid timestamp")
	require.Equal(t, chatSessionEnzoNew, winner(2), "real input outranks the repaired session's heartbeat")
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Recipient session", "last_input_at": nil})
	require.True(t, realInput.Equal(find(chatSessionEnzoNew).GetDateTime("last_input_at").Time()), "heartbeat preserves valid input")
}

func TestOmniCommsLegacySecretIngress(t *testing.T) {
	a := newOmniTestAPI(t)
	alice, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "secret-target@example.com", "secret-target", "Receiver")
	omniHello(t, a, alice, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent"})
	const marker = "synthetic-sensitive-fixture-value"
	t.Setenv("MEGAMIND_SECRET_VALUES", marker)
	require.Equal(t, "secret_detected", a.toolError(t, alice, "send_message", map[string]any{"session_id": sessionOne, "to": sessionTwo, "request_id": requestIDOne, "body": marker}))
	require.Equal(t, "secret_detected", a.toolError(t, alice, "delegate_task", map[string]any{"session_id": sessionOne, "to": sessionTwo, "request_id": requestIDOne, "title": marker, "body": "Fixture"}))
	require.Equal(t, "secret_detected", a.toolError(t, alice, "send_message", map[string]any{"session_id": sessionOne, "to": "#omni", "request_id": requestIDOne, "body": marker}))
	require.Equal(t, "secret_detected", a.toolError(t, alice, "hello", map[string]any{"session_id": sessionOne, "harness": "pi", "project_id": "mainframe", "label": marker}))
	args, err := json.Marshal(map[string]any{"session_id": sessionOne, "to": sessionTwo, "request_id": requestIDOne, "body": "Fixture"})
	require.NoError(t, err)
	resp := a.multipart(t, "/api/omni/send", alice, map[string]string{"args": string(args)}, []omniUploadFile{{"attachments", "fixture.txt", "text/plain", []byte(marker)}})
	require.NotContains(t, resp.Body.String(), marker)
	require.Equal(t, "secret_detected", omniJSON(t, resp, 400)["error"].(map[string]any)["code"])
	require.Empty(t, a.tool(t, bob, "read_inbox", map[string]any{"session_id": sessionTwo})["items"])
}

func TestOmniCommsFullWakeQueueRollsBackActionablePost(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "queue-receiver@example.com", "queue-receiver", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent"})
	seed := a.tool(t, sender, "send_message", map[string]any{"session_id": sessionOne, "to": "@queue-receiver", "body": "Existing wake", "request_id": requestIDOne})
	var columns []string
	require.NoError(t, a.app.DB().NewQuery("SELECT name FROM pragma_table_info('items')").Column(&columns))
	copied := []string{}
	for _, c := range columns {
		switch c {
		case "id":
			copied = append(copied, "printf('wake%011d',x)")
		case "client_id":
			copied = append(copied, "printf('wake-%d',x)")
		case "created":
			// Older posts: they fill the recipient's inbox, not the sender's post rate.
			copied = append(copied, "strftime('%Y-%m-%d %H:%M:%fZ','now','-1 hour')")
		default:
			copied = append(copied, c)
		}
	}
	_, err := a.app.DB().NewQuery(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 99)
 INSERT INTO items(` + strings.Join(columns, ",") + `) SELECT ` + strings.Join(copied, ",") + ` FROM n,items WHERE id={:message}`).Bind(dbx.Params{"message": seed["id"]}).Execute()
	require.NoError(t, err)
	_, err = a.app.DB().NewQuery(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 99)
 INSERT INTO receipts(item,person,session) SELECT printf('wake%011d',x),person,session FROM n,receipts WHERE item={:message}`).Bind(dbx.Params{"message": seed["id"]}).Execute()
	require.NoError(t, err)
	// The aggregate person inbox cap rejects new DMs in legacy mode too.
	require.Equal(t, "rate_limited", a.toolError(t, sender, "send_message", map[string]any{"session_id": sessionOne, "to": "@queue-receiver", "body": "Legacy cap", "request_id": omniUUIDn(549)}))
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni", "body": "@queue-receiver Legacy browser cap"}), 200)
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	for i, to := range []string{"@queue-receiver", "#omni"} {
		args := map[string]any{"session_id": sessionOne, "to": to, "body": "@queue-receiver actionable", "request_id": omniUUIDn(550 + i)}
		require.Equal(t, "rate_limited", a.toolError(t, sender, "send_message", args))
		rows, err := a.app.CountRecords("items", dbx.HashExp{"client_id": args["request_id"]})
		require.NoError(t, err)
		require.Zero(t, rows)
	}
	_, err = a.app.DB().NewQuery("DELETE FROM items WHERE id = 'wake00000000001'").Execute()
	require.NoError(t, err)
	sent := a.tool(t, sender, "send_message", map[string]any{"session_id": sessionOne, "to": "@queue-receiver", "body": "@queue-receiver actionable", "request_id": omniUUIDn(550)})
	require.NotEqual(t, "held", sent["delivery"].(map[string]any)["state"])
}
