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

func TestOmniAgentCwd(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	args := map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Presence metadata"}
	item := a.tool(t, credential, "register_agent", args)
	require.Equal(t, "", item["cwd"])
	_, err := time.Parse(time.RFC3339Nano, item["status_since"].(string))
	require.NoError(t, err)
	first := item["status_since"]

	for _, cwd := range []string{`C:\Users\Gabriel\project`, `\\host\share\project`, "/Users/biel/ação", strings.Repeat("ç", 512)} {
		args["cwd"] = "  " + cwd + "  "
		item = a.tool(t, credential, "register_agent", args)
		require.Equal(t, cwd, item["cwd"])
		require.Equal(t, first, item["status_since"], "cwd changes are not state changes")
	}
	delete(args, "cwd")
	require.Equal(t, item["cwd"], a.tool(t, credential, "register_agent", args)["cwd"])

	args["cwd"] = ` C:\work\megamind `
	hello := a.tool(t, credential, "hello", args)["session"].(map[string]any)
	require.Equal(t, `C:\work\megamind`, hello["cwd"])
	listed := omniFindAgent(t, a.tool(t, credential, "list_agents", map[string]any{})["items"], sessionOne)
	member := omniMemberSession(t, a.tool(t, credential, "chat_members", map[string]any{}), "omni-user", sessionOne)
	var who map[string]any
	for _, raw := range a.tool(t, credential, "who", map[string]any{})["people"].([]any) {
		person := raw.(map[string]any)
		if person["handle"] == "omni-user" {
			who = omniFindAgent(t, person["sessions"], sessionOne)
		}
	}
	require.NotNil(t, who)
	for _, session := range []map[string]any{hello, listed, member, who} {
		require.Equal(t, `C:\work\megamind`, session["cwd"])
		require.Equal(t, first, session["status_since"])
	}

	other, _ := a.enrollLabeled(t, "Other device")
	require.Equal(t, "forbidden", a.toolError(t, other, "register_agent", args))

	for _, tool := range []string{"register_agent", "hello"} {
		for _, invalid := range []any{strings.Repeat("ç", 513), "a\x00b", "\t/path", "path\n", "path\r", "path\x7f", "path\u0085", 123, nil} {
			args["cwd"] = invalid
			require.Equal(t, "invalid_request", a.toolError(t, credential, tool, args), "%s cwd=%q", tool, invalid)
		}
		args["cwd"] = "   "
		cleared := a.tool(t, credential, tool, args)
		if tool == "hello" {
			cleared = cleared["session"].(map[string]any)
		}
		require.Equal(t, "", cleared["cwd"])
	}
	delete(args, "cwd")
	args["status_since"] = "2020-01-01T00:00:00Z"
	require.Equal(t, "invalid_request", a.toolError(t, credential, "register_agent", args))
}

func TestOmniAgentStatusSince(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	args := map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "State changes"}
	a.tool(t, credential, "register_agent", args)
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	// Set a known instant before each operation: tests do not depend on sleeps
	// or the precision of PocketBase's date storage.
	seed := func() {
		agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
		require.NoError(t, err)
		agent.Set("status_since", old)
		require.NoError(t, a.app.Save(agent))
	}
	for _, idle := range []bool{true, false} {
		seed()
		args["idle"] = idle
		changed := a.tool(t, credential, "register_agent", args)
		at, err := time.Parse(time.RFC3339Nano, changed["status_since"].(string))
		require.NoError(t, err)
		require.WithinDuration(t, time.Now(), at, 5*time.Second)
		seed()
		require.Equal(t, old.Format(time.RFC3339), a.tool(t, credential, "register_agent", args)["status_since"])
		delete(args, "idle")
		require.Equal(t, old.Format(time.RFC3339), a.tool(t, credential, "register_agent", args)["status_since"])
	}

	seed()
	a.tool(t, credential, "bye", map[string]any{"session_id": sessionOne, "summary": "Presence checked"})
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
	require.NoError(t, err)
	require.True(t, agent.GetBool("closed"))
	require.WithinDuration(t, time.Now(), agent.GetDateTime("status_since").Time(), 5*time.Second)
	seed()
	reopened := a.tool(t, credential, "hello", args)["session"].(map[string]any)
	at, err := time.Parse(time.RFC3339Nano, reopened["status_since"].(string))
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), at, 5*time.Second)

	// A legacy row has no invented transition date on a plain heartbeat.
	agent, err = a.app.FindRecordById("mm_agents", agent.Id)
	require.NoError(t, err)
	agent.Set("status_since", "")
	require.NoError(t, a.app.Save(agent))
	require.Nil(t, a.tool(t, credential, "register_agent", args)["status_since"])
}

func TestOmniAgentCwdMigration(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	a.tool(t, credential, "register_agent", map[string]any{"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Legacy session"})
	for _, migration := range core.AppMigrations.Items() {
		if migration.File != "omni_megamind_agent_cwd.go" {
			continue
		}
		require.NoError(t, migration.Down(a.app))
		collection, err := a.app.FindCollectionByNameOrId("mm_agents")
		require.NoError(t, err)
		require.Nil(t, collection.Fields.GetByName("cwd"))
		require.Nil(t, collection.Fields.GetByName("status_since"))
		require.NoError(t, migration.Up(a.app))
		require.NoError(t, migration.Up(a.app))
		agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionOne})
		require.NoError(t, err)
		require.Empty(t, agent.GetString("cwd"))
		require.True(t, agent.GetDateTime("status_since").IsZero())
		return
	}
	t.Fatal("presence migration not registered")
}
