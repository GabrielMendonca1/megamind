//go:build testing

package megamind_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// Presence (hello, list_sessions): idle, the last prompt preview and path
// overlaps, ported from register_agent, list_agents and chat_members.

func listedSession(t *testing.T, a *omniTestAPI, token, caller, session string) map[string]any {
	t.Helper()
	for _, raw := range omniFlatSessions(a.tool(t, token, "list_sessions", map[string]any{"session_id": caller})) {
		if s := raw.(map[string]any); s["session_id"] == session {
			return s
		}
	}
	return nil
}

// An idle session stays listed as idle and still takes a DM; the most recent
// input wins; past the windows it is only recent, then gone; idle is a
// boolean. (TestOmniIdleCountsAsOnline, TestOmniIdleSessionStatus,
// TestOmniIdleOldClientUnchanged)
func TestPortedIdleSessions(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "agent_protocol": "v7"})
	hello := omniHello(t, a, enzo, map[string]any{"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi", "label": "Newer Enzo session", "idle": true, "agent_protocol": "v7", "last_input_at": "2025-01-01T00:00:00Z"})
	require.Equal(t, "idle", hello["session"].(map[string]any)["status"])
	omniChatAge(t, a, chatSessionEnzoNew, 5*time.Minute)
	session := listedSession(t, a, tokenOne, sessionOne, chatSessionEnzoNew)
	require.Equal(t, "idle", session["status"], "still idle past the active window")
	dm := a.send(t, tokenOne, sessionOne, map[string]any{"to": "@enzo", "body": "acorda pro review", "request_id": requestIDOne})
	require.Equal(t, []string{chatSessionEnzoNew}, woke(dm), "an idle session can still be woken")
	omniHello(t, a, enzo, map[string]any{"session_id": chatSessionEnzoOld, "project_id": "mainframe", "harness": "pi", "label": "Older Enzo session", "agent_protocol": "v7", "last_input_at": "2025-01-02T00:00:00Z"})
	omniChatAge(t, a, chatSessionEnzoOld, 60*time.Second)
	dm = a.send(t, tokenOne, sessionOne, map[string]any{"to": "@enzo", "body": "outra pergunta", "request_id": requestIDTwo})
	require.Equal(t, []string{chatSessionEnzoOld}, woke(dm), "more recent input wins")
	omniChatAge(t, a, chatSessionEnzoNew, 30*time.Minute)
	require.Equal(t, "closed", listedSession(t, a, tokenOne, sessionOne, chatSessionEnzoNew)["status"], "past the idle window")
	omniChatAge(t, a, chatSessionEnzoNew, 2*time.Hour)
	require.Nil(t, listedSession(t, a, tokenOne, sessionOne, chatSessionEnzoNew))
	require.Equal(t, "invalid_request", a.toolError(t, enzo, "hello", map[string]any{"session_id": chatSessionEnzoNew, "project_id": "mainframe", "harness": "pi", "label": "Newer Enzo session", "idle": "yes"}))
}

// The last prompt preview: cut to 140 runes, kept by heartbeats, cleared by
// an empty or blank value, never a control character; list_sessions shows
// it with its instant and the branch. (TestOmniAgentLastPrompt)
func TestPortedAgentLastPrompt(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	hello := func(args map[string]any) map[string]any {
		full := map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "branch": "feat/anexos"}
		for k, v := range args {
			full[k] = v
		}
		return a.tool(t, credential, "hello", full)["session"].(map[string]any)
	}
	item := hello(nil)
	require.Equal(t, "", item["last_prompt"])
	require.Nil(t, item["last_prompt_at"])
	item = hello(map[string]any{"last_prompt": strings.Repeat("ç", 200)})
	stored := item["last_prompt"].(string)
	require.Equal(t, 140, utf8.RuneCountInString(stored))
	require.Equal(t, strings.Repeat("ç", 140), stored)
	at := item["last_prompt_at"]
	require.NotEmpty(t, at)
	item = hello(nil)
	require.Equal(t, stored, item["last_prompt"])
	require.Equal(t, at, item["last_prompt_at"])
	require.Equal(t, "feat/anexos", listedSession(t, a, credential, sessionOne, sessionOne)["branch"])
	// get_status shows the owner's sessions with the preview, cut for a model.
	status := a.tool(t, credential, "get_status", map[string]any{"session_id": sessionOne})
	own := status["sessions"].([]any)[0].(map[string]any)
	require.True(t, strings.HasPrefix(stored, strings.TrimSuffix(own["last_prompt"].(string), "…")), own["last_prompt"])
	item = hello(map[string]any{"last_prompt": ""})
	require.Equal(t, "", item["last_prompt"])
	require.Nil(t, item["last_prompt_at"])
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
	require.NoError(t, err)
	require.Equal(t, "", agent.GetString("last_prompt"))
	require.True(t, agent.GetDateTime("last_prompt_at").IsZero())
	require.Equal(t, "", hello(map[string]any{"last_prompt": "   "})["last_prompt"])
	require.Equal(t, "invalid_request", a.toolError(t, credential, "hello", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "last_prompt": "linha\numa"}))
	require.Equal(t, "arruma o deploy do mainframe", hello(map[string]any{"last_prompt": "arruma o deploy do mainframe"})["last_prompt"])
}

// Overlaps: sessions of the same project sharing a path, on any branch
// (same_branch says how urgent), never across projects; a session belongs
// to the device that created it; paths and branches are bounded.
// (TestOmniPresenceOverlaps)
func TestPortedPresenceOverlaps(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, deviceOne := a.enroll(t)
	tokenTwo, deviceTwo := a.enrollLabeled(t, "Second workstation")
	require.NotEqual(t, deviceOne, deviceTwo)
	hello := func(token string, args map[string]any) map[string]any {
		return a.tool(t, token, "hello", args)["session"].(map[string]any)
	}
	first := hello(tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "branch": "feat/server", "paths": []any{"internal/hub/omni_store.go", "docs/README.md"}})
	require.Empty(t, first["overlaps"])
	require.Equal(t, "omni-user", first["owner_name"])
	require.Equal(t, "Engineering laptop", first["device_label"])
	second := hello(tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex", "label": "Documentation pass", "branch": "feat/ui", "paths": []any{"docs/README.md", "internal/site/app.tsx"}})
	overlaps := second["overlaps"].([]any)
	require.Len(t, overlaps, 1)
	overlap := overlaps[0].(map[string]any)
	require.Equal(t, sessionOne, overlap["session_id"])
	require.Equal(t, "Gateway rewrite work", overlap["label"])
	require.Equal(t, "omni-user", overlap["owner_name"])
	require.Equal(t, "feat/server", overlap["branch"])
	require.Equal(t, false, overlap["same_branch"])
	require.Equal(t, []any{"docs/README.md"}, overlap["paths"])
	second = hello(tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex", "label": "Documentation pass", "branch": "feat/server", "paths": []any{"docs/README.md"}})
	require.Equal(t, true, second["overlaps"].([]any)[0].(map[string]any)["same_branch"])
	require.Empty(t, hello(tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "codex", "label": "Documentation pass", "branch": "feat/server", "paths": []any{"internal/site/app.tsx"}})["overlaps"])
	require.Empty(t, hello(tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "pi", "harness": "codex", "label": "Documentation pass", "branch": "feat/server", "paths": []any{"docs/README.md"}})["overlaps"])
	sessions := omniFlatSessions(a.tool(t, tokenOne, "list_sessions", map[string]any{"session_id": sessionOne}))
	require.Len(t, sessions, 2)
	for _, raw := range sessions {
		require.NotEmpty(t, raw.(map[string]any)["device_label"])
	}
	require.Len(t, omniFlatSessions(a.tool(t, tokenOne, "list_sessions", map[string]any{"session_id": sessionOne, "project": "pi"})), 1)
	require.Equal(t, "forbidden", a.toolError(t, tokenTwo, "hello", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Stolen session id"}))
	for _, bad := range []map[string]any{{"paths": []any{"/etc/passwd"}}, {"paths": []any{"../secrets"}}, {"branch": strings.Repeat("b", 121)}} {
		args := map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"}
		for k, v := range bad {
			args[k] = v
		}
		require.Equal(t, "invalid_request", a.toolError(t, tokenOne, "hello", args))
	}
}

// Events: a message wakes only the destination device; a request also the
// owner's other devices; an answer the asker's; at most sixteen streams per
// device. (TestOmniEventStream; its approval event went with approvals)
func TestPortedEventStream(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, _ := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	omniHello(t, a, tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here"})
	streamOne, _ := a.openStream(t, tokenOne)
	streamTwo, _ := a.openStream(t, tokenTwo)
	sent := a.send(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "body": "ping", "request_id": requestIDOne})
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, streamTwo)) == 1 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]any{"kind": "message", "id": sent["id"]}, omniStreamEvents(t, streamTwo)[0])
	require.Empty(t, omniStreamEvents(t, streamOne))
	created := a.delegate(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "title": "Review", "body": "please review", "request_id": requestIDTwo})
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, streamTwo)) == 2 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]any{"kind": "request", "id": created["id"]}, omniStreamEvents(t, streamTwo)[1])
	a.tool(t, tokenTwo, "reply_request", map[string]any{"session_id": sessionTwo, "id": created["id"], "status": "accepted"})
	require.Eventually(t, func() bool { return len(omniStreamEvents(t, streamOne)) == 2 }, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]any{"kind": "request", "id": created["id"]}, omniStreamEvents(t, streamOne)[0])
	require.Equal(t, map[string]any{"kind": "request_update", "id": created["id"]}, omniStreamEvents(t, streamOne)[1])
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

// Direct messages: idempotent by request_id, device and person addresses
// reach the elected session, never back to the sender; bounds and ownership
// are checked; conversations are never exposed by the collection API.
// (TestOmniMessagesInboxAndAcknowledge; ack by id went with acknowledge)
func TestPortedMessagesInbox(t *testing.T) {
	a := newOmniTestAPI(t)
	tokenOne, _ := a.enroll(t)
	tokenTwo, deviceTwo := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, tokenOne, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Requester session here"})
	omniHello(t, a, tokenTwo, map[string]any{"session_id": sessionTwo, "project_id": "mainframe", "harness": "pi", "label": "Worker session here", "inbox_pin": true})
	sent := a.send(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "body": "hello", "request_id": requestIDOne})
	require.Equal(t, "queued", sent["delivery"].(map[string]any)["state"])
	messageID := sent["id"].(string)
	require.Regexp(t, `^[a-z0-9]{15}$`, messageID)
	require.Equal(t, messageID, a.send(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "body": "hello again", "request_id": requestIDOne})["id"])
	a.send(t, tokenOne, sessionOne, map[string]any{"to": "device:" + deviceTwo, "body": "by device", "request_id": requestIDTwo})
	require.Empty(t, pageItems(a.inbox(t, tokenOne, sessionOne)))
	items := a.take(t, tokenTwo, sessionTwo)
	require.Equal(t, []string{"hello", "by device"}, itemBodies(items))
	for _, item := range items {
		require.Equal(t, "message", item["kind"])
		require.Equal(t, "omni-user", item["author_name"])
	}
	require.Empty(t, pageItems(a.inbox(t, tokenTwo, sessionTwo)))
	require.Equal(t, "invalid_request", a.sendError(t, tokenOne, sessionOne, map[string]any{"to": sessionOne, "body": "self", "request_id": omniUUIDn(4)}))
	require.Equal(t, "invalid_request", a.sendError(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "body": strings.Repeat("a", 8193), "request_id": omniUUIDn(5)}))
	require.Equal(t, "invalid_request", a.sendError(t, tokenOne, sessionOne, map[string]any{"to": sessionTwo, "body": "bad\x00byte", "request_id": omniUUIDn(5)}))
	require.Equal(t, "forbidden", a.sendError(t, tokenTwo, sessionOne, map[string]any{"to": sessionTwo, "body": "spoof", "request_id": omniUUIDn(6)}))
	require.Equal(t, "not_found", a.toolError(t, tokenOne, "read_inbox", map[string]any{"session_id": omniUUIDn(7)}))
	require.Equal(t, 403, a.request("GET", "/api/collections/mm_messages/records", a.token, nil).Code)
	agents := omniJSON(t, a.request("GET", "/api/collections/mm_agents/records", a.token, nil), 200)
	require.EqualValues(t, 2, agents["totalItems"])
	require.Equal(t, 200, a.request("GET", "/api/collections/mm_requests/records", a.token, nil).Code)
	guest := omniJSON(t, a.request("GET", "/api/collections/mm_agents/records", "", nil), 200)
	require.EqualValues(t, 0, guest["totalItems"])
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_agents/records/"+agents["items"].([]any)[0].(map[string]any)["id"].(string), "", nil).Code)
}

// The owner grant speaks as the owner: its message reaches the owner's
// session as the person's words, with no agent label.
// (TestOmniOwnerGrantSpeaksAsOwner)
func TestPortedOwnerGrantSpeaksAsOwner(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "agent_protocol": "v7", "label": "Owner Pi"})
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "harness": "desktop", "idle": true, "label": "Megamind broker"})
	_, err := a.app.DB().Insert("mm_operator_grants", dbx.Params{"id": "ownervoice00001", "actor": a.user.Id, "oauth_client_id": client, "scopes": `["owner"]`, "expires_at": "2099-01-01 00:00:00.000Z"}).Execute()
	require.NoError(t, err)
	a.send(t, duet, sessionTwo, map[string]any{"to": sessionOne, "body": "Run the tests", "request_id": requestIDOne})
	items := pageItems(a.inbox(t, pi, sessionOne))
	require.Len(t, items, 1)
	require.Equal(t, "person", items[0]["author_kind"])
	require.NotContains(t, items[0], "author_label")
	require.NotContains(t, items[0], "from_label")
	from := items[0]["from"].(map[string]any)
	require.NotContains(t, from, "label")
	require.Equal(t, "person", from["kind"])
}
