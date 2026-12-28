//go:build testing

package megamind_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// leads are the sessions Megamind asks for now to go on with a task.
func (c *workCase) leads() (prompts []string) {
	c.t.Helper()
	c.sweep(time.Now())
	for _, v := range omniJSON(c.t, c.request("GET", operatorCommands, c.credential, nil), 200)["items"].([]any) {
		cmd := v.(map[string]any)
		if prompt, _ := cmd["args"].(map[string]any)["prompt"].(string); prompt != "" {
			prompts = append(prompts, prompt)
			require.Equal(c.t, 204, c.request("POST", operatorCommands+"/"+cmd["id"].(string)+"/result", c.credential, map[string]any{"ok": true}).Code)
		}
	}
	return prompts
}

// away: the terminal was closed and the workers ended that long ago.
func (c *workCase) away(task string, ago time.Duration) {
	c.t.Helper()
	at := time.Now().Add(-ago).UTC().Format("2006-01-02 15:04:05.000Z")
	for _, q := range []string{
		"UPDATE mm_agents SET closed = 1, last_seen = '" + at + "' WHERE session_id = '" + c.chat + "'",
		"UPDATE items SET data = json_set(data, '$.ended_at', '" + at + "') WHERE id = '" + task + "' AND json_extract(data, '$.ended_at') IS NOT NULL",
	} {
		_, err := c.app.DB().NewQuery(q).Execute()
		require.NoError(c.t, err)
	}
}

// With the terminal closed the next step is taken all the same, once.
func TestLeadGoesOn(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(reads("Rounding"), reads("Invoices"))
	runs := c.begun()
	c.reports(runs["Rounding"], "done", teamReport, "seen", 0)
	c.away(task, 5*time.Minute)
	require.Empty(t, c.leads(), "one still works")
	c.reports(runs["Invoices"], "done", teamReport, "seen", 0)
	require.Empty(t, c.leads(), "it only just ended")
	c.away(task, 5*time.Minute)
	got := c.leads()
	require.Len(t, got, 1)
	require.Contains(t, got[0], task)
	require.Empty(t, c.leads(), "the same step twice")

	// The session that was opened goes on, and is closed in its turn.
	c.chat = "0b4b2d4e-0d5c-4b51-9f0f-0a4b5a0c1d2e"
	c.hello(c.chat)
	c.call("start_workers", map[string]any{"task": task, "workers": []any{changes("Fix")}})
	fix := c.begun()["Fix"]
	c.away(task, 5*time.Minute)
	require.Empty(t, c.leads())
	c.reports(fix, "failed", teamReport, "seen", 0)
	c.away(task, 5*time.Minute)
	require.Len(t, c.leads(), 1)
	c.away(task, 4*time.Minute)
	c.call("end_workers", map[string]any{"task": task, "status": "failed", "result": "It did not work"})
	require.Empty(t, c.leads(), "the task is over")
}

func TestLeadNeedsPermission(t *testing.T) {
	for name, change := range map[string]string{
		"session control off": "UPDATE mm_devices SET operator_off = 1",
		"paused":              "UPDATE items SET data = json_set(data, '$.paused', json('true')) WHERE json_extract(data, '$.workers') = 1",
		"open terminal":       "UPDATE mm_agents SET closed = 0, last_seen = strftime('%Y-%m-%d %H:%M:%fZ', 'now')",
		"enough":              "UPDATE items SET data = json_set(data, '$.leads', 10) WHERE json_extract(data, '$.workers') = 1",
	} {
		t.Run(name, func(t *testing.T) {
			c := newWorkCase(t)
			task := c.start(reads("Rounding"))
			c.reports(c.begun()["Rounding"], "done", teamReport, "seen", 0)
			c.away(task, 5*time.Minute)
			_, err := c.app.DB().NewQuery(change).Execute()
			require.NoError(t, err)
			require.Empty(t, c.leads())
		})
	}
}

// A second review looks at what the first refused, not for something new.
func TestSecondReviewIsNarrow(t *testing.T) {
	c := newWorkCase(t)
	c.start(changes("Fix"))
	report := func(kind, status, text string) string {
		r := c.begun()["Fix"]
		require.Equal(t, kind, r.args["run"])
		c.reports(r, status, text, "seen", 0, "commit", teamCommit, "branch", "team/x", "model", map[string]string{"work": teamWorker, "review": teamReviewer}[kind])
		return fmt.Sprint(r.args["prompt"])
	}
	report("work", "done", teamReport)
	require.NotContains(t, report("review", "failed", "Half a cent is lost"), "refused_before")
	require.Contains(t, report("work", "done", teamReport), "Half a cent is lost")
	second := report("review", "done", "It holds")
	require.Contains(t, second, "<refused_before>")
	require.Contains(t, second, "Half a cent is lost")
	require.Contains(t, second, "since commit "+teamCommit)
}

// A reviewer that is away hands the work back, and does not hold the project.
func TestModelAwayEndsWorker(t *testing.T) {
	c := newWorkCase(t)
	task := c.start(changes("Fix"))
	c.reports(c.begun()["Fix"], "done", teamReport, "seen", 0, "commit", teamCommit, "branch", "team/x")
	for i := range 3 {
		if i > 0 {
			c.reviewSQL("UPDATE items SET data = json_remove(data, '$.next_at') WHERE json_extract(data, '$.access') = 'change'")
			c.sweep(time.Now())
		}
		r := c.begun()["Fix"]
		require.Equal(t, "review", r.args["run"])
		c.says(r, 204, "ended_by", "error", "text", "429 spending cap")
	}
	worker := c.call("read_workers", map[string]any{"task": task})["workers"].([]any)[0].(map[string]any)
	require.Equal(t, "failed", worker["state"])
	require.Contains(t, worker["result"], teamCommit)
	require.Contains(t, c.told(), "spending cap")
	c.call("start_workers", map[string]any{"task": task, "workers": []any{changes("Take it over")}})
	require.Contains(t, c.begun(), "Take it over")
}
