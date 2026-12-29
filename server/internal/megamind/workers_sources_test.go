//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func ref(n int) string { return fmt.Sprintf("ref_%032x", n) }

func source(channel string, n int) map[string]any {
	return map[string]any{"channel": channel, "ref": ref(n)}
}

// sources is what the server keeps of the channels of a task.
func (c *workCase) sources(task string) (out []map[string]string) {
	c.t.Helper()
	require.NoError(c.t, json.Unmarshal([]byte(c.text("SELECT COALESCE(json_extract(data, '$.sources'), '[]') FROM items WHERE id = '"+task+"'")), &out))
	return out
}

func TestWorkersSources(t *testing.T) {
	c := newWorkCase(t)
	args := func(sources ...any) map[string]any {
		return map[string]any{"project": "mainframe", "goal": "Answer the customer", "workers": []any{reads("A")}, "sources": sources}
	}
	task := c.call("start_workers", args(source("whatsapp", 1), source("gmail", 1), source("whatsapp", 1)))["task"].(string)
	kept := c.sources(task)
	require.Len(t, kept, 2, "each once")
	for i, channel := range []string{"gmail", "whatsapp"} {
		at, err := time.Parse("2006-01-02 15:04:05.000Z", kept[i]["at"])
		require.NoError(t, err)
		require.WithinDuration(t, time.Now(), at, time.Minute)
		require.Equal(t, map[string]string{"channel": channel, "ref": ref(1), "at": kept[i]["at"]}, kept[i])
	}

	// Only the task has them: no worker, message, run, command or audit does.
	raw, _ := json.Marshal(c.begun()["A"].args)
	require.NotContains(t, string(raw), ref(1))
	for _, table := range []string{"items", "mm_device_commands", "mm_operator_audit"} {
		rows, err := c.app.FindAllRecords(table)
		require.NoError(t, err)
		for _, r := range rows {
			if r.Id != task {
				raw, _ := json.Marshal(r)
				require.NotContains(t, string(raw), "ref_", table)
			}
		}
	}

	// A task that goes on adds to them, and keeps them when nothing is said.
	c.call("start_workers", map[string]any{"task": task, "sources": []any{source("gmail", 2)}})
	c.call("start_workers", map[string]any{"task": task, "max_parallel": 2})
	require.Len(t, c.sources(task), 3)
	for i := range 4 {
		more := []any{}
		for n := range 20 {
			more = append(more, source("gmail", 100+20*i+n))
		}
		c.call("start_workers", map[string]any{"task": task, "sources": more})
	}
	more := []any{}
	for n := range 18 {
		more = append(more, source("gmail", 900+n))
	}
	require.Equal(t, "rate_limited", c.refuses("start_workers", map[string]any{"task": task, "sources": more}))
	require.Len(t, c.sources(task), 83)
}

// Whatever is no source is refused before anything is stored, and the refusal
// does not repeat it.
func TestWorkersSourcesRefused(t *testing.T) {
	c := newWorkCase(t)
	before := c.rows(t)
	many := []any{}
	for n := range 21 {
		many = append(many, source("gmail", n))
	}
	secret := "5511987654321"
	for name, sources := range map[string]any{
		"no list":             source("gmail", 1),
		"text":                []any{ref(1)},
		"another channel":     []any{source("telegram", 1)},
		"channel in capitals": []any{source("WhatsApp", 1)},
		"no channel":          []any{map[string]any{"ref": ref(1)}},
		"no ref":              []any{map[string]any{"channel": "gmail"}},
		"null ref":            []any{map[string]any{"channel": "gmail", "ref": nil}},
		"a number":            []any{map[string]any{"channel": "whatsapp", "ref": secret}},
		"a number as JSON":    []any{map[string]any{"channel": "whatsapp", "ref": 5511987654321}},
		"an address":          []any{map[string]any{"channel": "gmail", "ref": secret + "@example.com"}},
		"a chat id":           []any{map[string]any{"channel": "whatsapp", "ref": secret + "@s.whatsapp.net"}},
		"a longer ref":        []any{map[string]any{"channel": "gmail", "ref": ref(1) + "0"}},
		"text after a ref":    []any{map[string]any{"channel": "gmail", "ref": ref(1) + "\n" + secret}},
		"a line after a ref":  []any{map[string]any{"channel": "gmail", "ref": ref(1) + "\n"}},
		"capitals":            []any{map[string]any{"channel": "gmail", "ref": strings.ToUpper(ref(10))}},
		"another key":         []any{map[string]any{"channel": "gmail", "ref": ref(1), "name": secret}},
		"one bad of two":      []any{source("gmail", 1), map[string]any{"channel": "gmail", "ref": secret}},
		"too many":            many,
	} {
		f := c.toolFailure(t, c.credential, "start_workers", map[string]any{"session_id": c.chat, "project": "mainframe", "goal": "Look", "workers": []any{reads("A")}, "sources": sources})
		require.Equal(t, []any{"invalid_request", "sources"}, []any{f["code"], f["field"]}, name)
		raw, _ := json.Marshal(f)
		require.NotContains(t, string(raw), secret, name)
	}
	require.Equal(t, before, c.rows(t))
}

// An mm that knows no sources gets the answer it got before, and one with
// sources gets the same.
func TestWorkersSourcesChangeNoAnswer(t *testing.T) {
	c := newWorkCase(t)
	args := map[string]any{"project": "mainframe", "title": "Totals", "goal": "The totals are right", "workers": []any{reads("A")}}
	old := c.call("start_workers", args)
	require.Equal(t, "0", c.text("SELECT CAST(json_type(data, '$.sources') IS NOT NULL AS TEXT) FROM items WHERE id = '"+old["task"].(string)+"'"))
	args["sources"] = []any{source("whatsapp", 1)}
	now := c.call("start_workers", args)
	require.NotEqual(t, old["task"], now["task"])
	for _, out := range []map[string]any{old, now} {
		delete(out, "task")
		for _, w := range out["workers"].([]any) {
			delete(w.(map[string]any), "id")
		}
	}
	require.Equal(t, old, now)
	empty := c.call("start_workers", map[string]any{"project": "mainframe", "goal": "Look", "workers": []any{reads("B")}, "sources": []any{}})
	require.Empty(t, c.sources(empty["task"].(string)))
}
