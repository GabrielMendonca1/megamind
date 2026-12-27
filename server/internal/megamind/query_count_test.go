//go:build testing

package megamind_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queryCount counts, by statement, what both connections run.
type queryCount struct {
	sync.Mutex
	by map[string]int
}

func (c *queryCount) add(query string) {
	// Values are in the text of a logged query: what is left tells statements apart.
	fields := strings.Fields(query)
	if len(fields) > 12 {
		fields = fields[:12]
	}
	c.Lock()
	c.by[strings.Join(fields, " ")]++
	c.Unlock()
}

func countQueries(t *testing.T, a *omniTestAPI) *queryCount {
	c := &queryCount{by: map[string]int{}}
	for _, builder := range []dbx.Builder{a.app.ConcurrentDB(), a.app.NonconcurrentDB()} {
		db := builder.(*dbx.DB)
		query, exec := db.QueryLogFunc, db.ExecLogFunc
		db.QueryLogFunc = func(_ context.Context, _ time.Duration, text string, _ *sql.Rows, _ error) { c.add(text) }
		t.Cleanup(func() { db.QueryLogFunc, db.ExecLogFunc = query, exec })
	}
	return c
}

func (c *queryCount) take() (int, map[string]int) {
	c.Lock()
	defer c.Unlock()
	total, by := 0, c.by
	for _, n := range by {
		total += n
	}
	c.by = map[string]int{}
	return total, by
}

// A list asks the database the same number of times for two rows as for
// twelve: a lookup per row makes it slow only once a company has grown.
func TestListsDoNotQueryPerRow(t *testing.T) {
	p := newPeople(t)
	reader := p.session(p.bob)
	computers := 0
	grow := func(n int) {
		for i := range n {
			computers++ // each at its own address: one may enroll only a few
			p.address = fmt.Sprint("198.51.100.", computers)
			id := uuid.NewString()
			omniHello(t, p.omniTestAPI, p.ana, map[string]any{"session_id": id, "label": "Worker " + id[:8], "agent_protocol": "v7"})
			person := fmt.Sprintf("p%s", id[:8])
			_, _, credential := omniChatPartner(t, p.omniTestAPI, person+"@example.com", person, person+" laptop")
			theirs := p.session(credential)
			p.send(t, credential, theirs, map[string]any{"to": "@bob", "body": fmt.Sprint("needle ", i)})
			p.delegate(t, credential, theirs, map[string]any{"to": "@bob", "title": fmt.Sprint("needle ", i), "body": "please", "project": "mainframe"})
		}
	}
	reads := map[string]func() string{}
	for name, args := range map[string]map[string]any{
		"list_sessions": {}, "get_status": {"scope": "company"}, "list_projects": {}, "read_board": {}, "list_spaces": {},
		"search_workspace": {"query": "needle"},
	} {
		reads[name] = func() string {
			args["session_id"] = reader
			return p.mcpCall(p.bob, name, args).Body.String()
		}
	}
	for _, path := range []string{"/person/people", "/person/conversations", "/person/spaces", "/chat/channels", "/me/requests?box=all", "/me/mentions", "/projects", "/board", "/teams"} {
		reads[path] = func() string {
			res := p.request("GET", "/api/omni"+path, p.bob, nil)
			require.Equal(t, 200, res.Code, "%s: %s", path, res.Body)
			return res.Body.String()
		}
	}
	grow(2)
	count := countQueries(t, p.omniTestAPI)
	few, fewBy, short := map[string]int{}, map[string]map[string]int{}, map[string]int{}
	for name, read := range reads {
		read() // what only the first call does
		count.take()
		short[name] = len(read())
		few[name], fewBy[name] = count.take()
	}
	grow(10)
	grew := 0
	for name, read := range reads {
		read()
		count.take()
		if len(read()) > short[name]+500 {
			grew++
		}
		many, by := count.take()
		for text, n := range fewBy[name] {
			if by[text] -= n; by[text] <= 0 {
				delete(by, text)
			}
		}
		assert.LessOrEqual(t, many, few[name]+2, "%s asks again for each row: %v", name, by)
	}
	require.GreaterOrEqual(t, grew, 5, "the lists got longer")
}
