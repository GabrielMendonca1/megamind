//go:build testing

package megamind_test

import (
	"fmt"

	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

func TestOmniPersonInboxReplyElection(t *testing.T) {
	for _, closed := range []bool{false, true} {
		name := "live origin wins"
		if closed {
			name = "closed origin falls back across projects"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
			a := newOmniTestAPI(t)
			danilo, _ := a.enroll(t)
			_, _, gabriel := omniChatPartner(t, a, "gabriel@example.com", "gabriel", "Gabriel laptop")
			x, y, z := sessionTwo, chatSessionEnzoNew, chatSessionEnzoOld
			hello := func(token, id, project string, minutes int) {
				omniHello(t, a, token, map[string]any{"session_id": id, "label": project + " session", "project_id": project, "agent_protocol": "v7", "last_input_at": time.Now().Add(-time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339)})
			}
			hello(danilo, sessionOne, "p2", 1)
			hello(gabriel, x, "p1", 5)
			hello(gabriel, y, "p2", 3)
			hello(gabriel, z, "p3", 2)
			// Send the root to Danilo's actor address, using his session's owner.
			sender, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
			require.NoError(t, err)
			root := a.tool(t, gabriel, "send", map[string]any{"session_id": x, "to": "actor:pb:" + sender.GetString("owner"), "body": "Question from P1", "hold_when_offline": true, "request_id": requestIDOne})
			if closed {
				a.tool(t, gabriel, "bye", map[string]any{"session_id": x, "summary": "Closed origin"})
			}
			reply := a.tool(t, danilo, "send", map[string]any{"session_id": sessionOne, "to": "@gabriel", "reply_to": root["id"], "body": "Answer from P2", "request_id": requestIDTwo})
			winner := x
			if closed {
				winner = z
			}
			read := func(id string) map[string]any {
				return a.tool(t, gabriel, "read", map[string]any{"session_id": id, "cursor": ""})
			}
			require.Empty(t, read(y)["items"], "the matching project must not get the reply")
			batch := read(winner)
			require.Len(t, batch["items"], 1)
			require.Equal(t, "chat:"+reply["id"].(string), batch["items"].([]any)[0].(map[string]any)["reply_ref"])
			hello(gabriel, y, "p2", 0)
			require.Empty(t, read(y)["items"], "a second session cannot take an offered item")
			a.tool(t, gabriel, "acknowledge", map[string]any{"session_id": winner, "cursor": batch["cursor"]})
			require.Empty(t, read(winner)["items"])
		})
	}
}

func TestOmniPersonInboxHiddenWinsWithoutBecomingPublic(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "personal@example.com", "personal", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Project session", "agent_protocol": "v7", "last_input_at": time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)})
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "project_id": "unscoped", "label": "Private session", "agent_protocol": "v7", "hidden": true, "last_input_at": time.Now().UTC().Format(time.RFC3339)})
	dm := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@personal", "body": "Personal DM", "request_id": requestIDOne})
	require.NotContains(t, dm["delivery"], "session_id")
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionTwo})
	require.NoError(t, err)
	deviceItem := a.tool(t, sender, "send_message", map[string]any{"from_session": sessionOne, "to": "device:" + agent.GetString("device"), "body": "Not for the private pane", "request_id": requestIDTwo})
	read := func(id string) []any {
		return a.tool(t, receiver, "read", map[string]any{"session_id": id, "cursor": ""})["items"].([]any)
	}
	hidden := read(chatSessionEnzoNew)
	require.Len(t, hidden, 1)
	require.Equal(t, "chat:"+dm["id"].(string), hidden[0].(map[string]any)["reply_ref"])
	visible := read(sessionTwo)
	require.Len(t, visible, 1)
	require.Equal(t, deviceItem["message_id"], visible[0].(map[string]any)["id"])
	require.NotContains(t, fmt.Sprint(a.tool(t, sender, "who", map[string]any{})), chatSessionEnzoNew)
}

func TestOmniPersonInboxHeldPastExpiryGoesToFirstHello(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, receiver := omniChatPartner(t, a, "offline@example.com", "offline", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	dm := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@offline", "body": "Chat DM", "hold_when_offline": true, "request_id": requestIDOne})
	require.Equal(t, "held", dm["delivery"].(map[string]any)["state"])
	direct := a.tool(t, sender, "send_message", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + owner.Id, "body": "Direct DM", "request_id": requestIDTwo})
	request := omniUserRequestCreate(t, a, sender, sessionOne, "@offline", 140)
	for table, id := range map[string]any{"mm_chat_messages": dm["id"], "mm_messages": direct["message_id"], "mm_requests": request["id"]} {
		_, err := a.app.DB().NewQuery("UPDATE " + table + " SET expires_at = '2000-01-01 00:00:00.000Z' WHERE id = {:id}").Bind(dbx.Params{"id": id}).Execute()
		require.NoError(t, err)
	}
	megamind.OmniExpireForTest(a.app)
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "First session", "agent_protocol": "v7", "project_id": "different"})
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Second session", "agent_protocol": "v7", "last_input_at": time.Now().UTC().Format(time.RFC3339), "inbox_pin": true})
	read := func(id string) map[string]any {
		return a.tool(t, receiver, "read", map[string]any{"session_id": id, "cursor": ""})
	}
	// The first hello reserved the held items, but nothing was offered yet: a
	// session with real input that appears before the read takes them (§1 rule 2).
	require.Empty(t, read(sessionTwo)["items"])
	batch := read(chatSessionEnzoNew)
	refs := []any{}
	for _, raw := range batch["items"].([]any) {
		refs = append(refs, raw.(map[string]any)["reply_ref"])
	}
	require.ElementsMatch(t, []any{"chat:" + dm["id"].(string), "direct:" + direct["message_id"].(string), "request:" + request["id"].(string)}, refs)
	ack := a.tool(t, receiver, "acknowledge", map[string]any{"session_id": chatSessionEnzoNew, "cursor": batch["cursor"]})
	for _, raw := range ack["intake"].([]any) {
		require.Equal(t, "committed", raw.(map[string]any)["state"])
	}
	require.Empty(t, read(sessionTwo)["items"])
}

// A pin does not make a session that never had input win a person DM.
func TestOmniPersonInboxPinWithoutInputDoesNotWin(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "pinned@example.com", "pinned", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Working pane", "agent_protocol": "v7", "last_input_at": time.Now().UTC().Format(time.RFC3339)})
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Pinned fresh", "agent_protocol": "v7", "inbox_pin": true, "last_input_at": nil})
	sent := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@pinned", "body": "Report", "request_id": requestIDOne})
	require.Equal(t, sessionTwo, sent["delivery"].(map[string]any)["session_id"])
}

func TestOmniPersonInboxOfferDoesNotMoveWhenInputChanges(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, receiver := omniChatPartner(t, a, "once@example.com", "once", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender session"})
	presence := func(id string, pin bool) {
		omniHello(t, a, receiver, map[string]any{"session_id": id, "label": "Recipient session", "agent_protocol": "v7", "inbox_pin": pin})
	}
	presence(sessionTwo, true)
	presence(chatSessionEnzoNew, false)
	dm := a.tool(t, sender, "send_message", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + owner.Id, "body": "Only one session can take this", "request_id": requestIDOne})
	read := func(id string) map[string]any {
		return a.tool(t, receiver, "read", map[string]any{"session_id": id, "cursor": ""})
	}
	first := read(sessionTwo)
	require.Len(t, first["items"], 1)
	require.Equal(t, dm["message_id"], first["items"].([]any)[0].(map[string]any)["id"])
	presence(sessionTwo, false)
	presence(chatSessionEnzoNew, true)
	require.Empty(t, read(chatSessionEnzoNew)["items"])
	ack := a.tool(t, receiver, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": first["cursor"]})
	require.Equal(t, "committed", ack["intake"].([]any)[0].(map[string]any)["state"])
	require.Empty(t, read(chatSessionEnzoNew)["items"])
}

func TestOmniPersonInboxVirginHomeDoesNotWin(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, receiver := omniChatPartner(t, a, "virgin@example.com", "virgin", "Recipient")
	t.Setenv("MEGAMIND_INBOX_HOME_OMNI", fmt.Sprintf(`{%q:"/Users/biel/Biel"}`, owner.Id))
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane"})
	read := func(id string) []any {
		return a.tool(t, receiver, "read", map[string]any{"session_id": id, "cursor": ""})["items"].([]any)
	}
	// The person is working in another session; a fresh home session opens later.
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Working elsewhere", "project_id": "other", "agent_protocol": "v7", "last_input_at": "2026-01-01T00:00:00Z"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Virgin home", "last_input_at": nil, "cwd": "/Users/biel/Biel", "project_id": "Biel", "agent_protocol": "v7"})
	sent := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@virgin", "body": "Report", "request_id": requestIDOne})
	require.Equal(t, chatSessionEnzoNew, sent["delivery"].(map[string]any)["session_id"])
	require.Empty(t, read(sessionTwo))
	require.Len(t, read(chatSessionEnzoNew), 1)
}

// With no other live session, a session without input yet still receives
// the person's items (§4 protects only against capture while another is active).
func TestOmniPersonInboxLoneFreshSessionReceives(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "lone@example.com", "lone", "Recipient")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Only session", "last_input_at": nil, "agent_protocol": "v7"})
	sent := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@lone", "body": "Hello", "request_id": requestIDOne})
	require.Equal(t, sessionTwo, sent["delivery"].(map[string]any)["session_id"])
	require.Len(t, a.tool(t, receiver, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})["items"], 1)
}

func TestOmniPersonInboxSameOwnerReportDoesNotWake(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_DESKTOP_HUMAN_INGRESS_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Child pane", "agent_protocol": "v7", "last_input_at": nil})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "label": "Owner pane", "agent_protocol": "v7", "inbox_pin": true})
	to := "actor:pb:" + a.user.Id
	a.tool(t, token, "send_message", map[string]any{"from_session": sessionOne, "to": to, "body": "Informational report", "request_id": requestIDOne})
	a.tool(t, token, "send_message", map[string]any{"from_session": sessionOne, "to": sessionTwo, "body": "Explicit follow-up", "request_id": requestIDTwo})
	a.tool(t, token, "request_create", map[string]any{"from_session": sessionOne, "to": to, "title": "Check report", "body": "Please act", "request_id": omniUUIDn(25)})
	batch := a.tool(t, token, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, batch["items"], 3)
	for _, raw := range batch["items"].([]any) {
		item := raw.(map[string]any)
		if item["body"] == "Informational report" {
			require.Equal(t, sessionOne, item["from"].(map[string]any)["session_id"])
			require.Equal(t, "Child pane", item["from"].(map[string]any)["label"])
			require.Equal(t, false, item["wake"])
		} else {
			require.NotContains(t, item, "wake")
		}
	}
	history, _ := a.v8(t, token, "session_read", map[string]any{"session": sessionOne, "view": "history"})
	for _, raw := range history["items"].([]any) {
		item := raw.(map[string]any)
		if item["body"] == "Informational report" {
			require.Equal(t, "report", item["kind"])
			require.Equal(t, sessionOne, item["from"].(map[string]any)["session_id"])
			require.Equal(t, map[string]any{"kind": "person", "handle": "omni-user"}, item["to"])
			require.NotContains(t, item, "to_session_id")
			goto handled
		}
	}
	t.Fatal("child history omitted the person-addressed report")
handled:
	// Once a pane handles it, the destination is still the person; the
	// handling pane is extra metadata, never a replacement.
	a.tool(t, token, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	history, _ = a.v8(t, token, "session_read", map[string]any{"session": sessionOne, "view": "history"})
	for _, raw := range history["items"].([]any) {
		item := raw.(map[string]any)
		if item["body"] == "Informational report" {
			require.Equal(t, map[string]any{"kind": "person", "handle": "omni-user"}, item["to"])
			return
		}
	}
	t.Fatal("child history lost the handled report")
}

func TestOmniPersonInboxSendFallsBackFromClosedSession(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_DESKTOP_HUMAN_INGRESS_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Child pane", "agent_protocol": "v7", "last_input_at": nil})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "label": "Origin pane"})
	a.tool(t, token, "bye", map[string]any{"session_id": sessionTwo, "summary": "Closed origin"})
	for i, name := range []string{"send", "send_message"} {
		from := "session_id"
		if name == "send_message" {
			from = "from_session"
		}
		result := a.tool(t, token, name, map[string]any{from: sessionOne, "to": sessionTwo, "body": name + " report", "request_id": omniUUIDn(50 + i)})
		require.Equal(t, "held", result["delivery"].(map[string]any)["state"])
	}
	desktop := omniUUIDn(60)
	omniHello(t, a, token, map[string]any{"session_id": desktop, "label": "Desktop sender", "harness": "desktop"})
	a.tool(t, token, "send", map[string]any{"session_id": desktop, "to": sessionTwo, "body": "Desktop input", "request_id": omniUUIDn(61), "human": true})
	typed := map[string]any{"session_id": sessionOne, "to": "session:" + sessionTwo, "body": "Agent context", "request_id": omniUUIDn(62), "turn_origin": map[string]any{"kind": "local_user"}, "include_user_request": true, "prompt_parts": []any{map[string]any{"type": "text", "text": "User input"}}}
	typed["wake"] = true
	require.Equal(t, "invalid_request", a.toolError(t, token, "send", map[string]any{"v7": typed}))
	delete(typed, "wake")
	a.tool(t, token, "send", map[string]any{"v7": typed})
	omniHello(t, a, token, map[string]any{"session_id": chatSessionEnzoNew, "label": "Next recipient", "agent_protocol": "v7", "inbox_pin": true})
	batch := a.tool(t, token, "read", map[string]any{"session_id": chatSessionEnzoNew, "cursor": ""})
	require.Len(t, batch["items"], 4)
	for _, raw := range batch["items"].([]any) {
		item := raw.(map[string]any)
		require.Equal(t, "actor", item["to_kind"])
		require.Equal(t, true, item["from_self"])
		switch item["body"] {
		case "send report", "send_message report":
			require.Equal(t, false, item["wake"])
		default:
			require.NotContains(t, item, "wake", "human prompts retain normal wake behavior")
		}
	}
}

func TestOmniPersonInboxReassignsUncommittedOffer(t *testing.T) {
	for _, scenario := range []string{"closed", "expired", "pre-migration"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
			a := newOmniTestAPI(t)
			sender, _ := a.enroll(t)
			_, _, receiver := omniChatPartner(t, a, "lease@example.com", "lease", "Recipient laptop")
			omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane"})
			hello := func(id string, pin bool) {
				omniHello(t, a, receiver, map[string]any{"session_id": id, "label": "Recipient pane", "agent_protocol": "v7", "inbox_pin": pin})
			}
			hello(sessionTwo, true)
			hello(chatSessionEnzoNew, false)
			a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@lease", "body": "Recover this", "request_id": requestIDOne})
			read := func(id string) map[string]any {
				return a.tool(t, receiver, "read", map[string]any{"session_id": id, "cursor": ""})
			}
			ack := func(id string, batch map[string]any) any {
				return a.tool(t, receiver, "acknowledge", map[string]any{"session_id": id, "cursor": batch["cursor"]})["intake"].([]any)[0].(map[string]any)["state"]
			}
			first := read(sessionTwo)
			require.Len(t, first["items"], 1)
			hello(sessionTwo, false)
			hello(chatSessionEnzoNew, true)
			if scenario == "pre-migration" {
				_, err := a.app.DB().NewQuery("DELETE FROM mm_person_inbox").Execute()
				require.NoError(t, err)
				require.Empty(t, read(chatSessionEnzoNew)["items"])
				require.Equal(t, "committed", ack(sessionTwo, first))
				return
			}
			if scenario == "closed" {
				a.tool(t, receiver, "bye", map[string]any{"session_id": sessionTwo, "summary": "Closed pane"})
			} else {
				_, err := a.app.DB().NewQuery("UPDATE mm_inbox_intake SET expires_at = '2000-01-01 00:00:00.000Z'").Execute()
				require.NoError(t, err)
			}
			second := read(chatSessionEnzoNew)
			require.Len(t, second["items"], 1)
			require.Equal(t, "fenced", ack(sessionTwo, first))
			require.Equal(t, "committed", ack(chatSessionEnzoNew, second))
			require.Empty(t, read(chatSessionEnzoNew)["items"])
		})
	}
}

func TestOmniPersonInboxHiddenRequestReplyStaysPrivate(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "private@example.com", "private", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane", "agent_protocol": "v7"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Hidden pane", "agent_protocol": "v7", "hidden": true})
	req := omniUserRequestCreate(t, a, sender, sessionOne, "@private", 151)
	response := a.tool(t, receiver, "reply", map[string]any{"session_id": sessionTwo, "id": req["id"], "status": "accepted", "result": "Working on it"})
	require.Equal(t, sessionTwo, response["handled_by_session"])
	for _, view := range []map[string]any{
		a.tool(t, sender, "requests_list", map[string]any{"session_id": sessionOne, "box": "outbox"}),
		a.tool(t, sender, "read", map[string]any{"session_id": sessionOne, "cursor": ""}),
		omniJSON(t, a.request("GET", "/api/omni/me/requests?box=outbox", a.token, nil), 200),
		omniJSON(t, a.request("GET", "/api/collections/mm_requests/records/"+req["id"].(string), a.token, nil), 200),
	} {
		require.NotContains(t, fmt.Sprint(view), sessionTwo)
		require.Contains(t, fmt.Sprint(view), "Working on it")
	}
}

func TestOmniPersonInboxTaskSkipsPinnedLegacy(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "task@example.com", "task", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane", "agent_protocol": "v7"})
	task := a.tool(t, sender, "reply", map[string]any{"v7": map[string]any{"session_id": sessionOne, "op": "open", "room": "mainframe", "title": "Assigned task", "body": "Review fixture", "to": "@task"}})["task"].(map[string]any)
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Pinned legacy pane", "inbox_pin": true})
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "V7 recipient pane", "agent_protocol": "v7"})
	batch := a.tool(t, receiver, "read", map[string]any{"session_id": chatSessionEnzoNew, "cursor": ""})
	require.Len(t, batch["items"], 1)
	require.Equal(t, task["id"], batch["items"].([]any)[0].(map[string]any)["id"])
}

func TestOmniPersonInboxHoldAgeReleasesDirectSlots(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, _ := omniChatPartner(t, a, "aged@example.com", "aged", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane"})
	args := map[string]any{"from_session": sessionOne, "to": "actor:pb:" + owner.Id, "body": "Aged item"}
	for i := 0; i < 100; i++ {
		args["request_id"] = omniUUIDn(2000 + i)
		a.tool(t, sender, "send_message", args)
	}
	args["request_id"] = omniUUIDn(2100)
	require.Equal(t, "rate_limited", a.toolError(t, sender, "send_message", args))
	_, err := a.app.DB().NewQuery("UPDATE mm_messages SET created = '2000-01-01 00:00:00.000Z'").Execute()
	require.NoError(t, err)
	megamind.OmniExpireForTest(a.app)
	a.tool(t, sender, "send_message", args)
}

func TestOmniPersonInboxRenewedRequestDeadlineIsFixedAndProjected(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "ttl@example.com", "ttl", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane"})
	req := a.tool(t, sender, "request_create", map[string]any{"from_session": sessionOne, "to": "@ttl", "title": "Review fixture", "body": "Check deadline", "ttl_hours": 2, "request_id": requestIDOne})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Recipient pane", "agent_protocol": "v7"})
	for i := 0; i < 2; i++ {
		_, err := a.app.DB().NewQuery("UPDATE mm_requests SET expires_at = '2000-01-01 00:00:00.000Z' WHERE id = {:id}").Bind(dbx.Params{"id": req["id"]}).Execute()
		require.NoError(t, err)
		batch := a.tool(t, receiver, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
		require.Len(t, batch["items"], 1)
		raw := batch["items"].([]any)[0].(map[string]any)["expires_at"]
		require.IsType(t, "", raw)
		at, err := time.Parse(time.RFC3339, raw.(string))
		require.NoError(t, err)
		require.WithinDuration(t, time.Now().Add(2*time.Hour), at, 3*time.Second)
	}
}

func TestOmniPersonInboxOfflineCountCap(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, _ := omniChatPartner(t, a, "cap@example.com", "capacity", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane"})
	posted := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@capacity", "hold_when_offline": true, "body": "Pending item", "request_id": requestIDTwo})
	// Fill the persisted wake backlog without tripping the independent sender rate limit.
	_, err := a.app.DB().NewQuery(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 99)
 INSERT INTO mm_chat_wakes(id,message,session,device,recipient,explicit,created)
 SELECT printf('wake%011d',x),w.message,w.session,w.device,w.recipient,w.explicit,w.created FROM n,mm_chat_wakes w WHERE w.message={:id}`).Bind(dbx.Params{"id": posted["id"]}).Execute()
	require.NoError(t, err)

	args := map[string]any{"from_session": sessionOne, "to": "actor:pb:" + owner.Id, "body": "One too many", "request_id": requestIDOne}
	require.Equal(t, "rate_limited", a.toolError(t, sender, "send_message", args))
}

func TestOmniPersonInboxOfflineByteCapCountsAttachmentMetadata(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, _ := omniChatPartner(t, a, "bytes@example.com", "byte-cap", "Recipient laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane"})
	posted := a.tool(t, sender, "send", map[string]any{"session_id": sessionOne, "to": "@byte-cap", "hold_when_offline": true, "body": "Pending file", "request_id": requestIDTwo})
	_, err := a.app.DB().NewQuery(`UPDATE mm_chat_messages SET attachments_meta = '[{"size":67108864}]' WHERE id = {:id}`).Bind(dbx.Params{"id": posted["id"]}).Execute()
	require.NoError(t, err)
	args := map[string]any{"from_session": sessionOne, "to": "actor:pb:" + owner.Id, "body": "Over byte quota", "request_id": requestIDOne}
	require.Equal(t, "rate_limited", a.toolError(t, sender, "send_message", args))
}

// A hidden pane that acknowledges a same-owner person-addressed report must
// not appear as to_session_id in the sender's history (review 2026-12-06).
func TestOmniPersonInboxHiddenHandlerStaysOutOfHistory(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Child pane", "agent_protocol": "v7", "last_input_at": nil})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "label": "Hidden pane", "agent_protocol": "v7", "inbox_pin": true, "hidden": true})
	a.tool(t, token, "send_message", map[string]any{"from_session": sessionOne, "to": "actor:pb:" + a.user.Id, "body": "Private handler report", "request_id": requestIDOne})
	batch := a.tool(t, token, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	a.tool(t, token, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	history, _ := a.v8(t, token, "session_read", map[string]any{"session": sessionOne, "view": "history"})
	for _, raw := range history["items"].([]any) {
		item := raw.(map[string]any)
		if item["body"] == "Private handler report" {
			require.Equal(t, map[string]any{"kind": "person", "handle": "omni-user"}, item["to"])
			require.NotContains(t, item, "to_session_id")
			return
		}
	}
	t.Fatal("history omitted the report")
}
