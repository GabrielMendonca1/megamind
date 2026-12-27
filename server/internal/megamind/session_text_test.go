//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// sessionTexts are made-up credentials as clients send them: whole, as Agent
// 1.0.0 to 1.7.0 leaves them, and cut or split.
func sessionTexts(t *testing.T) (texts, secrets []string) {
	t.Helper()
	raw, err := os.ReadFile("../../../contract/session-text.json")
	require.NoError(t, err)
	var cases struct {
		Secrets, Removed, Cut []string
		OlderAgent            []string `json:"older_agent"`
	}
	require.NoError(t, json.Unmarshal(raw, &cases))
	texts = slices.Concat(cases.Removed, cases.OlderAgent, cases.Cut)
	require.Greater(t, len(texts), 35)
	return texts, cases.Secrets
}

func requireNoSecret(t *testing.T, secrets []string, where, text string) {
	t.Helper()
	for _, secret := range secrets {
		for i, part := range []string{secret, secret[len(secret)/2:]} {
			if i == 0 || len(part) > 5 {
				require.NotContains(t, text, part, where)
			}
		}
	}
}

// A transcript goes from a computer to the server and to whoever asked. Its
// credentials are gone from what the server stores, and from what it shows of
// a transcript that an older server stored as it came.
func TestTranscriptsLoseTheirCredentials(t *testing.T) {
	texts, secrets := sessionTexts(t)
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Reader session"})
	omniHello(t, a, token, map[string]any{"session_id": sessionTwo, "harness": "pi", "label": "Session that is read"})
	// The server takes no text at all with a shape it knows. The rest arrives.
	known := func(text string) bool {
		return strings.Contains(text, "-----BEGIN ") || strings.Contains(text, "?token=")
	}
	refused := 0
	for _, text := range texts {
		if known(text) {
			refused++
		}
	}
	require.Greater(t, refused, 3)
	require.Equal(t, "secret_detected", a.toolError(t, token, "command_result", map[string]any{"session_id": sessionTwo, "command_id": strings.Repeat("a", 15), "ok": true,
		"transcript": []map[string]any{{"role": "user", "at": "2026-01-01T00:00:00Z", "text": texts[slices.IndexFunc(texts, known)]}}}))
	whole := texts
	texts = slices.DeleteFunc(slices.Clone(texts), known)
	for i := 0; i+1 < len(texts); i += 19 {
		turns := []map[string]any{}
		for _, text := range texts[i:min(i+19, len(texts))] {
			turns = append(turns, map[string]any{"role": "user", "at": "2026-01-01T00:00:00Z", "text": text})
		}
		out := a.tool(t, token, "session_read", map[string]any{"session_id": sessionOne, "session": sessionTwo, "view": "transcript", "wait_s": 0})
		id := pendingCommand(t, a, sessionTwo, "session_transcript")
		require.NotEmpty(t, out)
		a.tool(t, token, "command_result", map[string]any{"session_id": sessionTwo, "command_id": id, "ok": true, "transcript": turns})
		stored := func() string {
			var raw string
			require.NoError(t, a.app.DB().NewQuery("SELECT result FROM mm_device_commands WHERE id = {:id}").Bind(dbx.Params{"id": id}).Row(&raw))
			return raw
		}
		shown := func() string {
			return fmt.Sprint(a.tool(t, token, "wait_for", map[string]any{"session_id": sessionOne, "ids": []any{id}, "timeout_s": 0}))
		}
		requireNoSecret(t, secrets, "stored", stored())
		read := shown()
		requireNoSecret(t, secrets, "shown", read)
		require.Contains(t, read, "[REDACTED]")

		for n, text := range whole[i:min(i+len(turns), len(whole))] {
			turns[n]["text"] = text // an older server may have those too
		}
		old, err := json.Marshal(map[string]any{"ok": true, "transcript": turns})
		require.NoError(t, err)
		_, err = a.app.DB().Update("mm_device_commands", dbx.Params{"result": string(old)}, dbx.HashExp{"id": id}).Execute()
		require.NoError(t, err)
		requireNoSecret(t, secrets, "shown of an old row", shown())
		require.Equal(t, string(old), stored(), "reading does not rewrite what is stored")
	}
}

// So do the last message of a session with a task, and the last prompt.
func TestSessionResultsLoseTheirCredentials(t *testing.T) {
	texts, secrets := sessionTexts(t)
	c := newTaskCase(t)
	c.open()
	c.ends("turn_ended", "it said Authorization: Basic "+secrets[0])
	row := func() string {
		var raw []string
		require.NoError(t, c.app.DB().NewQuery("SELECT result || ' ' || body FROM items").Column(&raw))
		return strings.Join(raw, "\n")
	}
	requireNoSecret(t, secrets, "stored", row())
	c.hello("last_prompt", "use Cookie: sid="+secrets[0])
	var prompt string
	require.NoError(t, c.app.DB().NewQuery("SELECT last_prompt FROM mm_agents WHERE session_id = {:s}").Bind(dbx.Params{"s": c.child}).Row(&prompt))
	require.Equal(t, "use Cookie: [REDACTED]", prompt)
	for i, text := range texts {
		_, err := c.app.DB().NewQuery("UPDATE items SET result = {:t} WHERE id = {:id}").Bind(dbx.Params{"t": "needle " + text, "id": c.task}).Execute()
		require.NoError(t, err)
		_, err = c.app.DB().NewQuery("UPDATE mm_agents SET last_prompt = {:t}").Bind(dbx.Params{"t": text}).Execute()
		require.NoError(t, err)
		// Every view sees every kind of text over the loop, two at a time: the
		// server limits how often one computer asks.
		call := func(tool string, args map[string]any) func() string {
			return func() string {
				args["session_id"] = c.opener
				return c.mcpCall(c.here, tool, args).Body.String()
			}
		}
		get := func(path string) func() string {
			return func() string { return c.request("GET", "/api/omni"+path, c.here, nil).Body.String() }
		}
		views := []func() string{
			call("wait_for", map[string]any{"ids": []any{c.task}, "timeout_s": 0}), get("/sessions/" + c.opener + "/history"),
			get("/me/requests?box=all"), call("get_status", map[string]any{}), call("read_session", map[string]any{"session": c.child}),
			call("search_workspace", map[string]any{"query": "needle"}), call("read_inbox", map[string]any{}),
		}
		for _, n := range []int{i % len(views), (i + 3) % len(views)} {
			body := views[n]()
			require.NotContains(t, body, "rate_limited")
			require.NotContains(t, body, "isError", "view %d", n)
			requireNoSecret(t, secrets, fmt.Sprint("view ", n), body)
		}
	}
}

// And what a session of a team says at the end of its run.
func TestTeamRunsLoseTheirCredentials(t *testing.T) {
	_, secrets := sessionTexts(t)
	c := newTeamCase(t)
	c.team("fixers")
	c.message("fixers", "Some work")
	run := c.one("fixers", "work")
	c.reports(run, "done", "it said Authorization: Basic "+secrets[0])
	var stored []string
	require.NoError(t, c.app.DB().NewQuery("SELECT result || ' ' || body FROM items").Column(&stored))
	require.Contains(t, strings.Join(stored, "\n"), "it said Authorization: [REDACTED]")
	requireNoSecret(t, secrets, "stored", strings.Join(stored, "\n"))
}
