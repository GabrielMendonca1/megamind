//go:build testing

package megamind_test

import (
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// The addressing matrix (frente 2): every case asserts the exact session an
// item reaches, and that no other session gets it.

func strictAddressing(t *testing.T) {
	t.Setenv("MEGAMIND_STRICT_ADDRESSING", "1")
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_HIDDEN_SESSIONS_OMNI", "1")
	t.Setenv("MEGAMIND_INBOX_OPEN_V2", "1")
}

func matrixInput(minutesAgo int) string {
	return time.Now().Add(-time.Duration(minutesAgo) * time.Minute).UTC().Format(time.RFC3339)
}

func matrixSession(t *testing.T, a *omniTestAPI, token, id, project string, extra map[string]any) {
	t.Helper()
	args := map[string]any{"session_id": id, "label": "s-" + project + "-" + id[len(id)-4:], "project_id": project, "agent_protocol": "v7", "last_input_at": matrixInput(60)}
	for k, v := range extra {
		args[k] = v
	}
	omniHello(t, a, token, args)
}

// matrixInbox returns the ids (or message ids) of the items a session reads.
func matrixInbox(t *testing.T, a *omniTestAPI, token, session string) []string {
	t.Helper()
	out := []string{}
	got := a.tool(t, token, "read", map[string]any{"session_id": session, "cursor": ""})
	defer func() {
		// Acknowledge, so the next read shows only what came after.
		if cursor, _ := got["cursor"].(string); cursor != "" && len(got["items"].([]any)) > 0 {
			a.tool(t, token, "acknowledge", map[string]any{"session_id": session, "cursor": cursor})
		}
	}()
	for _, raw := range got["items"].([]any) {
		item := raw.(map[string]any)
		id, _ := item["id"].(string)
		if ref, ok := item["reply_ref"].(string); ok {
			if _, after, found := strings.Cut(ref, ":"); found {
				id = after
			}
		}
		out = append(out, id)
	}
	return out
}

func matrixStored(t *testing.T, a *omniTestAPI, table, id string) (string, string) {
	t.Helper()
	r, err := a.app.FindRecordById(table, id)
	require.NoError(t, err)
	return r.GetString("to_kind"), r.GetString("to_value")
}

func matrixCommands(t *testing.T, a *omniTestAPI, token string) []map[string]any {
	t.Helper()
	out := []map[string]any{}
	for _, raw := range omniJSON(t, a.request("GET", "/api/omni/device/commands", token, nil), 200)["items"].([]any) {
		out = append(out, raw.(map[string]any))
	}
	return out
}

func matrixUserID(t *testing.T, a *omniTestAPI, email string) string {
	t.Helper()
	u, err := a.app.FindFirstRecordByFilter("users", "email = {:e}", dbx.Params{"e": email})
	require.NoError(t, err)
	return u.Id
}

// T4/T5: the same partner on two machines. A session id reaches exactly that
// session, whatever its project; @person + project reaches the session of
// that project, on whichever machine it is.
func TestAddressingSamePartnerTwoMachines(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	laptop, _ := a.enroll(t)
	desktop, _ := a.enrollLabeled(t, "Second machine")
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	gx, gy, ex := omniUUIDn(501), omniUUIDn(502), omniUUIDn(503)
	matrixSession(t, a, laptop, gx, "x", nil)
	matrixSession(t, a, desktop, gy, "y", map[string]any{"last_input_at": matrixInput(1)})
	matrixSession(t, a, enzo, ex, "x", nil)

	// T4: laptop -> the session id on the second machine.
	sent := a.tool(t, laptop, "send", map[string]any{"session_id": gx, "to": gy, "body": "to the other machine", "request_id": requestIDOne})
	require.Equal(t, []string{sent["id"].(string)}, matrixInbox(t, a, desktop, gy))
	require.Empty(t, matrixInbox(t, a, laptop, gx))

	// T5: Enzo -> @omni-user from project x: the x session, not the y one
	// with the latest input on the other machine.
	dm, _ := a.v8(t, enzo, "send", map[string]any{"session_id": ex, "to": "@omni-user", "body": "about x"})
	require.Equal(t, []string{dm["id"].(string)}, matrixInbox(t, a, laptop, gx))
	require.Empty(t, matrixInbox(t, a, desktop, gy))
}

// T6/T7/T10/T23: two partners, several projects open at once.
func TestAddressingPersonAndProject(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	g := omniUUIDn(510)
	ex1, ex2, ey, ez, hidden := omniUUIDn(511), omniUUIDn(512), omniUUIDn(513), omniUUIDn(514), omniUUIDn(515)
	matrixSession(t, a, gabriel, g, "x", nil)
	matrixSession(t, a, enzo, ex1, "x", map[string]any{"last_input_at": matrixInput(30)})
	matrixSession(t, a, enzo, ex2, "x", map[string]any{"last_input_at": matrixInput(10)})
	matrixSession(t, a, enzo, ey, "y", map[string]any{"last_input_at": matrixInput(1)})
	matrixSession(t, a, enzo, ez, "z", map[string]any{"last_input_at": matrixInput(2), "inbox_pin": true})
	matrixSession(t, a, enzo, hidden, "x", map[string]any{"last_input_at": matrixInput(0), "hidden": true})

	// T7: two sessions in x, none pinned: the latest human input in x.
	// T10: y (latest input overall) and z (pinned) never see it.
	// T23: the personal session in x does not take a partner's message.
	first, _ := a.v8(t, gabriel, "send", map[string]any{"session_id": g, "to": "@enzo", "body": "first"})
	require.Equal(t, []string{first["id"].(string)}, matrixInbox(t, a, enzo, ex2))
	require.Empty(t, matrixInbox(t, a, enzo, ex1))
	require.Empty(t, matrixInbox(t, a, enzo, ey))
	require.Empty(t, matrixInbox(t, a, enzo, ez))
	require.Empty(t, matrixInbox(t, a, enzo, hidden))

	// T6: pinned in x wins over the latest input in x.
	matrixSession(t, a, enzo, ex1, "x", map[string]any{"last_input_at": matrixInput(30), "inbox_pin": true})
	second, _ := a.v8(t, gabriel, "send", map[string]any{"session_id": g, "to": "@enzo", "body": "second"})
	require.Equal(t, []string{second["id"].(string)}, matrixInbox(t, a, enzo, ex1))
	require.Empty(t, matrixInbox(t, a, enzo, ex2))
	require.Empty(t, matrixInbox(t, a, enzo, ez), "a pin in z never takes an item of x")

	// An ask (tracked request) follows the same rule.
	enzoID := matrixUserID(t, a, "enzo@example.com")
	ask := a.tool(t, gabriel, "request_create", map[string]any{"from_session": g, "to": "actor:pb:" + enzoID, "project_id": "y", "title": "In y", "body": "?", "request_id": requestIDTwo})
	require.Equal(t, []string{ask["id"].(string)}, matrixInbox(t, a, enzo, ey))
	require.Empty(t, matrixInbox(t, a, enzo, ez))
}

// T8/T9: no live session of the person in the project: the hub opens one on
// the desktop that maps the project; the opened session gets the item and
// nobody else does. Without such a desktop it waits.
func TestAddressingOpensSessionInProject(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	g, ey, desk, opened := omniUUIDn(520), omniUUIDn(521), omniUUIDn(522), omniUUIDn(523)
	matrixSession(t, a, gabriel, g, "x", nil)
	matrixSession(t, a, enzo, ey, "y", map[string]any{"last_input_at": matrixInput(0)})
	omniHello(t, a, enzo, map[string]any{"session_id": desk, "label": "Enzo desktop", "harness": "desktop", "features": []string{"inbox_open_v2"}, "mapped_projects": []string{"y"}})

	// T9: the only desktop does not map x: nothing opens, nobody gets it.
	held, _ := a.v8(t, gabriel, "send", map[string]any{"session_id": g, "to": "@enzo", "body": "for x"})
	raw := a.tool(t, gabriel, "send", map[string]any{"session_id": g, "to": "@enzo", "body": "for x, legacy", "request_id": omniUUIDn(803)})
	require.Equal(t, "not_mapped", raw["delivery"].(map[string]any)["reason"], "the sender is told why it waits")
	require.Empty(t, matrixCommands(t, a, enzo))
	require.Empty(t, matrixInbox(t, a, enzo, ey))

	// T8: the desktop maps x now: the next item opens a session in x there.
	omniHello(t, a, enzo, map[string]any{"session_id": desk, "label": "Enzo desktop", "harness": "desktop", "features": []string{"inbox_open_v2"}, "mapped_projects": []string{"x", "y"}})
	next, _ := a.v8(t, gabriel, "send", map[string]any{"session_id": g, "to": "@enzo", "body": "for x again"})
	commands := matrixCommands(t, a, enzo)
	require.Len(t, commands, 1)
	args := commands[0]["args"].(map[string]any)
	require.Equal(t, "inbox_open", commands[0]["kind"])
	require.Equal(t, "project:x", args["target"])
	omniHello(t, a, enzo, map[string]any{"session_id": opened, "label": "Opened in x", "harness": "pi", "project_id": "x", "agent_protocol": "v7", "spawn_command": commands[0]["id"], "last_input_at": nil})
	require.ElementsMatch(t, []string{held["id"].(string), raw["id"].(string), next["id"].(string)}, matrixInbox(t, a, enzo, opened))
	require.Empty(t, matrixInbox(t, a, enzo, ey))
}

// T11–T14 and the MCP identities: a reply goes to the thread's origin
// session; once it ended, to the live session of the same person in the same
// project and of the same kind; else the desktop opens one in that project.
func TestAddressingReplyToEndedOrigin(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	origin, heir, other, e := omniUUIDn(530), omniUUIDn(531), omniUUIDn(532), omniUUIDn(533)
	desk, opened := omniUUIDn(534), omniUUIDn(535)
	matrixSession(t, a, gabriel, origin, "x", nil)
	matrixSession(t, a, gabriel, other, "y", map[string]any{"last_input_at": matrixInput(0)})
	matrixSession(t, a, enzo, e, "x", nil)
	ask := func(n int) string {
		root := a.tool(t, gabriel, "send", map[string]any{"session_id": origin, "to": e, "body": "Check it", "request_id": omniUUIDn(600 + n)})
		return root["id"].(string)
	}
	reply := func(root string, n int) string {
		r := a.tool(t, enzo, "send", map[string]any{"session_id": e, "to": origin, "reply_to": root, "body": "Checked", "request_id": omniUUIDn(700 + n)})
		return r["id"].(string)
	}
	r1, r2, r3 := ask(1), ask(2), ask(3)
	a.tool(t, gabriel, "bye", map[string]any{"session_id": origin, "summary": "Done"})

	// T13: ended under an hour ago: held for a resume, at its address.
	omniChatAge(t, a, origin, 30*time.Minute)
	early := reply(r1, 1)
	_, to := matrixStored(t, a, "mm_messages", early)
	require.Equal(t, origin, to)

	// T12: ended for 2h and only a session in y is live: never y. The
	// desktop (mapping x) is asked to open one in x; on hello it gets both.
	omniChatAge(t, a, origin, 2*time.Hour)
	omniHello(t, a, gabriel, map[string]any{"session_id": desk, "label": "Gabriel desktop", "harness": "desktop", "features": []string{"inbox_open_v2"}, "mapped_projects": []string{"x", "y"}})
	late := reply(r2, 2)
	kind, to := matrixStored(t, a, "mm_messages", late)
	require.Equal(t, "session", kind)
	require.Equal(t, origin, to)
	require.Empty(t, matrixInbox(t, a, gabriel, other))
	commands := matrixCommands(t, a, gabriel)
	require.Len(t, commands, 1)
	require.Equal(t, "project:x", commands[0]["args"].(map[string]any)["target"])
	omniHello(t, a, gabriel, map[string]any{"session_id": opened, "label": "Opened in x", "harness": "pi", "project_id": "x", "agent_protocol": "v7", "spawn_command": commands[0]["id"], "last_input_at": nil})
	require.ElementsMatch(t, []string{early, late}, matrixInbox(t, a, gabriel, opened))
	require.Empty(t, matrixInbox(t, a, gabriel, other))

	// T11: an heir in x is live: the reply is stored for it directly.
	matrixSession(t, a, gabriel, heir, "x", map[string]any{"last_input_at": matrixInput(0)})
	direct := reply(r3, 3)
	_, to = matrixStored(t, a, "mm_messages", direct)
	require.Contains(t, []string{heir, opened}, to)
	require.NotEqual(t, other, to)
	// The sender's receipt says where it went.
	explicit := a.tool(t, enzo, "send", map[string]any{"session_id": e, "to": origin, "body": "to the ended id", "request_id": omniUUIDn(802)})
	woke := explicit["woke"].([]any)
	require.Len(t, woke, 1)
	require.Equal(t, false, explicit["held"])
	require.Contains(t, []string{heir, opened}, woke[0].(map[string]any)["session_id"])

	// MCP identities never receive: an address to one goes to the heir.
	mcp := omniUUIDn(536)
	base, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": heir})
	require.NoError(t, err)
	identity := core.NewRecord(base.Collection())
	for _, field := range []string{"owner", "device", "owner_name", "registered_at"} {
		identity.Set(field, base.Get(field))
	}
	identity.Set("session_id", mcp)
	identity.Set("harness", "mcp")
	identity.Set("label", "Personal agent")
	identity.Set("project", "x")
	identity.Set("last_seen", time.Now())
	require.NoError(t, a.app.Save(identity))
	// A thread started by an MCP identity: the reply goes to the owner's
	// session in the project, as if that session did not exist.
	root := a.tool(t, gabriel, "send", map[string]any{"session_id": heir, "to": e, "body": "from the MCP identity", "request_id": omniUUIDn(801)})
	_, err = a.app.DB().NewQuery("UPDATE mm_messages SET from_session = {:m} WHERE id = {:id}").Bind(dbx.Params{"m": mcp, "id": root["id"]}).Execute()
	require.NoError(t, err)
	m := a.tool(t, enzo, "send", map[string]any{"session_id": e, "to": mcp, "reply_to": root["id"], "body": "to the MCP identity", "request_id": omniUUIDn(800)})
	_, to = matrixStored(t, a, "mm_messages", m["id"].(string))
	require.Contains(t, []string{heir, opened}, to)
}

// T14: a personal session's replies stay personal.
func TestAddressingPersonalOriginStaysPersonal(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	origin, public, personal, e := omniUUIDn(540), omniUUIDn(541), omniUUIDn(542), omniUUIDn(543)
	matrixSession(t, a, gabriel, origin, "x", nil)
	matrixSession(t, a, enzo, e, "x", nil)
	root := a.tool(t, gabriel, "send", map[string]any{"session_id": origin, "to": e, "body": "Personal question", "request_id": requestIDOne})
	_, err := a.app.DB().NewQuery("UPDATE mm_agents SET hidden = true WHERE session_id = {:s}").Bind(dbx.Params{"s": origin}).Execute()
	require.NoError(t, err)
	a.tool(t, gabriel, "bye", map[string]any{"session_id": origin, "summary": "Done"})
	omniChatAge(t, a, origin, 2*time.Hour)
	matrixSession(t, a, gabriel, public, "x", map[string]any{"last_input_at": matrixInput(0)})
	matrixSession(t, a, gabriel, personal, "x", map[string]any{"last_input_at": matrixInput(5), "hidden": true})
	reply := a.tool(t, enzo, "send", map[string]any{"session_id": e, "to": origin, "reply_to": root["id"], "body": "Answer", "request_id": requestIDTwo})
	_, to := matrixStored(t, a, "mm_messages", reply["id"].(string))
	require.Equal(t, personal, to)
}

// T15/T16: ambiguous or project-less addresses fail with candidates; never a
// guess. project_id "home" is the explicit way to the person's home.
func TestAddressingAmbiguousAndProjectRequired(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	g, e1, e2, home := omniUUIDn(550), omniUUIDn(551), omniUUIDn(552), omniUUIDn(553)
	matrixSession(t, a, gabriel, g, "unscoped", nil)
	omniHello(t, a, enzo, map[string]any{"session_id": e1, "label": "Twin session", "project_id": "x", "agent_protocol": "v7"})
	omniHello(t, a, enzo, map[string]any{"session_id": e2, "label": "Twin session", "project_id": "y", "agent_protocol": "v7"})
	matrixSession(t, a, enzo, home, "unscoped", nil)

	// T15
	f := a.v8Error(t, gabriel, "send", map[string]any{"session_id": g, "to": "Twin session", "body": "which?"})
	require.Equal(t, "conflict", f["code"])
	require.Len(t, f["candidates"], 2)

	// T16
	f = a.v8Error(t, gabriel, "send", map[string]any{"session_id": g, "to": "@enzo", "body": "no project"})
	require.Contains(t, f["message"], "project_required")
	require.ElementsMatch(t, []any{"x", "y", "home"}, f["candidates"])
	f = a.v8Error(t, gabriel, "delegate", map[string]any{"session_id": g, "to": "@enzo", "title": "Clean old versions", "body": "no project"})
	require.Contains(t, f["message"], "project_required")
	for _, s := range []string{e1, e2, home} {
		require.Empty(t, matrixInbox(t, a, enzo, s))
	}

	// Explicit home: the person's home session, never a project one.
	task, _ := a.v8(t, gabriel, "delegate", map[string]any{"session_id": g, "to": "@enzo", "project_id": "home", "title": "Clean old versions", "body": "on your machine"})
	require.Equal(t, []string{task["id"].(string)}, matrixInbox(t, a, enzo, home))
	require.Empty(t, matrixInbox(t, a, enzo, e1))
	require.Empty(t, matrixInbox(t, a, enzo, e2))
	dm, _ := a.v8(t, gabriel, "send", map[string]any{"session_id": g, "to": "@enzo", "project_id": "x", "body": "explicit x"})
	require.Equal(t, []string{dm["id"].(string)}, matrixInbox(t, a, enzo, e1))
}

// T17–T19: the channel never enters a session's conversation; a mention does,
// in the post's project; a mention without project is a notice in the app.
func TestAddressingChannelAndMentions(t *testing.T) {
	strictAddressing(t)
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	gx, gu, ex, ey, eu := omniUUIDn(560), omniUUIDn(561), omniUUIDn(562), omniUUIDn(563), omniUUIDn(564)
	matrixSession(t, a, gabriel, gx, "x", nil)
	matrixSession(t, a, gabriel, gu, "unscoped", nil)
	matrixSession(t, a, enzo, ex, "x", nil)
	matrixSession(t, a, enzo, ey, "y", map[string]any{"last_input_at": matrixInput(0)})
	matrixSession(t, a, enzo, eu, "unscoped", map[string]any{"last_input_at": matrixInput(0)})
	all := []string{ex, ey, eu}
	empty := func() {
		t.Helper()
		for _, s := range all {
			require.Empty(t, matrixInbox(t, a, enzo, s), s)
		}
	}
	// T17
	a.v8(t, gabriel, "send", map[string]any{"session_id": gx, "to": "#omni", "body": "status for everyone"})
	empty()
	// T19
	a.v8(t, gabriel, "send", map[string]any{"session_id": gu, "to": "#omni", "body": "@enzo look when you can"})
	empty()
	// T18: a mention from a post of project x: Enzo's x session only.
	post, _ := a.v8(t, gabriel, "send", map[string]any{"session_id": gx, "to": "#omni", "body": "@enzo the x build is red"})
	require.Equal(t, []string{post["id"].(string)}, matrixInbox(t, a, enzo, ex))
	require.Empty(t, matrixInbox(t, a, enzo, ey))
	require.Empty(t, matrixInbox(t, a, enzo, eu))
}

// T20: the Duet keeps its answers; what it reads through the broker is read;
// what it never reads expires in a day and does not count as unread.
func TestAddressingDuetReadsCountAndExpire(t *testing.T) {
	strictAddressing(t)
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close read speak attach"))
	broker, worker := omniUUIDn(570), omniUUIDn(571)
	omniHello(t, a, duet, map[string]any{"session_id": broker, "label": "Megamind broker", "harness": "desktop", "idle": true})
	matrixSession(t, a, pi, worker, "x", nil)
	unread := func() float64 {
		status, _ := a.v8(t, pi, "status", map[string]any{"session_id": worker})
		return status["inbox"].(map[string]any)["unread"].(float64)
	}
	sent := a.tool(t, pi, "send", map[string]any{"session_id": worker, "to": broker, "body": "Result for the Duet", "request_id": requestIDOne})
	stored, err := a.app.FindRecordById("mm_messages", sent["id"].(string))
	require.NoError(t, err)
	require.Equal(t, broker, stored.GetString("to_value"), "the Duet keeps its address")
	require.WithinDuration(t, time.Now().Add(24*time.Hour), stored.GetDateTime("expires_at").Time(), time.Minute)
	require.Equal(t, float64(1), unread())
	// The broker reads the conversation with the session it asked.
	got := a.tool(t, duet, "read", map[string]any{"session_id": broker, "with": worker})
	require.Len(t, got["items"], 1)
	require.Equal(t, float64(0), unread(), "read by the Duet through the broker is read")
}

// T22: an item enters one session once. While its offer is held, another
// session of the person (even with newer input) does not get it, and after
// the acknowledgement nobody gets it again.
func TestAddressingNoDuplicateAcrossOwnerSessions(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	g, first, second := omniUUIDn(580), omniUUIDn(581), omniUUIDn(582)
	matrixSession(t, a, gabriel, g, "x", nil)
	matrixSession(t, a, enzo, first, "x", map[string]any{"last_input_at": matrixInput(5)})
	matrixSession(t, a, enzo, second, "x", map[string]any{"last_input_at": matrixInput(30)})
	dm, _ := a.v8(t, gabriel, "send", map[string]any{"session_id": g, "to": "@enzo", "body": "once"})
	id := dm["id"].(string)
	// first reads it without acknowledging yet.
	held := a.tool(t, enzo, "read", map[string]any{"session_id": first, "cursor": ""})
	require.Len(t, held["items"], 1)
	// second becomes the latest input: the held offer does not move.
	matrixSession(t, a, enzo, second, "x", map[string]any{"last_input_at": matrixInput(0)})
	require.Empty(t, matrixInbox(t, a, enzo, second))
	a.tool(t, enzo, "acknowledge", map[string]any{"session_id": first, "cursor": held["cursor"]})
	require.Empty(t, matrixInbox(t, a, enzo, first))
	require.Empty(t, matrixInbox(t, a, enzo, second))
	_ = id
}
