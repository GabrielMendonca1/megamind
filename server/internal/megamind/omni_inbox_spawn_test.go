package megamind_test

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// A person request about a project goes to the person's session in that
// project. With none, the desktop starts an Agent there at once: a live
// session in another project never stands in.
func TestOmniInboxCrossProjectDeliveryAndOfflineSpawn(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	receiverUser, _, receiver := omniChatPartner(t, a, "spawn-target@example.com", "spawn-target", "Recipient Mac")
	home := "/Users/target/Home"
	raw, _ := json.Marshal(map[string]string{receiverUser.Id: home})
	t.Setenv("MEGAMIND_INBOX_HOME_OMNI", string(raw))

	senderSession, other, past, desktop, spawned, homeSession := omniUUIDn(101), omniUUIDn(102), omniUUIDn(103), omniUUIDn(104), omniUUIDn(105), omniUUIDn(106)
	omniHello(t, a, sender, map[string]any{"session_id": senderSession, "label": "Sender session", "project_id": "mainframe"})
	// A live session in another project, and an earlier session that left
	// the project's checkout on record.
	omniHello(t, a, receiver, map[string]any{"session_id": other, "label": "Other project", "project_id": "other", "cwd": "/w/other", "agent_protocol": "v7"})
	omniHello(t, a, receiver, map[string]any{"session_id": past, "label": "Past session", "project_id": "mainframe", "cwd": "/w/mainframe", "agent_protocol": "v7"})
	omniHello(t, a, receiver, map[string]any{"session_id": omniUUIDn(107), "label": "Subagent session", "project_id": "mainframe", "cwd": "/Users/target/.agent/agent/worktrees/x", "agent_protocol": "v7"})
	for _, id := range []string{past, omniUUIDn(107)} {
		_, err := a.app.DB().NewQuery("UPDATE mm_agents SET closed = 1 WHERE session_id = {:s}").Bind(dbx.Params{"s": id}).Execute()
		require.NoError(t, err)
	}
	omniHello(t, a, receiver, map[string]any{"session_id": desktop, "label": "Desktop session", "harness": "desktop"})

	commands := func() []map[string]any {
		rows, err := a.app.FindRecordsByFilter("mm_device_commands", "kind = 'open'", "created", 0, 0)
		require.NoError(t, err)
		out := []map[string]any{}
		for _, r := range rows {
			args := map[string]any{}
			require.NoError(t, r.UnmarshalJSONField("args", &args))
			out = append(out, args)
		}
		return out
	}
	readRefs := func(token, session string) []string {
		batch := a.tool(t, token, "read_inbox", map[string]any{"session_id": session})
		refs := []string{}
		for _, item := range batch["items"].([]any) {
			if ref, ok := item.(map[string]any)["reply_ref"].(string); ok {
				refs = append(refs, ref)
			}
		}
		return refs
	}

	live := omniUserRequestCreate(t, a, sender, senderSession, "@spawn-target", 1)["id"].(string)
	opened := commands()
	require.Len(t, opened, 1, "a live session in another project never stands in")
	require.Equal(t, map[string]any{"harness": "pi", "cwd": "/w/mainframe", "title": "Megamind: User request", "inbox_project": "mainframe", "inbox_item": live}, opened[0])
	// The request does not go to the session working in another project; it
	// stays held and that session only lists it.
	require.Empty(t, readRefs(receiver, other))
	batch := a.tool(t, receiver, "read_inbox", map[string]any{"session_id": other})
	require.Len(t, batch["waiting_for_project"], 1)
	require.Equal(t, live, batch["waiting_for_project"].([]any)[0].(map[string]any)["id"])
	a.tool(t, receiver, "bye", map[string]any{"session_id": other, "summary": "Other project closed"})
	first := omniUserRequestCreate(t, a, sender, senderSession, "@spawn-target", 2)["id"].(string)
	second := omniUserRequestCreate(t, a, sender, senderSession, "@spawn-target", 3)["id"].(string)
	require.Len(t, commands(), 1, "one Agent per person and project")

	// The app runs the command and the new Agent says hello with it.
	polled := omniJSON(t, a.request("GET", "/api/omni/device/commands", receiver, nil), 200)["items"].([]any)
	require.Len(t, polled, 1)
	commandID := polled[0].(map[string]any)["id"].(string)
	a.request("POST", "/api/omni/device/commands/"+commandID+"/result", receiver, map[string]any{"ok": true, "terminal_handle": "t1"})
	omniHello(t, a, receiver, map[string]any{"session_id": spawned, "label": "Spawned session", "project_id": "mainframe", "cwd": "/w/mainframe", "agent_protocol": "v7", "open_command_id": commandID})
	// The held request about mainframe arrives here too, with the new ones.
	require.ElementsMatch(t, []string{"request:" + live, "request:" + first, "request:" + second}, readRefs(receiver, spawned))
	require.Empty(t, readRefs(receiver, other))

	// An unscoped offline request still starts in the person's home.
	a.tool(t, receiver, "bye", map[string]any{"session_id": spawned, "summary": "Spawned session closed"})
	_, err := a.app.DB().NewQuery("UPDATE mm_agents SET project = 'unscoped' WHERE session_id = {:s}").Bind(dbx.Params{"s": senderSession}).Execute()
	require.NoError(t, err)
	// A sender without a project names the person's home.
	third := a.tool(t, sender, "delegate_task", map[string]any{"session_id": senderSession, "to": "@spawn-target", "project": "home", "title": "User request", "body": "Please review", "request_id": omniUUIDn(4)})["id"].(string)
	opened = commands()
	require.Len(t, opened, 2)
	require.Equal(t, home, opened[1]["cwd"])
	require.Equal(t, "home", opened[1]["inbox_project"])
	require.Equal(t, third, opened[1]["inbox_item"])
	require.NotContains(t, readRefs(receiver, spawned), "request:"+third)
	omniHello(t, a, receiver, map[string]any{"session_id": homeSession, "label": "Home session", "project_id": nil, "cwd": home, "agent_protocol": "v7"})
	require.Contains(t, readRefs(receiver, homeSession), "request:"+third)
}

// People without a configured home are never sent a spawned Agent; their
// items wait for their next live session.
func TestOmniInboxSpawnIsOptIn(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, receiver := omniChatPartner(t, a, "spawn-none@example.com", "spawn-none", "Recipient Mac")
	omniHello(t, a, sender, map[string]any{"session_id": omniUUIDn(201), "label": "Sender session", "project_id": "mainframe"})
	omniHello(t, a, receiver, map[string]any{"session_id": omniUUIDn(202), "label": "Past session", "project_id": "mainframe", "cwd": "/w/mainframe", "agent_protocol": "v7"})
	_, err := a.app.DB().NewQuery("UPDATE mm_agents SET closed = 1 WHERE session_id = {:s}").Bind(dbx.Params{"s": omniUUIDn(202)}).Execute()
	require.NoError(t, err)
	omniHello(t, a, receiver, map[string]any{"session_id": omniUUIDn(203), "label": "Desktop session", "harness": "desktop"})
	omniUserRequestCreate(t, a, sender, omniUUIDn(201), "@spawn-none", 1)
	megamind.OmniSpawnSweepForTest(a.app)
	n, err := a.app.CountRecords("mm_device_commands")
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestDirectoryInboxOpenV2(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_INBOX_OPEN_V2", "1")
	t.Setenv("MEGAMIND_DEVICE_PREFS", "1")
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, desktop := omniChatPartner(t, a, "spawn-v2@example.com", "spawn-v2", "Recipient desktop")
	senderSession, desktopSession, pi := omniUUIDn(400), omniUUIDn(401), omniUUIDn(402)
	omniHello(t, a, sender, map[string]any{"session_id": senderSession, "label": "Sender session", "project_id": "project.one"})
	advertise := func(features []string) {
		omniHello(t, a, desktop, map[string]any{"session_id": desktopSession, "label": "Desktop session", "harness": "desktop", "features": features, "mapped_projects": []any{"project.one"}})
	}
	advertise([]string{"inbox_open_v2"})
	poll := func() []any {
		return omniJSON(t, a.request("GET", "/api/omni/device/commands", desktop, nil), 200)["items"].([]any)
	}
	first := omniUserRequestCreate(t, a, sender, senderSession, "@spawn-v2", 411)["id"].(string)
	second := omniUserRequestCreate(t, a, sender, senderSession, "@spawn-v2", 412)["id"].(string)
	advertise([]string{})
	require.Empty(t, poll(), "a queued v2 command must not reach a downgraded desktop")
	advertise([]string{"inbox_open_v2"})
	items := poll()
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	require.Equal(t, "inbox_open", item["kind"])
	require.Equal(t, map[string]any{"v": float64(2), "harness": "pi", "target": "project:project.one", "title": "Megamind: User request", "inbox_item": first}, item["args"])
	require.Empty(t, poll())
	id := item["id"].(string)
	hello := map[string]any{"session_id": pi, "label": "Started project Pi", "harness": "pi", "project_id": "project.one", "agent_protocol": "v7", "spawn_command": id}
	wrong := maps.Clone(hello)
	wrong["project_id"] = "wrong"
	require.Equal(t, "conflict", a.toolError(t, desktop, "hello", wrong))
	omniHello(t, a, desktop, hello)
	omniHello(t, a, desktop, hello) // idempotent hello retry
	batch := a.tool(t, desktop, "read_inbox", map[string]any{"session_id": pi})
	refs := []string{}
	for _, row := range batch["items"].([]any) {
		if ref, ok := row.(map[string]any)["reply_ref"].(string); ok {
			refs = append(refs, ref)
		}
	}
	require.ElementsMatch(t, []string{"request:" + first, "request:" + second}, refs)
	a.tool(t, desktop, "bye", map[string]any{"session_id": pi, "summary": "Started project Pi closed"})
	prefs := map[string]any{"auto_open": "off", "home_set": true, "os": "win32"}
	omniJSON(t, a.request("PUT", "/api/omni/me/device-prefs", desktop, prefs), 200)
	omniHello(t, a, sender, map[string]any{"session_id": senderSession, "label": "Sender session", "project_id": "unscoped"})
	a.tool(t, sender, "delegate_task", map[string]any{"session_id": senderSession, "to": "@spawn-v2", "project": "home", "title": "User request", "body": "Please review", "request_id": omniUUIDn(413)})
	require.Empty(t, poll())
	prefs["auto_open"] = "all"
	omniJSON(t, a.request("PUT", "/api/omni/me/device-prefs", desktop, prefs), 200)
	a.tool(t, sender, "delegate_task", map[string]any{"session_id": senderSession, "to": "@spawn-v2", "project": "home", "title": "User request", "body": "Please review", "request_id": omniUUIDn(414)})
	home := poll()
	require.Len(t, home, 1)
	command := home[0].(map[string]any)
	require.Equal(t, "home", command["args"].(map[string]any)["target"])
	require.Equal(t, 204, a.request("POST", "/api/omni/device/commands/"+command["id"].(string)+"/result", desktop, map[string]any{"ok": false, "error_code": "home_not_set"}).Code)
	require.Equal(t, false, omniJSON(t, a.request("GET", "/api/omni/me/device-prefs", desktop, nil), 200)["home_set"])
}
