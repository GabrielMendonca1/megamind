//go:build testing

package megamind_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func (c *workCase) workView(query string, code int) string {
	c.t.Helper()
	w := c.request("GET", "/api/omni/person/work"+query, c.credential, nil)
	require.Equal(c.t, code, w.Code, w.Body.String())
	return w.Body.String()
}

// The view says what runs and which version each worker has, and to nobody what
// they may not see.
func TestWorkView(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.com")
	task := c.start(reads("Rounding"), reads("Invoices"), reads("Exports"))
	runs := c.begun()
	c.call("correct_workers", map[string]any{"task": task, "text": "Round each invoice"})
	c.reports(runs["Rounding"], "done", teamReport, "seen", 1)
	c.news(runs["Invoices"], 1)
	b.start(changes("Checkout"))
	b.begun()

	var all struct {
		People   []struct{ Name string }
		Projects []struct {
			Project       string
			Working, Runs int
		}
		Tasks []struct{ Title string }
	}
	require.NoError(t, json.Unmarshal([]byte(c.workView("", 200)), &all))
	require.Len(t, all.People, 2)
	require.Len(t, all.Tasks, 2)
	require.Equal(t, "mainframe", all.Projects[0].Project)
	require.Equal(t, 3, all.Projects[0].Working)

	var one struct {
		Version int
		Workers []struct {
			Title   string
			Version int
		}
	}
	require.NoError(t, json.Unmarshal([]byte(c.workView("?task="+task, 200)), &one))
	require.Equal(t, 2, one.Version)
	has := map[string]int{}
	for _, w := range one.Workers {
		has[w.Title] = w.Version
	}
	require.Equal(t, map[string]int{"Rounding": 2, "Invoices": 2, "Exports": 1}, has)
	require.Contains(t, b.workView("?task="+task, 200), "Totals")

	c.private("mainframe")
	hidden := b.workView("", 200)
	require.NotContains(t, hidden, "Totals")
	require.NotContains(t, hidden, "mainframe")
	b.workView("?task="+task, 404)
	b.workView("?task="+uuid.NewString(), 404)
}

func TestOldWorkThatRunsIsShown(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("Rounding"))
	c.begun()
	require.Contains(t, c.workView("", 200), task)
	c.reviewSQL("UPDATE items SET created = '" + time.Now().Add(-8*24*time.Hour).UTC().Format("2006-01-02 15:04:05.000Z") + "' WHERE id = '" + task + "'")
	require.Contains(t, c.workView("", 200), `"task":"`+task)
}
