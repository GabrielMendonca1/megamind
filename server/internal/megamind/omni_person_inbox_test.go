//go:build testing

package megamind_test

import (
	"fmt"

	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

func TestOmniPersonInboxReplyElection(t *testing.T) {
	for _, closed := range []bool{false, true} {
		name := "live origin wins"
		if closed {
			name = "closed origin: the person's session of the reply's project"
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
			root := a.tool(t, gabriel, "send_message", map[string]any{"session_id": x, "to": "actor:pb:" + sender.GetString("owner"), "body": "Question from P1", "request_id": requestIDOne})
			if closed {
				a.tool(t, gabriel, "bye", map[string]any{"session_id": x, "summary": "Closed origin"})
			}
			reply := a.tool(t, danilo, "send_message", map[string]any{"session_id": sessionOne, "to": "@gabriel", "reply_to": root["id"], "body": "Answer from P2", "request_id": requestIDTwo})
			winner, loser := x, y
			if closed {
				// The ended origin cannot take it: the item is the person's,
				// in its own project (p2), never the latest input elsewhere.
				winner, loser = y, z
			}
			read := func(id string) map[string]any {
				return a.tool(t, gabriel, "read_inbox", map[string]any{"session_id": id})
			}
			require.Empty(t, read(loser)["items"], "only one session gets the reply")
			batch := read(winner)
			require.Len(t, batch["items"], 1)
			require.Equal(t, "chat:"+reply["id"].(string), batch["items"].([]any)[0].(map[string]any)["reply_ref"])
			hello(gabriel, loser, "p2", 0)
			require.Empty(t, read(loser)["items"], "a second session cannot take an offered item")
			a.tool(t, gabriel, "read_inbox", map[string]any{"session_id": winner, "cursor": batch["cursor"]})
			require.Empty(t, read(winner)["items"])
		})
	}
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

func TestOmniPersonInboxVirginHomeDoesNotWin(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	owner, _, receiver := omniChatPartner(t, a, "virgin@example.com", "virgin", "Recipient")
	t.Setenv("MEGAMIND_INBOX_HOME_OMNI", fmt.Sprintf(`{%q:"/Users/biel/Biel"}`, owner.Id))
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender pane"})
	read := func(id string) []any {
		return a.tool(t, receiver, "read_inbox", map[string]any{"session_id": id})["items"].([]any)
	}
	// The person is working in another project; a fresh home session opens
	// later. An item of the sender's project goes to neither: it waits for
	// a session of that project.
	omniHello(t, a, receiver, map[string]any{"session_id": chatSessionEnzoNew, "label": "Working elsewhere", "project_id": "other", "agent_protocol": "v7", "last_input_at": "2026-01-01T00:00:00Z"})
	omniHello(t, a, receiver, map[string]any{"session_id": sessionTwo, "label": "Virgin home", "last_input_at": nil, "cwd": "/Users/biel/Biel", "project_id": "Biel", "agent_protocol": "v7"})
	sent := a.tool(t, sender, "send_message", map[string]any{"session_id": sessionOne, "to": "@virgin", "body": "Report", "request_id": requestIDOne})
	require.Equal(t, true, sent["held"])
	require.Empty(t, read(sessionTwo))
	require.Empty(t, read(chatSessionEnzoNew))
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
