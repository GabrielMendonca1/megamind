//go:build testing

package megamind_test

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

var (
	planTables = regexp.MustCompile("(?i)\\b(?:FROM|JOIN|UPDATE|INTO)\\s+[`\"\\[]?(\\w+)[`\"\\]]?(?:\\s+(?:AS\\s+)?[`\"]?(\\w+))?")
	planScan   = regexp.MustCompile(`^SCAN (\w+)(?: USING (?:COVERING )?INDEX (\w+))?`)
)

// Tables that only grow, as a company works.
var growing = []string{"items", "receipts", "mm_agents", "events", "mm_device_commands", "mm_operator_audit", "mm_operator_uploads", "mm_operator_upload_chunks"}

// Questions that may read a whole table, with the reason.
var mayScan = map[string]string{
	"'$.mentions'":      "a mention is inside the message: no index has it, and only the page of mentions asks",
	"LOWER(label) LIKE": "a search inside texts",
}

// What people and agents ask finds its rows by an index (the jobs that tidy up
// in the background may read everything). A
// question that reads a whole table is quick in a test and in a new company,
// and stops an old one: the time of a wake grew with every message ever sent.
func TestQueriesDoNotReadWholeTables(t *testing.T) {
	t.Setenv("MEGAMIND_SPACE_SESSIONS", "1")
	p := newPeople(t)
	projects, err := p.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	project := core.NewRecord(projects)
	project.Set("key", "mainframe")
	project.Set("title", "Mainframe")
	project.Set("status", "active")
	project.Set("synced_at", time.Now())
	require.NoError(t, p.app.Save(project))
	var mu sync.Mutex
	asked := map[string]string{}
	record := func(text string) {
		// The same question with other values is one question.
		key := regexp.MustCompile(`'[^']*'|\b\d+\b`).ReplaceAllString(text, "?")
		mu.Lock()
		asked[key] = text
		mu.Unlock()
	}
	for _, builder := range []dbx.Builder{p.app.ConcurrentDB(), p.app.NonconcurrentDB()} {
		db := builder.(*dbx.DB)
		query, exec := db.QueryLogFunc, db.ExecLogFunc
		db.QueryLogFunc = func(_ context.Context, _ time.Duration, text string, _ *sql.Rows, _ error) { record(text) }
		db.ExecLogFunc = func(_ context.Context, _ time.Duration, text string, _ sql.Result, _ error) { record(text) }
		t.Cleanup(func() { db.QueryLogFunc, db.ExecLogFunc = query, exec })
	}

	call := func(credential, tool string, args map[string]any) {
		require.NotContains(t, p.mcpCall(credential, tool, args).Body.String(), `"isError":true`, tool)
	}
	// A day of work.
	bobs, connector := p.session(p.bob), p.session(p.bob, "connector", true)
	desktop := uuid.NewString()
	omniHello(t, p.omniTestAPI, p.bob, map[string]any{"session_id": desktop, "harness": "desktop", "label": "Bob's desktop"})
	message := p.send(t, p.ana, p.sender, map[string]any{"to": "@bob", "body": "needle"})
	require.NotEmpty(t, message)
	task := p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": "needle", "body": "please", "project": "mainframe"})
	call(p.ana, "delegate_task", map[string]any{"session_id": p.sender, "to": "board", "title": "For anybody", "body": "please"})
	call(p.ana, "post_note", map[string]any{"session_id": p.sender, "kind": "decision", "text": "a note"})
	call(p.ana, "send_message", map[string]any{"session_id": p.sender, "to": bobs, "body": "to a session"})
	call(p.ana, "claim_area", map[string]any{"session_id": p.sender, "task": "api", "areas": []string{"server/"}})
	posted := p.request("POST", "/api/omni/chat", p.token, map[string]any{"channel": "omni", "body": "@bob needle"})
	require.Equal(t, 200, posted.Code, posted.Body)
	for _, session := range []string{bobs, connector, desktop} {
		p.take(t, p.bob, session)
	}
	id, _ := task["id"].(string)
	call(p.bob, "reply_request", map[string]any{"session_id": bobs, "id": id, "status": "done", "result": "done"})
	for _, read := range []struct {
		name string
		args map[string]any
	}{
		{"wait_for", map[string]any{"ids": []string{id}, "timeout_s": 0}}, {"list_sessions", nil}, {"get_status", map[string]any{"scope": "company"}}, {"get_status", nil},
		{"list_projects", nil}, {"read_board", nil}, {"list_spaces", nil}, {"search_workspace", map[string]any{"query": "needle"}}, {"read_session", map[string]any{"session": p.sender}},
	} {
		args := map[string]any{"session_id": bobs}
		for k, v := range read.args {
			args[k] = v
		}
		call(p.bob, read.name, args)
	}
	for _, path := range []string{"/person/people", "/person/conversations", "/person/spaces", "/chat/channels", "/me/requests?box=all", "/me/mentions", "/projects", "/board", "/teams", "/person/work"} {
		res := p.request("GET", "/api/omni"+path, p.bob, nil)
		require.Equal(t, 200, res.Code, "%s: %s", path, res.Body)
	}
	mu.Lock()
	questions := make([]string, 0, len(asked))
	for _, text := range asked {
		questions = append(questions, text)
	}
	mu.Unlock()
	require.Greater(t, len(questions), 60)
	slices.Sort(questions)
	// Rows enough that a scan would cost, spread over people and sessions.
	seedGrowth(t, p)
	found := map[string]bool{}
	for _, text := range questions {
		names := map[string]string{} // alias or name -> table
		for _, m := range planTables.FindAllStringSubmatch(text, -1) {
			names[m[1]] = m[1]
			if m[2] != "" {
				names[m[2]] = m[1]
			}
		}
		var steps []struct {
			Detail string `db:"detail"`
		}
		if err := p.app.DB().NewQuery("EXPLAIN QUERY PLAN " + text).All(&steps); err != nil {
			continue // not a question (BEGIN, PRAGMA)
		}
		for _, step := range steps {
			m := planScan.FindStringSubmatch(step.Detail)
			if m == nil || !slices.Contains(growing, names[m[1]]) {
				continue
			}
			if excused(text) {
				continue
			}
			found[fmt.Sprintf("%s: %s\n    %.700s", names[m[1]], step.Detail, strings.Join(strings.Fields(text), " "))] = true
		}
	}
	for f := range found {
		t.Error("reads all of ", f)
	}
}

func excused(text string) bool {
	for part := range mayScan {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}

func seedGrowth(t *testing.T, p *people) {
	t.Helper()
	for _, q := range []string{
		`WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n < 4000)
 INSERT INTO items (id,kind,client_id,from_person,from_session,to_person,to_session,created,updated,expires_at,state)
 SELECT printf('g%014d',n), CASE n % 2 WHEN 0 THEN 'ask' ELSE 'message' END, printf('growth-%d',n), printf('p-%d',n % 40), printf('s-%d',n % 300), printf('p-%d',n % 41), printf('s-%d',n % 299),
  '2025-01-01 00:00:00.000Z','2025-01-01 00:00:00.000Z','2025-01-02 00:00:00.000Z', CASE n % 2 WHEN 0 THEN 'done' ELSE '' END FROM rows`,
		`INSERT INTO receipts (item,person,session,read_at) SELECT id,to_person,to_session,'2025-01-01' FROM items WHERE client_id LIKE 'growth-%'`,
		`WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n < 2000)
 INSERT INTO mm_agents (id,session_id,owner,closed,last_seen) SELECT printf('g%014d',n),printf('s-%d',n),printf('p-%d',n % 40),true,'2025-01-01 00:00:00.000Z' FROM rows`,
		"ANALYZE",
	} {
		_, err := p.app.DB().NewQuery(q).Execute()
		require.NoError(t, err)
	}
}
