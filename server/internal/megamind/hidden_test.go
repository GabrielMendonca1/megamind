//go:build testing

package megamind_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tellsThatItExists are the routes that answer otherwise for a thing of
// others than for one that never was, and why that is allowed.
var tellsThatItExists = map[string]string{
	"message GET /messages/{id}/attachments/{name}":  "to decide: forbidden, not not_found (its id is random)",
	"task GET /requests/{id}/attachments/{name}":     "to decide: as above",
	"post GET /chat/{message_id}/attachments/{name}": "to decide: as above",
	"session GET /sessions/{session_id}/history":     "to decide: an unknown session has an empty history, a hidden one is not_found (its id is random)",
}

// Somebody who may not see a thing gets the answer of a thing that does not
// exist, on every route that takes an id.
func TestHiddenThingsAreNotFound(t *testing.T) {
	p := newPeople(t)
	ids := map[string]string{ // what ana and bob have, and eve may not see
		"message": p.direct(p.bobID, "between two"),
		"task":    p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": "between two", "body": "please", "project": "mainframe"})["id"].(string),
		"session": p.session(p.bob, "hidden", true),
	}
	posted := p.request("POST", "/api/omni/chat", p.token, map[string]any{"channel": "bob", "body": "@bob between two"})
	require.Equal(t, 200, posted.Code, posted.Body)
	ids["post"] = omniJSON(t, posted, 200)["message_id"].(string)
	seen, differs := 0, map[string]bool{}
	for _, route := range allRoutes(t) {
		method, path, _ := strings.Cut(route, " ")
		if !strings.Contains(path, "{") {
			continue
		}
		ask := func(id string) (int, string) {
			at := path
			for strings.Contains(at, "{") {
				a, b := strings.Index(at, "{"), strings.Index(at, "}")
				value := id
				if at[a:b+1] == "{name}" {
					value = "file.txt"
				}
				at = at[:a] + value + at[b+1:]
			}
			res := p.request(method, "/api/omni"+at, p.eve, map[string]any{})
			return res.Code, strings.ReplaceAll(res.Body.String(), id, "ID")
		}
		for kind, id := range ids {
			nobodys := strings.Repeat("z", len(id))
			if kind == "session" {
				nobodys = uuid.NewString()
			}
			seen++
			gotCode, got := ask(id)
			wantCode, want := ask(nobodys)
			if gotCode == wantCode && got == want {
				continue
			}
			differs[kind+" "+route] = true
			assert.NotEmpty(t, tellsThatItExists[kind+" "+route], "%s with the id of a %s of others: %d %s; with one that never was: %d %s", route, kind, gotCode, got, wantCode, want)
		}
	}
	require.Greater(t, seen, 40)
	for route := range tellsThatItExists {
		assert.True(t, differs[route], "%s answers the same now: take it off the list", route)
	}
}

// The same for the tools: who may not see a task or a message neither waits
// for it nor answers it.
func TestToolsRefuseTheThingsOfOthers(t *testing.T) {
	p := newPeople(t)
	eve := p.session(p.eve)
	task := p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": "between two", "body": "please", "project": "mainframe"})["id"].(string)
	message := p.direct(p.bobID, "between two")
	for _, id := range []string{task, message} {
		require.Equal(t, "not_found", p.v8Error(t, p.eve, "wait_for", map[string]any{"session_id": eve, "ids": []string{id}, "timeout_s": 0})["code"])
		// forbidden: to decide, as on the routes above
		require.Contains(t, []any{"not_found", "forbidden"}, p.v8Error(t, p.eve, "reply_request", map[string]any{"session_id": eve, "id": id, "status": "done", "result": "mine"})["code"])
	}
}

// What waits for a person waits two weeks and no longer: a message nobody took
// is undeliverable, and a task nobody took expires, whatever deadline it had.
func TestWhatWaitsForAPersonEnds(t *testing.T) {
	p := newPeople(t)
	later := time.Now().Add(365 * 24 * time.Hour)
	seed := func(kind, state string, days int) string {
		r := p.seedItem(t, kind, time.Now().Add(-time.Duration(days)*24*time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), map[string]any{"from_session": p.sender, "from_person": p.user.Id,
			"to_person": p.bobID, "title": "waits", "body": "waits", "project": "mainframe", "expires_at": later, "state": state, "client_id": p.sender + ":" + uuid.NewString()})
		require.NoError(t, megamind.ReceiptSeedForTest(p.app, r.Id, p.bobID, ""))
		return r.Id
	}
	oldMessage, message := seed("message", "", 15), seed("message", "", 13)
	oldTask, task := seed("ask", "open", 15), seed("ask", "open", 13)
	megamind.OmniRehomeForTest(p.app)
	megamind.OmniCloseUndeliverableForTest(p.app)
	megamind.OmniExpireRequestsForTest(p.app)
	session := func(id string) (s string) {
		require.NoError(t, p.app.DB().NewQuery("SELECT session FROM receipts WHERE item = {:i}").Bind(dbx.Params{"i": id}).Row(&s))
		return s
	}
	state := func(id string) string {
		r, err := p.app.FindRecordById("items", id)
		require.NoError(t, err)
		return r.GetString("state")
	}
	assert.Equal(t, "undeliverable", session(oldMessage))
	assert.Equal(t, "", session(message))
	assert.Equal(t, "expired", state(oldTask))
	assert.Equal(t, "open", state(task))
}
