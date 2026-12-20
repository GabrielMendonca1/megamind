//go:build testing

package megamind_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// Isolation, ported onto the one tree: private rooms, DMs, projects.

// A private room's messages never reach another member: not in the company
// channel, not by reply, not by reading the room, not in projects or
// search, and the room cannot be hidden by them.
// (TestSecurityS0PrivateRoomIsolation)
func TestPortedSecurityS0PrivateRoomIsolation(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")
	t.Setenv("MEGAMIND_PROJECTS_V1", "1")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	member, _, other := omniChatPartner(t, a, "teammate-s0@example.com", "teammates0", "Teammate S0 laptop")

	cli := megamind.DirectoryCommand(a.app)
	cli.SetArgs([]string{"smoke-room", a.user.Email()})
	require.NoError(t, cli.Execute())

	omniHello(t, a, owner, map[string]any{"session_id": sessionOne, "label": "Owner S0", "agent_protocol": "v7"})
	omniHello(t, a, other, map[string]any{"session_id": sessionTwo, "label": "Other S0", "agent_protocol": "v7"})

	// A message in the owner's private room. Only the deleted v7 envelope
	// posted there; the rows it left must stay private on every read path.
	const secret = "ultra-secret-private-room-token-xyz987"
	posted, err := megamind.SeedLegacyForTest(a.app, "mm_chat_messages", map[string]any{"channel": "private:" + a.user.Id + ":" + megamind.SmokeRoom,
		"author": a.user.Id, "author_session": sessionOne, "author_kind": "agent", "author_name": "omni-user", "project": megamind.SmokeRoom,
		"body": secret, "expires_at": time.Now().Add(24 * time.Hour)})
	require.NoError(t, err)
	id := posted.Id

	// 1. The company channel never shows it, nor the other's inbox.
	for _, read := range []map[string]any{
		a.tool(t, other, "read_inbox", map[string]any{"session_id": sessionTwo, "with": "#omni"}),
		a.inbox(t, other, sessionTwo),
	} {
		raw, err := json.Marshal(read)
		require.NoError(t, err)
		require.NotContains(t, string(raw), secret)
	}
	// 2. The other member cannot reply to it.
	require.Equal(t, "not_found", a.sendError(t, other, sessionTwo, map[string]any{"to": "@omni-user", "reply_to": id, "body": "hijack", "request_id": omniUUIDn(9002)}))
	// 3. ... nor read the room.
	require.Equal(t, "not_found", a.toolError(t, other, "read_inbox", map[string]any{"session_id": sessionTwo, "with": "#" + megamind.SmokeRoom}))
	// 4. The raw collection API serves items to nobody.
	otherUser, err := member.NewAuthToken()
	require.NoError(t, err)
	require.Equal(t, 403, a.request("GET", "/api/collections/items/records", otherUser, nil).Code)
	require.Equal(t, 403, a.request("GET", "/api/collections/items/records/"+id, otherUser, nil).Code)
	// 5. list_projects never shows the room to the other member.
	require.Equal(t, "not_found", a.toolError(t, other, "list_projects", map[string]any{"session_id": sessionTwo, "project": megamind.SmokeRoom}))
	listed, err := json.Marshal(a.tool(t, other, "list_projects", map[string]any{"session_id": sessionTwo}))
	require.NoError(t, err)
	require.NotContains(t, string(listed), megamind.SmokeRoom)
	// 6. search_workspace never returns its chat, board or handoffs.
	searched, err := json.Marshal(a.tool(t, other, "search_workspace", map[string]any{"session_id": sessionTwo, "query": "xyz987"}))
	require.NoError(t, err)
	require.NotContains(t, string(searched), secret)
	// 7. Another active member cannot hide the owner's private room.
	memCol, err := a.app.FindCollectionByNameOrId("mm_members")
	require.NoError(t, err)
	memRec := core.NewRecord(memCol)
	memRec.Set("account", "acc_s0member000000000001")
	memRec.Set("user", member.Id)
	memRec.Set("email", member.Email())
	memRec.Set("role", "creator")
	memRec.Set("state", "active")
	memRec.Set("rev", 1)
	require.NoError(t, a.app.Save(memRec))
	rec := a.request(http.MethodPut, "/api/omni/projects/"+megamind.SmokeRoom+"/hidden", otherUser, map[string]any{"hidden": false})
	require.Equal(t, http.StatusNotFound, rec.Code)
}

// A DM wakes only its other side, even when it mentions an outsider; a wake
// forged for an outsider's session is never read nor acknowledged by it. A
// company-channel mention does reach the outsider.
// (TestOmniChatDMRejectsOutsiderWakes)
func TestPortedChatDMRejectsOutsiderWakes(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	_, _, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
	_, _, outsider := omniChatPartner(t, a, "outside@example.com", "outsider", "Outside laptop")
	for _, s := range []struct{ auth, session string }{
		{token, sessionOne}, {leo, chatSessionEnzoOld}, {outsider, chatSessionEnzoNew},
	} {
		omniHello(t, a, s.auth, map[string]any{"session_id": s.session, "project_id": "x", "harness": "pi", "label": "Isolation session " + s.session[:4], "last_input_at": "2025-01-01T00:00:00Z", "agent_protocol": "v7"})
	}
	posted := a.send(t, token, sessionOne, map[string]any{"to": "@leo", "body": "private @outsider-pi", "request_id": omniUUIDn(950)})
	require.Equal(t, []string{chatSessionEnzoOld}, woke(posted))
	require.Empty(t, pageItems(a.inbox(t, outsider, chatSessionEnzoNew)))
	var count int
	require.NoError(t, a.app.DB().NewQuery("SELECT count(*) FROM receipts WHERE session = {:s}").Bind(dbx.Params{"s": chatSessionEnzoNew}).Row(&count))
	require.Zero(t, count)
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": chatSessionEnzoNew})
	require.NoError(t, err)
	// A receipt forged for the outsider on the DM is never read nor acknowledged by them.
	require.NoError(t, megamind.ReceiptSeedForTest(a.app, posted["id"].(string), agent.GetString("owner"), chatSessionEnzoNew))
	page := a.inbox(t, outsider, chatSessionEnzoNew)
	require.Empty(t, pageItems(page))
	if cursor, _ := page["cursor"].(string); cursor != "" {
		a.receipt(t, outsider, chatSessionEnzoNew, page)
	}
	require.Empty(t, megamind.ReceiptReadForTest(a.app, posted["id"].(string), agent.GetString("owner")), "reading cannot acknowledge an unauthorized wake")
	require.Len(t, pageItems(a.inbox(t, leo, chatSessionEnzoOld)), 1)
	group := a.send(t, token, sessionOne, map[string]any{"to": "#omni", "body": "team @outsider-pi", "request_id": omniUUIDn(951)})
	require.Equal(t, []string{chatSessionEnzoNew}, woke(group))
	items := pageItems(a.inbox(t, outsider, chatSessionEnzoNew))
	require.Len(t, items, 1)
	require.Equal(t, "chat:"+group["id"].(string), items[0]["reply_ref"])
}

// A DM to a person about project x is the person's session in x: a wake
// seeded before the project rules, a session that moved to another project,
// or a message with no project never put it into a session of another
// project; reading never acknowledges it. (TestOmniChatInboxWakeAcrossProjects,
// with the strict addressing rule that is now the only one)
func TestPortedChatInboxWakeAcrossProjects(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		legacy      bool
		move        bool
		projectless bool
		delivered   bool
	}{
		{name: "legacy_cross_project", legacy: true},
		{name: "session_changes_project", move: true},
		{name: "implicit_same_project", delivered: true},
		{name: "implicit_without_project", projectless: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
			a := newOmniTestAPI(t)
			token, _ := a.enroll(t)
			_, _, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
			register := func(auth, session, project string) {
				omniHello(t, a, auth, map[string]any{"session_id": session, "project_id": project, "harness": "pi", "label": "Isolation session", "last_input_at": "2025-01-01T00:00:00Z", "agent_protocol": "v7"})
			}
			register(token, sessionOne, "x")
			project := "x"
			if scenario.legacy {
				project = "xyz"
			}
			register(leo, chatSessionEnzoOld, project)
			posted := a.send(t, token, sessionOne, map[string]any{"to": "@leo", "body": "private project x", "request_id": omniUUIDn(960)})
			leoAgent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": chatSessionEnzoOld})
			require.NoError(t, err)
			leoID := leoAgent.GetString("owner")
			if scenario.legacy {
				require.Empty(t, woke(posted), "no session of x: the DM waits")
				// A pre-upgrade wake bound to the session of another project.
				require.NoError(t, megamind.ReceiptSeedForTest(a.app, posted["id"].(string), leoID, chatSessionEnzoOld))
			} else {
				require.Equal(t, []string{chatSessionEnzoOld}, woke(posted))
			}
			if scenario.move {
				register(leo, chatSessionEnzoOld, "xyz")
			}
			if scenario.projectless {
				_, err := a.app.DB().NewQuery("UPDATE items SET project = '' WHERE id = {:id}").Bind(dbx.Params{"id": posted["id"]}).Execute()
				require.NoError(t, err)
			}
			page := a.inbox(t, leo, chatSessionEnzoOld)
			items := pageItems(page)
			if scenario.delivered {
				require.Len(t, items, 1)
				require.Equal(t, "private project x", items[0]["body"])
				require.Equal(t, "chat:"+posted["id"].(string), items[0]["reply_ref"])
			} else {
				require.Empty(t, items)
				if cursor, _ := page["cursor"].(string); cursor != "" {
					a.receipt(t, leo, chatSessionEnzoOld, page)
				}
			}
			if !scenario.delivered {
				require.Empty(t, megamind.ReceiptReadForTest(a.app, posted["id"].(string), leoID))
			}
		})
	}
}

// Device and person addresses: an item about project x goes to the
// person's session in x, never to their session in another project even if
// newer; that session cannot read, receipt or answer it; when no session of
// the project is live it waits, untouched. (TestOmniCoreLegacyWakeProjectIsolation,
// TestOmniLegacyAddressProjectIsolation)
func TestPortedAddressProjectIsolation(t *testing.T) {
	for _, kind := range []string{"device", "actor"} {
		for _, asking := range []bool{false, true} {
			name := kind + "/message"
			if asking {
				name = kind + "/request"
			}
			t.Run(name, func(t *testing.T) {
				t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
				a := newOmniTestAPI(t)
				token, _ := a.enroll(t)
				leoUser, _, leo := omniChatPartner(t, a, "leo@example.com", "leo", "Leo laptop")
				register := func(auth, session, project string) {
					omniHello(t, a, auth, map[string]any{"session_id": session, "project_id": project, "harness": "pi", "label": "Isolation session " + project, "last_input_at": "2025-01-01T00:00:00Z", "agent_protocol": "v7"})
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
				table := "mm_messages"
				if asking {
					table = "mm_requests"
				}
				send := func(n int) string {
					if asking {
						return a.delegate(t, token, sessionOne, map[string]any{"to": to, "title": "Review x", "body": "private project x", "request_id": omniUUIDn(n)})["id"].(string)
					}
					return a.send(t, token, sessionOne, map[string]any{"to": to, "body": "private project x", "request_id": omniUUIDn(n)})["id"].(string)
				}
				if kind == "actor" && !asking {
					table = "mm_chat_messages" // a message to a person is a DM
				}
				untouched := func(id string) {
					t.Helper()
					receipts := megamind.ReceiptsForTest(a.app, id)
					require.NotEmpty(t, receipts)
					for _, rc := range receipts {
						if table != "mm_chat_messages" {
							require.Empty(t, rc[0], "delivered")
						}
						require.Empty(t, rc[1], "read")
					}
				}
				id := send(800)
				// The newer session in xyz neither sees nor can consume it.
				outside := a.inbox(t, leo, chatSessionEnzoNew)
				require.Empty(t, pageItems(outside))
				if cursor, _ := outside["cursor"].(string); cursor != "" {
					a.receipt(t, leo, chatSessionEnzoNew, outside)
				}
				untouched(id)
				if asking && kind == "device" {
					// A device item is for the session of its project only.
					require.Equal(t, "forbidden", a.toolError(t, leo, "reply_request", map[string]any{"session_id": chatSessionEnzoNew, "id": id, "status": "accepted"}))
				}
				// The session in x gets it, once.
				items := a.take(t, leo, chatSessionEnzoOld)
				require.Len(t, items, 1)
				ref, _ := items[0]["reply_ref"].(string)
				require.True(t, strings.HasSuffix(ref, ":"+id), "item %v", items[0])
				require.Empty(t, pageItems(a.inbox(t, leo, chatSessionEnzoOld)))
				if asking {
					accepted := a.tool(t, leo, "reply_request", map[string]any{"session_id": chatSessionEnzoOld, "id": id, "status": "accepted"})
					require.Equal(t, "accepted", accepted["status"])
				}
				// With no live session in x, the next item waits.
				a.tool(t, leo, "bye", map[string]any{"session_id": chatSessionEnzoOld, "summary": "done"})
				pending := send(801)
				outside = a.inbox(t, leo, chatSessionEnzoNew)
				require.Empty(t, pageItems(outside))
				if cursor, _ := outside["cursor"].(string); cursor != "" {
					a.receipt(t, leo, chatSessionEnzoNew, outside)
				}
				untouched(pending)
			})
		}
	}
}
