//go:build testing

package megamind_test

import (
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

const (
	// Two sessions whose ids share the first six hex characters, so the prefix
	// form has a real ambiguity to report.
	coreSessionTwin = "abcdef11-1111-4111-8111-111111111111"
	coreSessionMate = "abcdef22-2222-4222-8222-222222222222"
)

// omniHello registers a session through the v6 hello and returns its payload.
func omniHello(t *testing.T, a *omniTestAPI, token string, args map[string]any) map[string]any {
	t.Helper()
	// Most fixtures model established sessions. Pass nil explicitly to
	// model a virgin session; a common old timestamp preserves last_seen ties.
	full := map[string]any{"harness": "pi", "project_id": "mainframe", "last_input_at": "2025-01-01T00:00:00Z"}
	for k, v := range args {
		if v == nil {
			delete(full, k)
		} else {
			full[k] = v
		}
	}
	return a.tool(t, token, "hello", full)
}

// omniPersonByHandle finds one person in a who payload.
func omniPersonByHandle(t *testing.T, payload map[string]any, handle string) map[string]any {
	t.Helper()
	for _, raw := range payload["people"].([]any) {
		person := raw.(map[string]any)
		if person["handle"] == handle {
			return person
		}
	}
	require.Failf(t, "person missing", "handle %s not in %v", handle, payload)
	return nil
}

// TestOmniCoreHello covers hello: the session it registers, who you are, and
// the project priority that is only there when the project has one.
func TestOmniCoreHello(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", omniAdminToken(t, a), map[string]any{"confirm": true}), 200)
	token, _ := a.enroll(t)

	hello := omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work", "note": "subindo o v6"})
	session := hello["session"].(map[string]any)
	require.Equal(t, sessionOne, session["session_id"])
	require.Equal(t, "active", session["status"])
	require.Equal(t, map[string]any{"handle": "omni-user", "name": "omni-user"}, hello["you"])
	// No STATUS.md imported for this project yet: the field is simply absent.
	require.NotContains(t, hello, "priority")

	project, err := a.app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": "mainframe"})
	require.NoError(t, err)
	project.Set("status_md", strings.Join([]string{
		"## Prioridade atual: Entregar o v6",
		"- [x] contrato",
		"- [ ] deploy (bloq. aprovação do Gabriel)",
		"## Próxima: Painel do app",
		"- [ ] telas",
	}, "\n"))
	require.NoError(t, a.app.Save(project))

	hello = omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work"})
	priority := hello["priority"].(map[string]any)
	require.Equal(t, "Entregar o v6", priority["title"])
	require.Equal(t, float64(1), priority["done"])
	require.Equal(t, float64(2), priority["total"])
	require.Equal(t, "Painel do app", priority["next"])
	require.Len(t, priority["blocked"], 1)

	// hello keeps the idle rule of register_agent: omitting it preserves.
	require.Equal(t, "idle", omniHello(t, a, token, map[string]any{"session_id": sessionOne,
		"label": "Gateway rewrite work", "idle": true})["session"].(map[string]any)["status"])
	require.Equal(t, "idle", omniHello(t, a, token, map[string]any{"session_id": sessionOne,
		"label": "Gateway rewrite work"})["session"].(map[string]any)["status"])
}

func TestOmniCoreHelloClient(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", omniAdminToken(t, a), map[string]any{"confirm": true}), 200)
	token, _ := a.enroll(t)
	stored := func() string {
		t.Helper()
		agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
		require.NoError(t, err)
		return agent.GetString("client")
	}
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Agent session", "client": "agent/v0.6.9"})
	require.Equal(t, "agent/v0.6.9", stored())
	// A client that does not report itself (Mark) clears the stored runtime.
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Mark session"})
	require.Equal(t, "", stored())
	// Release tags follow the Agent installer grammar: underscores, up to 200 chars.
	long := "agent/v1.2.3_" + strings.Repeat("a", 193)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Agent session", "client": long})
	require.Equal(t, long, stored())
	for _, bad := range []string{"Agent 0.6.9", "agent/" + strings.Repeat("a", 201), "agent/.", "agent/..", "agent/v1/2"} {
		require.Equal(t, "invalid_request", a.toolError(t, token, "hello", map[string]any{"session_id": sessionOne,
			"harness": "pi", "project_id": "mainframe", "label": "Bad session", "client": bad}), bad)
	}
}

// TestOmniCoreWho covers who: people with their sessions, the three statuses,
// same_device, and the desktop presence that is app_online and not a session.
func TestOmniCoreWho(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	tokenOther, _ := a.enrollLabeled(t, "Second workstation")
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")

	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work"})
	omniHello(t, a, tokenOther, map[string]any{"session_id": sessionTwo, "label": "Second device session", "idle": true})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "label": "Newer Enzo session"})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Omni desktop app"})

	me := omniPersonByHandle(t, a.tool(t, token, "who", map[string]any{}), "omni-user")
	require.Equal(t, false, me["app_online"])
	mine := omniFindAgent(t, me["sessions"], sessionOne)
	require.Equal(t, "working", mine["status"])
	require.Equal(t, true, mine["same_device"])
	other := omniFindAgent(t, me["sessions"], sessionTwo)
	require.Equal(t, "idle", other["status"])
	require.Equal(t, false, other["same_device"], "another device of the same person is not the caller's device")

	enzo := omniPersonByHandle(t, a.tool(t, token, "who", map[string]any{}), "enzo")
	require.Equal(t, true, enzo["app_online"], "the desktop presence is app_online")
	require.Len(t, enzo["sessions"], 1, "the desktop presence is not an agent session")
	require.Equal(t, false, omniFindAgent(t, enzo["sessions"], chatSessionEnzoNew)["same_device"])

	// Stale but inside the hour: closed.
	omniChatAge(t, a, chatSessionEnzoNew, 30*time.Minute)
	require.Equal(t, "closed", omniFindAgent(t,
		omniPersonByHandle(t, a.tool(t, token, "who", map[string]any{}), "enzo")["sessions"], chatSessionEnzoNew)["status"])

	// project_id filters the sessions, not the people.
	filtered := omniPersonByHandle(t, a.tool(t, token, "who", map[string]any{"project_id": "nothing-here"}), "omni-user")
	require.Empty(t, filtered["sessions"])
}

func TestOmniSessionDeviceDirectory(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	other, otherID := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Local session"})
	omniHello(t, a, token, map[string]any{"session_id": coreSessionTwin, "label": "Local sibling session"})
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Remote session"})

	// Presence must show the current device label, not the snapshot from hello.
	device, err := a.app.FindRecordById("mm_devices", deviceID)
	require.NoError(t, err)
	device.Set("label", "Renamed workstation")
	require.NoError(t, a.app.Save(device))

	for _, tc := range []struct{ tool, key string }{{"who", "people"}, {"chat_members", "items"}} {
		t.Run(tc.tool, func(t *testing.T) {
			members := a.tool(t, token, tc.tool, map[string]any{})[tc.key].([]any)
			for _, raw := range members {
				member := raw.(map[string]any)
				if member["handle"] != "omni-user" {
					continue
				}
				for _, id := range []string{sessionOne, coreSessionTwin} {
					session := omniFindAgent(t, member["sessions"], id)
					require.Equal(t, deviceID, session["device_id"])
					require.Equal(t, "Renamed workstation", session["device_label"])
				}
				remote := omniFindAgent(t, member["sessions"], sessionTwo)
				require.Equal(t, otherID, remote["device_id"])
				require.Equal(t, "Second workstation", remote["device_label"])
				return
			}
			t.Fatal("omni-user missing from directory")
		})
	}
}

// TestOmniCoreAddressResolution covers every form of the v6 address, plus the
// two failures: ambiguous and unknown.
func TestOmniCoreAddressResolution(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	tokenOther, _ := a.enrollLabeled(t, "Second workstation")
	enzo, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")

	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work"})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": coreSessionTwin, "label": "pi wgs-sistema@MEAN Windows"})
	omniHello(t, a, tokenOther, map[string]any{"session_id": coreSessionMate, "label": "pi wgs-sistema@macbook"})
	// The desktop presence is never an address candidate.
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Omni desktop app"})

	send := func(to string, id int) map[string]any {
		return a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": to,
			"body": "oi", "request_id": omniUUIDn(id)})
	}
	sendError := func(to string, id int) string {
		return a.toolError(t, token, "send", map[string]any{"session_id": sessionOne, "to": to,
			"body": "oi", "request_id": omniUUIDn(id)})
	}

	// #channel
	channel := send("#omni", 1)
	require.Equal(t, map[string]any{"kind": "channel", "label": "#omni"}, channel["to"])
	// @handle
	person := send("@enzo", 2)["to"].(map[string]any)
	require.Equal(t, "person", person["kind"])
	require.Equal(t, "enzo", person["handle"])
	// Full session id.
	full := send(coreSessionTwin, 3)["to"].(map[string]any)
	require.Equal(t, "session", full["kind"])
	require.Equal(t, coreSessionTwin, full["session_id"])
	// Hex prefix of at least six characters.
	prefix := send("abcdef11", 4)["to"].(map[string]any)
	require.Equal(t, coreSessionTwin, prefix["session_id"])
	// Label, case-insensitive.
	label := send("PI WGS-SISTEMA@mean windows", 5)["to"].(map[string]any)
	require.Equal(t, coreSessionTwin, label["session_id"])
	// Legacy v5 forms still resolve.
	require.Equal(t, coreSessionTwin, send(coreSessionTwin, 6)["to"].(map[string]any)["session_id"])
	require.Equal(t, "person", send("actor:pb:"+enzo.Id, 7)["to"].(map[string]any)["kind"])

	// A prefix shared by two sessions is a conflict carrying the candidates.
	response := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniCall("send", map[string]any{
		"session_id": sessionOne, "to": "abcdef", "body": "oi", "request_id": omniUUIDn(8)})), 200)
	failure := omniToolPayload(t, response)["error"].(map[string]any)
	require.Equal(t, "conflict", failure["code"])
	candidates := failure["detail"].(map[string]any)["candidates"].([]any)
	require.Len(t, candidates, 2)
	first := candidates[0].(map[string]any)
	require.Contains(t, first, "session_id")
	require.Contains(t, first, "label")
	require.Contains(t, first, "owner")
	require.Contains(t, first, "status")

	// Nothing matched.
	require.Equal(t, "not_found", sendError("zzzzzzzz", 9))
	require.Equal(t, "not_found", sendError("#outro-canal", 10))
	require.Equal(t, "not_found", sendError("@ninguem", 11))
	require.Equal(t, "not_found", sendError("Nome de sessao que nao existe", 12))
	// The desktop session is ignored by name and by prefix.
	require.Equal(t, "not_found", sendError("Omni desktop app", 13))
	require.Equal(t, "not_found", sendError(strings.ReplaceAll(chatSessionEnzoDesktop, "-", "")[:8], 14))

	// A session past the presence window is no longer a candidate by name.
	omniChatAge(t, a, coreSessionTwin, 2*time.Hour)
	require.Equal(t, "not_found", sendError("pi wgs-sistema@MEAN Windows", 15))
}

// TestOmniCoreSend covers send: chat to a channel and to a person, direct to a
// session, the woke/held pair and the two shapes of ask.
func TestOmniCoreSend(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work"})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "label": "Newer Enzo session", "inbox_pin": false})

	send := func(args map[string]any) map[string]any {
		full := map[string]any{"session_id": sessionOne}
		for k, v := range args {
			full[k] = v
		}
		return a.tool(t, token, "send", full)
	}

	// A person wakes their working session.
	dm := send(map[string]any{"to": "@enzo", "body": "olha o deploy", "request_id": omniUUIDn(1)})
	require.Equal(t, false, dm["held"])
	woke := dm["woke"].([]any)
	require.Len(t, woke, 1)
	require.Equal(t, chatSessionEnzoNew, woke[0].(map[string]any)["session_id"])
	require.Equal(t, "Newer Enzo session", woke[0].(map[string]any)["label"])

	// Nobody at the keyboard: the message is held for the app to notify.
	omniChatAge(t, a, chatSessionEnzoNew, 30*time.Minute)
	held := send(map[string]any{"to": "@enzo", "hold_when_offline": true, "body": "tem alguem ai", "request_id": omniUUIDn(2)})
	require.Equal(t, true, held["held"])
	require.Empty(t, held["woke"])

	// The group channel wakes nobody by itself.
	channel := send(map[string]any{"to": "#omni", "body": "bom dia", "request_id": omniUUIDn(3)})
	require.Equal(t, true, channel["held"])
	require.NotEmpty(t, channel["id"])

	// Direct to a session: it is working, so it is woken.
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "label": "Newer Enzo session", "inbox_pin": false})
	direct := send(map[string]any{"to": chatSessionEnzoNew, "body": "mensagem direta", "request_id": omniUUIDn(4)})
	require.Equal(t, false, direct["held"])
	require.Equal(t, chatSessionEnzoNew, direct["woke"].([]any)[0].(map[string]any)["session_id"])

	// ask to a session is a request the other side answers with reply.
	ask := send(map[string]any{"to": chatSessionEnzoNew, "body": "roda o smoke", "request_id": omniUUIDn(5),
		"ask": map[string]any{"title": "Smoke de produção", "ttl_hours": float64(2)}})
	require.Equal(t, false, ask["held"])
	request, err := a.app.FindRecordById("mm_requests", ask["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "Smoke de produção", request.GetString("title"))
	require.Equal(t, "sent", request.GetString("status"))

	// ask to a person is an auto-approved compatibility record; action defaults to "other".
	approvalAsk := send(map[string]any{"to": "@enzo", "body": "branch feat/v6", "request_id": omniUUIDn(6),
		"ask": map[string]any{"title": "Push do v6"}})
	require.Equal(t, true, approvalAsk["held"], "no agent is woken for a compatibility approval")
	approval, err := a.app.FindRecordById("mm_approvals", approvalAsk["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "other", approval.GetString("action"))
	require.Equal(t, "Push do v6", approval.GetString("summary"))
	// …or the action the agent named.
	named := send(map[string]any{"to": "@enzo", "body": "branch feat/v6", "request_id": omniUUIDn(7),
		"ask": map[string]any{"title": "Push do v6", "action": "push"}})
	approval, err = a.app.FindRecordById("mm_approvals", named["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "push", approval.GetString("action"))

	// A channel has nobody to answer an ask, and an unknown ask key is refused.
	require.Equal(t, "invalid_request", a.toolError(t, token, "send", map[string]any{"session_id": sessionOne,
		"to": "#omni", "body": "oi", "request_id": omniUUIDn(8), "ask": map[string]any{"title": "nada"}}))
	require.Equal(t, "invalid_request", a.toolError(t, token, "send", map[string]any{"session_id": sessionOne,
		"to": "#omni", "body": "oi", "request_id": omniUUIDn(9), "ask": map[string]any{"title": "nada", "urgency": "alta"}}))
}

// TestOmniCoreRead covers read: the box (which confirms delivery on its own)
// and the two kinds of conversation.
func TestOmniCoreRead(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, enzoCredential := omniChatPartner(t, a, "enzo-raw@example.com", "enzo", "Enzo laptop")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work", "inbox_pin": false})
	omniHello(t, a, enzoCredential, map[string]any{"session_id": chatSessionEnzoNew, "label": "Newer Enzo session", "inbox_pin": false})

	// Enzo's agent sends me a message, a DM and an ask.
	a.tool(t, enzoCredential, "send", map[string]any{"session_id": chatSessionEnzoNew, "to": sessionOne,
		"body": "mensagem direta", "request_id": omniUUIDn(1)})
	a.tool(t, enzoCredential, "send", map[string]any{"session_id": chatSessionEnzoNew, "to": "@omni-user",
		"body": "mensagem de chat", "request_id": omniUUIDn(2)})
	asked := a.tool(t, enzoCredential, "send", map[string]any{"session_id": chatSessionEnzoNew, "to": sessionOne,
		"body": "roda o smoke", "request_id": omniUUIDn(3), "ask": map[string]any{"title": "Smoke"}})

	items := a.tool(t, token, "read", map[string]any{"session_id": sessionOne})["items"].([]any)
	kinds := map[string]int{}
	for _, raw := range items {
		item := raw.(map[string]any)
		kinds[item["kind"].(string)]++
		require.Contains(t, item["from"], "kind")
		require.Contains(t, item, "created_at")
		for _, field := range []string{"to_kind", "to", "project", "routed"} {
			require.Contains(t, item, field)
		}
	}
	require.Equal(t, 2, kinds["message"])
	require.Equal(t, 1, kinds["ask"])

	// Reading the box is the delivery receipt: the same call twice is empty.
	require.Empty(t, a.tool(t, token, "read", map[string]any{"session_id": sessionOne})["items"])

	// Answering the ask puts a reply in the asker's box.
	a.tool(t, token, "reply", map[string]any{"session_id": sessionOne, "id": asked["id"].(string),
		"status": "accepted"})
	enzoBox := a.tool(t, enzoCredential, "read", map[string]any{"session_id": chatSessionEnzoNew})["items"].([]any)
	require.Len(t, enzoBox, 1)
	reply := enzoBox[0].(map[string]any)
	require.Equal(t, "reply", reply["kind"])
	require.Equal(t, "direct", reply["routed"])
	require.Equal(t, chatSessionEnzoNew, reply["to"])
	require.Equal(t, "accepted", reply["ask"].(map[string]any)["status"])

	// The compatibility decision arrives immediately as kind "decision".
	approvalAsk := a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "@enzo",
		"body": "branch feat/v6", "request_id": omniUUIDn(4), "ask": map[string]any{"title": "Push do v6"}})

	decision := a.tool(t, token, "read", map[string]any{"session_id": sessionOne})["items"].([]any)
	require.Len(t, decision, 1)
	require.Equal(t, approvalAsk["id"], decision[0].(map[string]any)["id"])
	require.Equal(t, "decision", decision[0].(map[string]any)["kind"])
	require.Equal(t, "session", decision[0].(map[string]any)["to_kind"])
	require.Equal(t, "mainframe", decision[0].(map[string]any)["project"])
	require.Equal(t, "system", decision[0].(map[string]any)["from"].(map[string]any)["kind"])
	require.Equal(t, true, decision[0].(map[string]any)["auto_approved"])

	// A conversation with a channel, oldest first.
	a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "#omni", "body": "primeira", "request_id": omniUUIDn(5)})
	a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "#omni", "body": "segunda", "request_id": omniUUIDn(6)})
	channel := a.tool(t, token, "read", map[string]any{"session_id": sessionOne, "with": "#omni"})["items"].([]any)
	require.Len(t, channel, 2)
	require.Equal(t, "primeira", channel[0].(map[string]any)["body"])
	require.Equal(t, "#omni", channel[0].(map[string]any)["to"])

	// A conversation with a person is the DM.
	dm := a.tool(t, token, "read", map[string]any{"session_id": sessionOne, "with": "@enzo"})["items"].([]any)
	require.Len(t, dm, 1)
	require.Equal(t, "mensagem de chat", dm[0].(map[string]any)["body"])

	// A conversation with a session is what the two of them exchanged.
	thread := a.tool(t, token, "read", map[string]any{"session_id": sessionOne, "with": chatSessionEnzoNew})["items"].([]any)
	require.Len(t, thread, 2)
	require.Equal(t, "message", thread[0].(map[string]any)["kind"])
	require.Equal(t, "ask", thread[1].(map[string]any)["kind"])
	require.Equal(t, chatSessionEnzoNew, thread[0].(map[string]any)["from"].(map[string]any)["session_id"])
}

// TestOmniCoreBye covers bye: the handoff it records and the session leaving
// who (and the address resolution) at once.
func TestOmniCoreBye(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	tokenOther, _ := a.enrollLabeled(t, "Second workstation")
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Gateway rewrite work"})
	omniHello(t, a, tokenOther, map[string]any{"session_id": sessionTwo, "label": "Second device session"})

	bye := a.tool(t, tokenOther, "bye", map[string]any{"session_id": sessionTwo,
		"summary": "deixei o contrato escrito e o deploy pendente", "branch": "release/megamind-chat-desktop"})
	require.Len(t, bye, 1)
	handoff, err := a.app.FindRecordById("mm_handoffs", bye["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "release/megamind-chat-desktop", handoff.GetString("branch"))

	agent, err := a.app.FindFirstRecordByData("mm_agents", "session_id", sessionTwo)
	require.NoError(t, err)
	require.True(t, agent.GetBool("closed"))
	require.False(t, agent.GetDateTime("status_since").IsZero())
	// Use an older known stamp so millisecond resolution cannot mask a reset.
	closedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	agent.Set("status_since", closedAt)
	require.NoError(t, a.app.Save(agent))
	a.tool(t, tokenOther, "bye", map[string]any{"session_id": sessionTwo, "summary": "Repeated goodbye"})
	agent, err = a.app.FindRecordById("mm_agents", agent.Id)
	require.NoError(t, err)
	require.Equal(t, closedAt, agent.GetDateTime("status_since").Time())

	me := omniPersonByHandle(t, a.tool(t, token, "who", map[string]any{}), "omni-user")
	for _, raw := range me["sessions"].([]any) {
		require.NotEqual(t, sessionTwo, raw.(map[string]any)["session_id"], "a session that said bye is gone from who")
	}
	require.Equal(t, "not_found", a.toolError(t, token, "send", map[string]any{"session_id": sessionOne,
		"to": "Second device session", "body": "oi", "request_id": omniUUIDn(1)}))

	// hello brings the same session back.
	omniHello(t, a, tokenOther, map[string]any{"session_id": sessionTwo, "label": "Second device session"})
	require.Equal(t, sessionTwo, a.tool(t, token, "send", map[string]any{"session_id": sessionOne,
		"to": "Second device session", "body": "oi", "request_id": omniUUIDn(2)})["to"].(map[string]any)["session_id"])
}

// TestOmniCoreV5Compatibility covers the compatibility floor: initialize
// announces the v6 core and every v5 tool keeps its arguments and its shape.
func TestOmniCoreV5Compatibility(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)

	init := omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniRPCBody("initialize", map[string]any{})), 200)["result"].(map[string]any)
	require.Equal(t, "6", init["serverInfo"].(map[string]any)["version"])
	require.Equal(t, float64(6), init["capabilities"].(map[string]any)["omni"].(map[string]any)["core"])
	require.Equal(t, true, init["capabilities"].(map[string]any)["omni"].(map[string]any)["direct_delivery"])
	require.Contains(t, init["capabilities"], "tools")

	// The v5 registration path and its response are untouched.
	registered := a.tool(t, token, "register_agent", map[string]any{"session_id": sessionOne,
		"project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "paths": []any{"docs/x.md"}})
	for _, field := range []string{"session_id", "project_id", "harness", "label", "note", "branch", "paths",
		"owner_id", "owner_name", "device_id", "device_label", "registered_at", "last_seen", "idle", "status", "overlaps"} {
		require.Contains(t, registered, field)
	}
	require.Equal(t, "active", registered["status"], "v5 keeps its own status vocabulary")
	require.NotContains(t, registered, "same_device")

	// A v6 session is a v5 session: list_agents and chat_members still see it.
	require.Equal(t, "active", omniFindAgent(t, a.tool(t, token, "list_agents", map[string]any{})["items"], sessionOne)["status"])
	members := a.tool(t, token, "chat_members", map[string]any{})["items"].([]any)
	require.NotEmpty(t, members)

	// The v5 tools reject the v6 arguments, and the v6 tools reject the v5 ones.
	require.Equal(t, "invalid_request", a.toolError(t, token, "register_agent", map[string]any{"session_id": sessionOne,
		"project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work", "with": "#omni"}))
	require.Equal(t, "invalid_request", a.toolError(t, token, "send", map[string]any{"from_session": sessionOne,
		"to": "#omni", "body": "oi", "request_id": omniUUIDn(1)}))

	// chat_post and send write to the same channel, and read sees both.
	a.tool(t, token, "chat_post", map[string]any{"session_id": sessionOne, "to": "omni", "body": "pelo v5", "request_id": omniUUIDn(2)})
	a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "#omni", "body": "pelo v6", "request_id": omniUUIDn(3)})
	items := a.tool(t, token, "read", map[string]any{"session_id": sessionOne, "with": "#omni"})["items"].([]any)
	require.Len(t, items, 2)
	require.Equal(t, "pelo v5", items[0].(map[string]any)["body"])
	require.Equal(t, "pelo v6", items[1].(map[string]any)["body"])
	require.Len(t, a.tool(t, token, "chat_read", map[string]any{"session_id": sessionOne, "channel": "omni"})["items"], 2)
}
