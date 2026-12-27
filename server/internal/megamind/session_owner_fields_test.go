//go:build testing

package megamind_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ownNote   = "zq9note"
	ownCwd    = "/Users/owner/zq9folder"
	ownPrompt = "zq9prompt"
)

// ownerFieldsPaths are the ways to see somebody's session, one by one.
var ownerFieldsPaths = []struct {
	name   string
	fields []string // what its person sees there
	get    func(t *testing.T, a *omniTestAPI, token, session string) string
}{
	{"list_sessions", []string{ownNote, ownCwd}, func(t *testing.T, a *omniTestAPI, token, session string) string {
		return ownerFieldsTool(t, a, token, "list_sessions", map[string]any{})
	}},
	{"GET person/people", []string{ownNote}, func(t *testing.T, a *omniTestAPI, token, session string) string {
		return a.request("GET", "/api/omni/person/people", token, nil).Body.String()
	}},
	// By the label: the snippet must not carry the note either.
	{"search_workspace", []string{ownNote}, func(t *testing.T, a *omniTestAPI, token, session string) string {
		return ownerFieldsTool(t, a, token, "search_workspace", map[string]any{"query": "Payments", "in": "sessions"})
	}},
	{"GET sessions/{id}/history", []string{ownNote, ownCwd, ownPrompt}, func(t *testing.T, a *omniTestAPI, token, session string) string {
		return a.request("GET", "/api/omni/sessions/"+session+"/history", token, nil).Body.String()
	}},
}

func ownerFieldsTool(t *testing.T, a *omniTestAPI, token, name string, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(a.tool(t, token, name, args))
	require.NoError(t, err)
	return string(raw)
}

func ownerFieldsSession(t *testing.T, a *omniTestAPI, token, project string) string {
	t.Helper()
	id := uuid.NewString()
	omniHello(t, a, token, map[string]any{"session_id": id, "label": "Payments work", "project_id": project,
		"note": ownNote, "cwd": ownCwd, "last_prompt": ownPrompt})
	return id
}

// The note, the folder and the preview of the last prompt of a session are its
// person's alone, on every path; a colleague still sees the session.
func TestSessionFieldsAreTheOwnersAlone(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, colleague := omniChatPartner(t, a, "colleague@example.com", "colleague", "Colleague laptop")
	session := ownerFieldsSession(t, a, owner, "mainframe")
	for _, path := range ownerFieldsPaths {
		t.Run(path.name, func(t *testing.T) {
			mine, theirs := path.get(t, a, owner, session), path.get(t, a, colleague, session)
			assert.Contains(t, theirs, "Payments work", "a colleague sees the session")
			for _, field := range path.fields {
				assert.Contains(t, mine, field, "its person sees it")
			}
			for _, field := range []string{ownNote, ownCwd, ownPrompt} {
				assert.NotContains(t, theirs, field)
			}
		})
	}
	// Looking for the words of a note does not say that a session has them.
	hits := func(token string) []any {
		return a.tool(t, token, "search_workspace", map[string]any{"query": ownNote, "in": "sessions"})["hits"].([]any)
	}
	require.Len(t, hits(owner), 1)
	require.Empty(t, hits(colleague))
}

// OWNERS_READ_SESSIONS lets the owners of a company read each other's
// conversations. It does not open these fields.
func TestSessionFieldsWithOwnersReadSessions(t *testing.T) {
	t.Setenv("OMNI_OWNERS_READ_SESSIONS", "1")
	a := newOmniTestAPI(t)
	ana, _ := a.enroll(t)
	bobUser, _, bob := omniChatPartner(t, a, "bob@example.com", "bob", "Bob laptop")
	setMember(t, a, a.user, "owner", true)
	setMember(t, a, bobUser, "owner", true)
	session := ownerFieldsSession(t, a, ana, "mainframe")
	reader := uuid.NewString()
	omniHello(t, a, bob, map[string]any{"session_id": reader, "label": "Reader session"})
	for _, path := range ownerFieldsPaths {
		body := path.get(t, a, bob, session)
		for _, field := range []string{ownNote, ownCwd, ownPrompt} {
			assert.NotContains(t, body, field, path.name)
		}
	}

	// The transcript itself is still read, from Ana's computer.
	got, wait := a.heldCall(t, bob, reader, "read_session", map[string]any{"session": session, "view": "transcript"})
	id := pendingCommand(t, a, session, "")
	a.tool(t, ana, "command_result", map[string]any{"session_id": session, "command_id": id, "ok": true,
		"transcript": []any{map[string]any{"role": "assistant", "at": time.Now().UTC().Format(time.RFC3339), "text": "Migrated the login"}}})
	payload := omniToolPayload(t, <-got)
	wait()
	require.Equal(t, "Migrated the login", payload["items"].([]any)[0].(map[string]any)["text"], payload)
	raw, err := json.Marshal(payload["session"])
	require.NoError(t, err)
	for _, field := range []string{ownNote, ownCwd, ownPrompt} {
		require.NotContains(t, string(raw), field)
	}
}

// A hidden session reaches nobody else on any path, and a session in a private
// project gives a colleague none of these fields.
func TestSessionFieldsOfHiddenAndPrivate(t *testing.T) {
	for _, kind := range []string{"hidden session", "private project"} {
		t.Run(kind, func(t *testing.T) {
			a := newOmniTestAPI(t)
			owner, _ := a.enroll(t)
			_, _, colleague := omniChatPartner(t, a, "colleague@example.com", "colleague", "Colleague laptop")
			session := ownerFieldsSession(t, a, owner, "mainframe")
			if kind == "hidden session" {
				_, err := a.app.DB().NewQuery("UPDATE mm_agents SET hidden = 1 WHERE session_id = {:s}").Bind(dbx.Params{"s": session}).Execute()
				require.NoError(t, err)
			} else {
				_, err := a.app.DB().NewQuery("UPDATE mm_projects SET private_owner = {:u} WHERE key = 'mainframe'").Bind(dbx.Params{"u": a.user.Id}).Execute()
				require.NoError(t, err)
			}
			for _, path := range ownerFieldsPaths {
				body := path.get(t, a, colleague, session)
				for _, field := range []string{ownNote, ownCwd, ownPrompt} {
					assert.NotContains(t, body, field, path.name)
				}
				if kind == "hidden session" {
					assert.NotContains(t, body, "Payments work", path.name)
					assert.NotContains(t, body, session, path.name)
				}
			}
		})
	}
}

// The other members of a Space see its sessions without their notes.
func TestSpaceSessionNoteIsTheOwnersAlone(t *testing.T) {
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	a, owner, member, _, space, _ := spaceSessionsFixture(t)
	omniHello(t, a, owner, map[string]any{"session_id": uuid.NewString(), "label": "Payments work", "project_id": "alpha",
		"space_id": space, "note": ownNote})
	get := func(token string) string {
		return a.request("GET", "/api/omni/person/spaces/"+space, token, nil).Body.String()
	}
	require.Contains(t, get(owner), ownNote)
	require.Contains(t, get(member), "Payments work")
	require.NotContains(t, get(member), ownNote)
}
