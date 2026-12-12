//go:build testing

package megamind_test

import (
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniLegacyAddressProjectIsolation(t *testing.T) {
	for _, kind := range []string{"device", "actor"} {
		for _, asking := range []bool{false, true} {
			name := kind + "/message"
			if asking {
				name = kind + "/request"
			}
			t.Run(name, func(t *testing.T) {
				a := newOmniTestAPI(t)
				token, _ := a.enroll(t)
				leoUser, _, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
				register := func(auth, session, project string) {
					a.tool(t, auth, "register_agent", map[string]any{"session_id": session, "project_id": project, "harness": "pi", "label": "Isolation session", "last_input_at": "2025-01-01T00:00:00Z"})
				}
				register(token, sessionOne, "x")
				register(leo, chatSessionEnzoOld, "x")
				register(leo, chatSessionEnzoNew, "xyz")
				omniChatAge(t, a, chatSessionEnzoOld, time.Minute)
				agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": chatSessionEnzoOld})
				require.NoError(t, err)
				to := "device:" + agent.GetString("device")
				if kind == "actor" {
					to = "actor:pb:" + leoUser.Id
				}
				tool, table, idKey := "send_message", "mm_messages", "message_id"
				if asking {
					tool, table, idKey = "request_create", "mm_requests", "id"
				}
				send := func(n int) string {
					args := map[string]any{"from_session": sessionOne, "to": to, "body": "private project x", "request_id": omniUUIDn(n)}
					if asking {
						args["title"] = "Review x"
					}
					return a.tool(t, token, tool, args)[idKey].(string)
				}
				inbox := func(session string) []any {
					return a.tool(t, leo, "inbox", map[string]any{"session_id": session})["items"].([]any)
				}
				ack := func(session, id string) map[string]any {
					return a.tool(t, leo, "acknowledge", map[string]any{"session_id": session, "ids": []any{id}})
				}
				id := send(800)
				if kind == "actor" {
					// An item about project x goes to Leo's session in x, not to
					// his session in xyz, even though that one is newer.
					require.Empty(t, inbox(chatSessionEnzoNew))
					require.Len(t, inbox(chatSessionEnzoOld), 1)
					require.Equal(t, []any{id}, ack(chatSessionEnzoOld, id)["acknowledged"])
					require.Empty(t, inbox(chatSessionEnzoOld))
					if asking {
						accepted := a.tool(t, leo, "request_update", map[string]any{"session_id": chatSessionEnzoOld, "id": id, "status": "accepted"})
						require.Equal(t, "accepted", accepted["status"])
					}
					return
				}
				require.Empty(t, inbox(chatSessionEnzoNew))
				require.Equal(t, []any{id}, ack(chatSessionEnzoNew, id)["unknown"])
				row, err := a.app.FindRecordById(table, id)
				require.NoError(t, err)
				require.True(t, row.GetDateTime("delivered_at").IsZero())
				require.True(t, row.GetDateTime("acked_at").IsZero())
				require.Len(t, inbox(chatSessionEnzoOld), 1)
				require.Equal(t, []any{id}, ack(chatSessionEnzoOld, id)["acknowledged"])
				if asking {
					require.Empty(t, a.tool(t, leo, "requests_list", map[string]any{"session_id": chatSessionEnzoNew, "box": "inbox"})["items"])
					require.Equal(t, "forbidden", a.toolError(t, leo, "request_update", map[string]any{"session_id": chatSessionEnzoNew, "id": id, "status": "accepted"}))
					a.tool(t, leo, "request_update", map[string]any{"session_id": chatSessionEnzoOld, "id": id, "status": "accepted"})
					register(token, sessionOne, "xyz")
					replies := a.tool(t, token, "inbox", map[string]any{"session_id": sessionOne})["items"].([]any)
					require.Len(t, replies, 1)
					require.Equal(t, "request_update", replies[0].(map[string]any)["kind"])
					a.tool(t, token, "acknowledge", map[string]any{"session_id": sessionOne, "ids": []any{id}})
					register(token, sessionOne, "x")
				}
				a.tool(t, leo, "bye", map[string]any{"session_id": chatSessionEnzoOld, "summary": "done"})
				pending := send(801)
				require.Empty(t, inbox(chatSessionEnzoNew))
				require.Equal(t, []any{pending}, ack(chatSessionEnzoNew, pending)["unknown"])
				row, err = a.app.FindRecordById(table, pending)
				require.NoError(t, err)
				require.True(t, row.GetDateTime("delivered_at").IsZero())
				require.True(t, row.GetDateTime("acked_at").IsZero())
				row.Set("project", "")
				require.NoError(t, a.app.Save(row))
				require.Len(t, inbox(chatSessionEnzoNew), 1)
				require.Equal(t, []any{pending}, ack(chatSessionEnzoNew, pending)["acknowledged"])
			})
		}
	}
}

func TestOmniCoreLegacyWakeProjectIsolation(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	leoUser, _, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
	for _, s := range []struct{ auth, session, project string }{
		{token, sessionOne, "x"}, {leo, chatSessionEnzoOld, "x"}, {leo, chatSessionEnzoNew, "xyz"},
	} {
		a.tool(t, s.auth, "register_agent", map[string]any{"session_id": s.session, "project_id": s.project, "harness": "pi", "label": "Isolation session", "last_input_at": "2026-01-01T00:00:00Z"})
	}
	a.tool(t, leo, "register_agent", map[string]any{"session_id": chatSessionEnzoNew, "project_id": "xyz", "harness": "pi", "label": "Isolation session", "last_input_at": "2026-01-02T00:00:00Z"})
	omniChatAge(t, a, chatSessionEnzoOld, time.Minute)
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": chatSessionEnzoOld})
	require.NoError(t, err)
	n := 900
	send := func(asking bool) map[string]any {
		n++
		args := map[string]any{"session_id": sessionOne, "to": "device:" + agent.GetString("device"), "body": "project x", "request_id": omniUUIDn(n)}
		if asking {
			args["ask"] = map[string]any{"title": "Review x"}
		}
		return a.tool(t, token, "send", args)
	}
	for _, asking := range []bool{false, true} {
		sent := send(asking)
		require.Equal(t, false, sent["held"])
		require.Len(t, sent["woke"], 1)
		require.Equal(t, chatSessionEnzoOld, sent["woke"].([]any)[0].(map[string]any)["session_id"])
	}
	sendActor := func() map[string]any {
		n++
		return a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "actor:pb:" + leoUser.Id, "body": "project x", "request_id": omniUUIDn(n)})
	}
	actor := sendActor()
	require.Equal(t, false, actor["held"])
	require.Equal(t, chatSessionEnzoNew, actor["woke"].([]any)[0].(map[string]any)["session_id"])
	items := a.tool(t, leo, "inbox", map[string]any{"session_id": chatSessionEnzoOld})["items"].([]any)
	require.Len(t, items, 2, "the project-matching session only sees device items")
	for _, raw := range items {
		id := raw.(map[string]any)["id"]
		acked := a.tool(t, leo, "acknowledge", map[string]any{"session_id": chatSessionEnzoNew, "ids": []any{id}})
		require.Equal(t, []any{id}, acked["unknown"])
	}
	winner := a.tool(t, leo, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"].([]any)
	require.Len(t, winner, 1)
	id := winner[0].(map[string]any)["id"]
	require.Equal(t, []any{id}, a.tool(t, leo, "acknowledge", map[string]any{"session_id": chatSessionEnzoOld, "ids": []any{id}})["unknown"])
	require.Equal(t, []any{id}, a.tool(t, leo, "acknowledge", map[string]any{"session_id": chatSessionEnzoNew, "ids": []any{id}})["acknowledged"])
	a.tool(t, leo, "bye", map[string]any{"session_id": chatSessionEnzoOld, "summary": "done"})
	for _, asking := range []bool{false, true} {
		sent := send(asking)
		require.Equal(t, true, sent["held"])
		require.Empty(t, sent["woke"])
	}
	actor = sendActor()
	require.Equal(t, false, actor["held"])
	require.Len(t, actor["woke"], 1)
	require.Len(t, a.tool(t, leo, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"], 1)
}

func TestOmniChatDMRejectsOutsiderWakes(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
	_, _, outsider := omniChatPartner(t, a, "outside@example.com", "outsider", "Outside laptop")
	for _, s := range []struct{ auth, session string }{
		{token, sessionOne}, {leo, chatSessionEnzoOld}, {outsider, chatSessionEnzoNew},
	} {
		a.tool(t, s.auth, "register_agent", map[string]any{"session_id": s.session, "project_id": "x", "harness": "pi", "label": "Isolation session", "last_input_at": "2025-01-01T00:00:00Z"})
	}
	posted := a.tool(t, token, "chat_post", map[string]any{"session_id": sessionOne, "to": "leo", "body": "private @outsider-pi", "request_id": omniUUIDn(950)})
	require.Len(t, posted["woken"], 1)
	require.Equal(t, chatSessionEnzoOld, posted["woken"].([]any)[0].(map[string]any)["session_id"])
	require.Empty(t, a.tool(t, outsider, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"])
	count, err := a.app.CountRecords("mm_chat_wakes", dbx.HashExp{"session": chatSessionEnzoNew})
	require.NoError(t, err)
	require.Zero(t, count)
	col, err := a.app.FindCollectionByNameOrId("mm_chat_wakes")
	require.NoError(t, err)
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": chatSessionEnzoNew})
	require.NoError(t, err)
	seedWake := func(message string, explicit bool) *core.Record {
		wake := core.NewRecord(col)
		wake.Set("message", message)
		wake.Set("session", chatSessionEnzoNew)
		wake.Set("explicit", explicit)
		wake.Set("device", agent.GetString("device"))
		require.NoError(t, a.app.Save(wake))
		return wake
	}
	for _, explicit := range []bool{false, true} {
		wake := seedWake(posted["message_id"].(string), explicit)
		require.Empty(t, a.tool(t, outsider, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"])
		wake, err = a.app.FindRecordById("mm_chat_wakes", wake.Id)
		require.NoError(t, err)
		require.True(t, wake.GetDateTime("acked_at").IsZero(), "reading cannot acknowledge an unauthorized wake")
	}
	require.Len(t, a.tool(t, leo, "inbox", map[string]any{"session_id": chatSessionEnzoOld})["items"], 1)
	group := a.tool(t, token, "chat_post", map[string]any{"session_id": sessionOne, "to": "omni", "body": "team @outsider-pi", "request_id": omniUUIDn(951)})
	require.Len(t, group["woken"], 1)
	require.Equal(t, chatSessionEnzoNew, group["woken"].([]any)[0].(map[string]any)["session_id"])
	items := a.tool(t, outsider, "inbox", map[string]any{"session_id": chatSessionEnzoNew})["items"].([]any)
	require.Len(t, items, 1)
	require.Equal(t, group["message_id"], items[0].(map[string]any)["message_id"])
}

func TestOmniChatInboxWakeAcrossProjects(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		legacy      bool
		move        bool
		explicit    bool
		projectless bool
	}{
		{name: "legacy_cross_project", legacy: true},
		{name: "session_changes_project", move: true},
		{name: "explicit_cross_project", explicit: true},
		{name: "implicit_same_project"},
		{name: "implicit_without_project", projectless: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			a := newOmniTestAPI(t)
			token, _ := a.enroll(t)
			_, _, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
			register := func(auth, session, project string) {
				a.tool(t, auth, "register_agent", map[string]any{"session_id": session, "project_id": project, "harness": "pi", "label": "Isolation session", "last_input_at": "2025-01-01T00:00:00Z"})
			}
			register(token, sessionOne, "x")
			project := "x"
			if scenario.legacy || scenario.explicit {
				project = "xyz"
			}
			register(leo, chatSessionEnzoOld, project)
			args := map[string]any{"session_id": sessionOne, "to": "leo", "body": "private project x", "request_id": omniUUIDn(960)}
			if scenario.explicit {
				args["to_session"] = chatSessionEnzoOld
			}
			posted := a.tool(t, token, "chat_post", args)
			col, err := a.app.FindCollectionByNameOrId("mm_chat_wakes")
			require.NoError(t, err)
			require.NotNil(t, col.Fields.GetByName("explicit"))
			var wake *core.Record
			if scenario.legacy {
				// Remove the actor wake and seed a pre-upgrade, session-only wake.
				current, err := a.app.FindFirstRecordByFilter("mm_chat_wakes", "message = {:m}", dbx.Params{"m": posted["message_id"]})
				require.NoError(t, err)
				require.NoError(t, a.app.Delete(current))
				agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": chatSessionEnzoOld})
				require.NoError(t, err)
				wake = core.NewRecord(col)
				wake.Set("message", posted["message_id"])
				wake.Set("session", chatSessionEnzoOld)
				wake.Set("device", agent.GetString("device"))
				require.NoError(t, a.app.Save(wake))
			} else {
				require.Len(t, posted["woken"], 1)
				wake, err = a.app.FindFirstRecordByFilter("mm_chat_wakes", "message = {:m}", dbx.Params{"m": posted["message_id"]})
				require.NoError(t, err)
			}
			require.Equal(t, !scenario.legacy, wake.GetBool("explicit"))
			if scenario.move {
				register(leo, chatSessionEnzoOld, "xyz")
			}
			if scenario.projectless {
				message, err := a.app.FindRecordById("mm_chat_messages", posted["message_id"].(string))
				require.NoError(t, err)
				message.Set("project", "")
				require.NoError(t, a.app.Save(message))
			}
			items := a.tool(t, leo, "inbox", map[string]any{"session_id": chatSessionEnzoOld})["items"].([]any)
			require.Len(t, items, 1)
			require.Equal(t, "private project x", items[0].(map[string]any)["body"])
			require.Equal(t, posted["message_id"], items[0].(map[string]any)["message_id"])
			wake, err = a.app.FindRecordById("mm_chat_wakes", wake.Id)
			require.NoError(t, err)
			require.True(t, wake.GetDateTime("acked_at").IsZero())
		})
	}
}
