//go:build testing

package megamind_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// people is a company of three with one computer each: ana (a.user) sends, bob
// receives, eve looks on.
type people struct {
	*omniTestAPI
	t             *testing.T
	ana, bob, eve string // device credentials
	bobID         string
	sender        string // ana's session
}

func newPeople(t *testing.T) *people {
	a := newOmniTestAPI(t)
	p := &people{omniTestAPI: a, t: t, sender: uuid.NewString()}
	p.ana, _ = a.enroll(t)
	bob, _, credential := omniChatPartner(t, a, "bob@example.com", "bob", "Bob laptop")
	p.bob, p.bobID = credential, bob.Id
	_, _, p.eve = omniChatPartner(t, a, "eve@example.com", "eve", "Eve laptop")
	omniHello(t, a, p.ana, map[string]any{"session_id": p.sender, "label": "Ana's session", "agent_protocol": "v7"})
	return p
}

func (p *people) session(credential string, extra ...any) string {
	p.t.Helper()
	id := uuid.NewString()
	args := map[string]any{"session_id": id, "label": "Session " + id[:8], "agent_protocol": "v7"}
	for i := 0; i < len(extra); i += 2 {
		args[extra[i].(string)] = extra[i+1]
	}
	connector := args["connector"] == true
	delete(args, "connector")
	omniHello(p.t, p.omniTestAPI, credential, args)
	if connector { // it says no hello: the server keeps its row
		_, err := p.app.DB().NewQuery("UPDATE mm_agents SET harness = 'mcp' WHERE session_id = {:s}").Bind(dbx.Params{"s": id}).Execute()
		require.NoError(p.t, err)
	}
	return id
}

func (p *people) bodies(credential, session string) []string {
	p.t.Helper()
	return itemBodies(p.take(p.t, credential, session))
}

// direct is a message of ana's session for a person, outside their conversation.
func (p *people) direct(person, body string) string {
	p.t.Helper()
	r := p.seedItem(p.t, "message", "", map[string]any{"from_session": p.sender, "from_person": p.user.Id, "to_person": person, "body": body,
		"project": "mainframe", "expires_at": time.Now().Add(time.Hour), "client_id": p.sender + ":" + uuid.NewString()})
	require.NoError(p.t, megamind.ReceiptSeedForTest(p.app, r.Id, person, ""))
	return r.Id
}

func minutesAgo(n int) string {
	return time.Now().Add(-time.Duration(n) * time.Minute).UTC().Format(time.RFC3339)
}

// An item for a person reaches one session of theirs, the right one, and no
// other session of anybody.
func TestPersonItemReachesOneSession(t *testing.T) {
	for name, tc := range map[string]struct {
		right []any
		wrong [][]any
	}{
		"the latest input wins": {[]any{"last_input_at", minutesAgo(1)}, [][]any{{"last_input_at", minutesAgo(30)}, {"last_input_at", minutesAgo(50)}}},
		"receive here wins":     {[]any{"last_input_at", minutesAgo(50), "inbox_pin", true}, [][]any{{"last_input_at", minutesAgo(1)}}},
		"another project":       {[]any{"last_input_at", minutesAgo(50)}, [][]any{{"last_input_at", minutesAgo(1), "project_id", "other"}}},
		"no connector takes it": {[]any{"last_input_at", minutesAgo(50)}, [][]any{{"last_input_at", minutesAgo(1), "connector", true}}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPeople(t)
			// Whoever is older in every other way must win on the rule alone.
			right := p.session(p.bob, tc.right...)
			var wrong []string
			for _, extra := range tc.wrong {
				wrong = append(wrong, p.session(p.bob, extra...))
			}
			hers := p.session(p.eve, "last_input_at", minutesAgo(0))
			p.send(t, p.ana, p.sender, map[string]any{"to": "@bob", "body": "for bob, not @eve"})
			for _, id := range wrong {
				assert.Empty(t, p.bodies(p.bob, id))
			}
			assert.Empty(t, p.bodies(p.eve, hers))
			assert.Empty(t, p.bodies(p.ana, p.sender))
			assert.Equal(t, []string{"for bob, not @eve"}, p.bodies(p.bob, right))
		})
	}
}

// An ask for a person is that person's, and the answer finds who asked: in the
// session that asked, or in the one that follows it.
func TestAskFindsPersonAndAsker(t *testing.T) {
	for _, asker := range []string{"goes on", "ended"} {
		t.Run(asker, func(t *testing.T) {
			p := newPeople(t)
			his := p.session(p.bob)
			id := p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": "Look at it", "body": "please", "project": "mainframe"})["id"].(string)
			ask := p.stored(t, "ask", id)
			require.Equal(t, p.bobID, ask.GetString("to_person"))
			require.Len(t, p.take(t, p.bob, his), 1)
			back := p.sender
			if asker == "ended" {
				p.tool(t, p.ana, "bye", map[string]any{"session_id": p.sender, "summary": "Closed"})
				omniChatAge(t, p.omniTestAPI, p.sender, 2*time.Hour)
				back = p.session(p.ana)
			}
			p.tool(t, p.bob, "reply_request", map[string]any{"session_id": his, "id": id, "status": "done", "result": "it is fine"})
			got := p.take(t, p.ana, back)
			require.Len(t, got, 1)
			require.Equal(t, "it is fine", got[0]["body"], "%v", got[0])
		})
	}
}

// What a person's own session sends to them goes to another of their
// sessions, never back to the one that wrote.
func TestOwnItemDoesNotComeBack(t *testing.T) {
	p := newPeople(t)
	other := p.session(p.ana, "last_input_at", minutesAgo(50))
	omniHello(t, p.omniTestAPI, p.ana, map[string]any{"session_id": p.sender, "label": "Ana's session", "agent_protocol": "v7", "last_input_at": minutesAgo(0)})
	p.direct(p.user.Id, "to myself")
	require.Empty(t, p.bodies(p.ana, p.sender))
	got := p.take(t, p.ana, other)
	require.Equal(t, []string{"to myself"}, itemBodies(got))
	require.Equal(t, false, got[0]["wake"], "it did not ask for it: it does not wake")
	require.Equal(t, true, got[0]["from_self"])
}

// Every item says where it went, in the words the client answers with: a person,
// a session or a channel, and whether it was meant for this session. An answer
// goes to the session that asked, whoever that is.
func TestDeliveredItemsSayWhereTheyWent(t *testing.T) {
	p := newPeople(t)
	his := p.session(p.bob)
	p.direct(p.bobID, "for the person")
	p.send(t, p.ana, p.sender, map[string]any{"to": his, "body": "for the session"})
	p.send(t, p.ana, p.sender, map[string]any{"to": "#omni", "body": "for the channel, @bob"})
	ask := p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": "Look", "body": "for the person, to do", "project": "mainframe"})
	where := func(items []map[string]any) map[string][]any {
		out := map[string][]any{}
		for _, item := range items {
			for _, field := range []string{"id", "from", "project", "created_at", "message", "parts", "reply_ref"} {
				require.NotEmpty(t, item[field], "%s of %v", field, item)
			}
			out[item["body"].(string)] = []any{item["to"], item["to_kind"], item["routed"]}
		}
		return out
	}
	person := "actor:pb:" + p.bobID
	require.Equal(t, map[string][]any{
		"for the person": {person, "actor", "elected"}, "for the session": {his, "session", "direct"},
		"for the channel, @bob": {person, "actor", "elected"}, "for the person, to do": {person, "actor", "elected"},
	}, where(p.take(t, p.bob, his)))
	p.tool(t, p.bob, "reply_request", map[string]any{"session_id": his, "id": ask["id"], "status": "done", "result": "seen"})
	require.Equal(t, map[string][]any{"seen": {p.sender, "session", "direct"}}, where(p.take(t, p.ana, p.sender)))
}

// The history of a session says to whom each report went, a person, and which
// session took it only while that session is not hidden.
func TestHistorySaysWhoGotAReport(t *testing.T) {
	p := newPeople(t)
	other := p.session(p.ana)
	p.direct(p.user.Id, "the report")
	require.Len(t, p.take(t, p.ana, other), 1)
	report := func() map[string]any {
		body := p.tool(t, p.ana, "read_session", map[string]any{"session_id": p.sender, "session": p.sender, "view": "history"})
		for _, item := range pageItems(body) {
			if item["kind"] == "report" {
				return item
			}
		}
		require.Fail(t, "no report", "%v", body)
		return nil
	}
	got := report()
	require.Equal(t, "person", got["to"].(map[string]any)["kind"], "%v", got)
	require.Equal(t, other, got["to_session_id"], "%v", got)
	_, err := p.app.DB().NewQuery("UPDATE mm_agents SET hidden = 1 WHERE session_id = {:s}").Bind(dbx.Params{"s": other}).Execute()
	require.NoError(t, err)
	got = report()
	require.Equal(t, "person", got["to"].(map[string]any)["kind"])
	require.NotContains(t, got, "to_session_id")
}

// A reply answers the ask of a person from whichever of their sessions wrote
// it, also one in another project.
func TestReplyFromAnotherProjectAnswers(t *testing.T) {
	p := newPeople(t)
	his := p.session(p.bob)
	id := p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": "Look at it", "body": "please", "project": "mainframe"})["id"].(string)
	require.Len(t, p.take(t, p.bob, his), 1)
	omniHello(t, p.omniTestAPI, p.bob, map[string]any{"session_id": his, "label": "Moved on", "project_id": "other", "agent_protocol": "v7"})
	p.send(t, p.bob, his, map[string]any{"to": p.sender, "reply_to": id, "body": "it is fine"})
	require.Equal(t, "done", p.stored(t, "ask", id).GetString("state"))
}

// The same request twice is one request, also when its address stopped
// existing in between.
func TestRetryAfterTheAddressIsGone(t *testing.T) {
	p := newPeople(t)
	p.session(p.bob)
	args := map[string]any{"session_id": p.sender, "to": "@bob", "title": "Once", "body": "once", "project": "mainframe", "request_id": uuid.NewString()}
	first := p.tool(t, p.ana, "delegate_task", args)
	bob, err := p.app.FindRecordById("users", p.bobID)
	require.NoError(t, err)
	bob.Set("handle", "robert")
	require.NoError(t, p.app.Save(bob))
	require.Equal(t, first["id"], p.tool(t, p.ana, "delegate_task", args)["id"])
	var n int
	require.NoError(t, p.app.DB().NewQuery("SELECT count(*) FROM items WHERE body = 'once'").Row(&n))
	require.Equal(t, 1, n)

	// To a session that its person hides meanwhile.
	theirs := p.session(p.bob)
	args = map[string]any{"session_id": p.sender, "to": theirs, "title": "Again", "body": "again", "project": "mainframe", "request_id": uuid.NewString()}
	first = p.tool(t, p.ana, "delegate_task", args)
	_, err = p.app.DB().NewQuery("UPDATE mm_agents SET hidden = TRUE WHERE session_id = {:s}").Bind(dbx.Params{"s": theirs}).Execute()
	require.NoError(t, err)
	require.Equal(t, first["id"], p.tool(t, p.ana, "delegate_task", args)["id"])
}

// The desktop app shows what waits and never takes it: only the session it was
// for reads it.
func TestDesktopLeavesItemsToTheSessions(t *testing.T) {
	p := newPeople(t)
	desktop := uuid.NewString()
	omniHello(t, p.omniTestAPI, p.bob, map[string]any{"session_id": desktop, "harness": "desktop", "label": "Bob's desktop"})
	theirs := p.session(p.bob)
	p.send(t, p.ana, p.sender, map[string]any{"to": "@bob", "body": "for the person"})
	p.send(t, p.ana, p.sender, map[string]any{"to": theirs, "body": "for the session"})
	for range 2 {
		require.Empty(t, p.bodies(p.bob, desktop))
	}
	require.ElementsMatch(t, []string{"for the person", "for the session"}, p.bodies(p.bob, theirs))
}

// What an offer that lapsed or another session's offer allows: nothing.
func TestReplyNeedsALiveOffer(t *testing.T) {
	p := newPeople(t)
	his := p.session(p.bob)
	id := p.direct(p.bobID, "hello")
	require.Len(t, p.inbox(t, p.bob, his)["items"], 1) // offered, not confirmed
	_, err := p.app.DB().NewQuery("UPDATE receipts SET lease_until = '2000-01-01 00:00:00.000Z' WHERE item = {:i}").Bind(dbx.Params{"i": id}).Execute()
	require.NoError(t, err)
	require.Equal(t, "not_found", p.sendError(t, p.bob, his, map[string]any{"to": p.sender, "reply_to": id, "body": "late"}))
	require.Len(t, p.take(t, p.bob, his), 1)
	p.send(t, p.bob, his, map[string]any{"to": p.sender, "reply_to": id, "body": "in time"})
}

// A person's item that waited too long is given to nobody, and stays readable
// in the conversation.
func TestOldPersonItemIsNotDelivered(t *testing.T) {
	p := newPeople(t)
	id := p.send(t, p.ana, p.sender, map[string]any{"to": "@bob", "body": "weeks ago"})["id"].(string)
	_, err := p.app.DB().NewQuery("UPDATE items SET created = {:at} WHERE id = {:i}").Bind(dbx.Params{"i": id, "at": time.Now().Add(-15 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05.000Z")}).Execute()
	require.NoError(t, err)
	require.Empty(t, p.bodies(p.bob, p.session(p.bob)))
	_, err = p.app.FindRecordById("items", id)
	require.NoError(t, err)
}

// A session of somebody hidden from the company is not named by what it took,
// and nobody reaches it by its id.
func TestHiddenSessionIsNotNamed(t *testing.T) {
	p := newPeople(t)
	his := p.session(p.bob)
	id := p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": "Look at it", "body": "please", "project": "mainframe"})["id"].(string)
	p.take(t, p.bob, his)
	p.tool(t, p.bob, "reply_request", map[string]any{"session_id": his, "id": id, "status": "accepted"})
	message := p.send(t, p.ana, p.sender, map[string]any{"to": "@bob", "body": "note"})["id"].(string)
	p.take(t, p.bob, his)
	_, err := p.app.DB().NewQuery("UPDATE mm_agents SET hidden = 1 WHERE session_id = {:s}").Bind(dbx.Params{"s": his}).Execute()
	require.NoError(t, err)
	for _, path := range []string{"/sessions/" + p.sender + "/history", "/me/requests?box=outbox", "/person/people"} {
		res := p.request("GET", "/api/omni"+path, p.ana, nil)
		require.Equal(t, http.StatusOK, res.Code, path)
		assert.NotContains(t, res.Body.String(), his, path)
	}
	require.NotEmpty(t, message)
	require.Contains(t, []string{"not_found", "unknown_session"}, p.sendError(t, p.ana, p.sender, map[string]any{"to": his, "body": "hello"}))
	require.Contains(t, []string{"not_found", "unknown_session"}, p.toolError(t, p.ana, "delegate_task", map[string]any{"session_id": p.sender, "to": his, "title": "Task", "body": "x"}))
}
