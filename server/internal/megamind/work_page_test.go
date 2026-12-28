//go:build testing

package megamind_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func (c *workCase) workPage(token, query string, code int) string {
	c.t.Helper()
	w := c.request("GET", "/companies/omni/work"+query, token, nil)
	require.Equal(c.t, code, w.Code, w.Body.String())
	if dir := os.Getenv("WORK_PAGE_OUT"); dir != "" && code == 200 && token == c.token && c.user.Email() == "omni-user@example.com" { // to look at it
		name := "all"
		if query != "" {
			name = "task"
		}
		require.NoError(c.t, os.WriteFile(filepath.Join(dir, name+".html"), w.Body.Bytes(), 0o600))
	}
	return w.Body.String()
}

// The page shows what runs and which version each worker has, and to nobody
// what they may not see.
func TestWorkPage(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.com")
	task := c.start(reads("Rounding"), reads("Invoices"), reads("Exports"))
	runs := c.begun()
	c.call("correct_workers", map[string]any{"task": task, "text": "Round each invoice <first>"})
	c.reports(runs["Rounding"], "done", teamReport, "seen", 1)
	c.news(runs["Invoices"], 1)
	b.start(changes("Checkout"))
	b.begun()

	all := c.workPage(c.token, "", 200)
	for _, want := range []string{"bob", "mainframe", "Totals", "3 workers", "3 working"} {
		require.Contains(t, all, want)
	}
	one := c.workPage(c.token, "?task="+task, 200)
	for _, want := range []string{">v2<", "done · has v2", "starting · has v2", "starting · has v1", "Round each invoice &lt;first&gt;"} {
		require.Contains(t, one, want)
	}
	require.Contains(t, b.workPage(b.token, "?task="+task, 200), "Totals")

	c.private("mainframe")
	hidden := b.workPage(b.token, "", 200)
	require.NotContains(t, hidden, "Totals")
	require.NotContains(t, hidden, "mainframe")
	b.workPage(b.token, "?task="+task, 404)
	b.workPage(b.token, "?task="+uuid.NewString(), 404)
}
