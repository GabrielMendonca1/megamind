//go:build testing

package megamind_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

func eventFeed(t *testing.T, a *omniTestAPI, token string, params map[string]any) map[string]any {
	t.Helper()
	number := func(k string) (n int64) {
		switch v := params[k].(type) {
		case float64:
			return int64(v)
		case int:
			return int64(v)
		case int64:
			return v
		}
		return 0
	}
	q := megamind.EventQuery{Limit: int(number("limit")), Wait: time.Duration(number("wait")) * time.Second, MinAt: number("min_at")}
	if params["after"] != nil {
		after := number("after")
		q.After = &after
	}
	page, err := megamind.EventFeedForTest(a.app, token, q)
	require.NoError(t, err)
	raw, err := json.Marshal(page)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func eventKinds(result map[string]any) []string {
	out := []string{}
	for _, e := range result["events"].([]any) {
		ev := e.(map[string]any)
		data := ev["data"].(map[string]any)
		label := ev["kind"].(string)
		if s, ok := data["state"].(string); ok {
			label += ":" + s
		}
		if k, ok := data["kind"].(string); ok {
			label += ":" + k
		}
		out = append(out, label)
	}
	return out
}

func TestEventLogFeedVisibility(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	_, _, enzo := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	g, hidden, e := omniUUIDn(601), omniUUIDn(602), omniUUIDn(603)

	// null cursor: start from now, no events.
	start := eventFeed(t, a, enzo, map[string]any{"after": nil})
	require.Empty(t, start["events"])
	cursor := start["cursor"]

	matrixSession(t, a, gabriel, g, "x", map[string]any{"idle": false})
	matrixSession(t, a, gabriel, hidden, "x", map[string]any{"idle": false, "hidden": true})
	matrixSession(t, a, enzo, e, "x", nil)
	matrixSession(t, a, gabriel, g, "x", map[string]any{"idle": true})
	matrixSession(t, a, gabriel, hidden, "x", map[string]any{"idle": true})

	// The partner sees Gabriel's company session open and finish its turn,
	// never the personal (hidden) one, and no note/cwd/last_prompt.
	got := eventFeed(t, a, enzo, map[string]any{"after": cursor})
	require.Equal(t, []string{"session.status:opened", "session.status:opened", "session.turn_finished:idle"}, eventKinds(got))
	for _, ev := range got["events"].([]any) {
		data := ev.(map[string]any)["data"].(map[string]any)
		require.NotEqual(t, hidden, data["session_id"])
		require.NotContains(t, data, "last_prompt")
		require.NotContains(t, data, "note")
		require.NotContains(t, data, "cwd")
	}
	// The owner sees both.
	mine := eventFeed(t, a, gabriel, map[string]any{"after": cursor})
	require.Len(t, mine["events"], 5)

	// Inbox: a DM and an ask to Enzo reach only Enzo.
	cursor = got["cursor"]
	gCursor := mine["cursor"]
	a.v8(t, gabriel, "send_message", map[string]any{"session_id": g, "to": "@enzo", "body": "oi"})
	enzoID := matrixUserID(t, a, "enzo@example.com")
	ask := a.tool(t, gabriel, "delegate_task", map[string]any{"session_id": g, "to": "actor:pb:" + enzoID, "project": "x", "title": "Revisar PR", "body": "?", "request_id": requestIDTwo})
	got = eventFeed(t, a, enzo, map[string]any{"after": cursor})
	require.Equal(t, []string{"inbox.message:direct", "inbox.message:request"}, eventKinds(got))
	last := got["events"].([]any)[1].(map[string]any)["data"].(map[string]any)
	require.Equal(t, "Revisar PR", last["title"])
	require.Equal(t, ask["id"], last["id"])
	require.NotContains(t, last, "body")
	require.Empty(t, eventFeed(t, a, gabriel, map[string]any{"after": gCursor})["events"])

	// Request status: both sides.
	gCursor = eventFeed(t, a, gabriel, map[string]any{"after": gCursor})["cursor"]
	a.tool(t, enzo, "reply_request", map[string]any{"session_id": e, "id": ask["id"], "status": "accepted"})
	require.Equal(t, []string{"request.updated"}, eventKinds(eventFeed(t, a, gabriel, map[string]any{"after": gCursor})))

	// Limit and order: one at a time, in order, with more.
	page := eventFeed(t, a, enzo, map[string]any{"after": cursor, "limit": 1})
	require.Equal(t, []string{"inbox.message:direct"}, eventKinds(page))
	require.Equal(t, true, page["more"])
	page = eventFeed(t, a, enzo, map[string]any{"after": page["cursor"], "limit": 1})
	require.Equal(t, []string{"inbox.message:request"}, eventKinds(page))
}

func TestEventLogRetentionAndWait(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	g := omniUUIDn(611)
	start := eventFeed(t, a, gabriel, map[string]any{"after": nil})["cursor"].(float64)
	matrixSession(t, a, gabriel, g, "x", map[string]any{"idle": false})
	// Old cursor behind pruned rows: truncated, resumes at the retained floor.
	_, err := a.app.DB().NewQuery(`DELETE FROM events`).Execute()
	require.NoError(t, err)
	got := eventFeed(t, a, gabriel, map[string]any{"after": start})
	require.Equal(t, true, got["truncated"])
	require.Empty(t, got["events"])

	// min_at past an event: skipped and truncated.
	cur := got["cursor"]
	matrixSession(t, a, gabriel, g, "x", map[string]any{"idle": true})
	got = eventFeed(t, a, gabriel, map[string]any{"after": cur, "min_at": time.Now().Add(time.Minute).UnixMilli()})
	require.Equal(t, true, got["truncated"])
	require.Empty(t, got["events"])

	// wait: a held read returns as soon as an event lands.
	cur = got["cursor"]
	hellos := make(chan struct{})
	t.Cleanup(func() { <-hellos })
	go func() {
		defer close(hellos)
		// lint:testclock the call is waiting by now; one that is not yet still gets its answer
		time.Sleep(300 * time.Millisecond)
		matrixSession(t, a, gabriel, g, "x", map[string]any{"idle": false})
		matrixSession(t, a, gabriel, g, "x", map[string]any{"idle": true})
	}()
	began := time.Now()
	got = eventFeed(t, a, gabriel, map[string]any{"after": cur, "wait": 10})
	require.Less(t, time.Since(began), 5*time.Second)
	require.Equal(t, []string{"session.turn_finished:idle"}, eventKinds(got))
}

func TestEventLogSweepMarksStalledAndResumed(t *testing.T) {
	strictAddressing(t)
	a := newOmniTestAPI(t)
	gabriel, _ := a.enroll(t)
	g := omniUUIDn(621)
	matrixSession(t, a, gabriel, g, "x", map[string]any{"idle": false})
	cur := eventFeed(t, a, gabriel, map[string]any{"after": nil})["cursor"]
	_, err := a.app.DB().NewQuery(`UPDATE mm_agents SET last_seen = {:at} WHERE session_id = {:s}`).
		Bind(dbx.Params{"at": time.Now().Add(-5 * time.Minute).UTC().Format("2006-01-02 15:04:05.000Z"), "s": g}).Execute()
	require.NoError(t, err)
	megamindEventSweep(a)
	megamindEventSweep(a) // idempotent
	got := eventFeed(t, a, gabriel, map[string]any{"after": cur})
	require.Equal(t, []string{"session.status:stalled"}, eventKinds(got))
	matrixSession(t, a, gabriel, g, "x", map[string]any{"idle": false})
	require.Equal(t, []string{"session.status:resumed"}, eventKinds(eventFeed(t, a, gabriel, map[string]any{"after": got["cursor"]})))
}

func megamindEventSweep(a *omniTestAPI) { megamind.EventLogSweepForTest(a.app) }

func TestEventLogSpacePostsAndTasks(t *testing.T) {
	a, owner, member, outsider, sp1, _ := spaceSessionsFixture(t)
	start := func(tok string) any { return eventFeed(t, a, tok, map[string]any{"after": nil})["cursor"] }
	co, cm, cx := start(owner), start(member), start(outsider)
	omniJSON(t, a.request("POST", "/api/omni/person/messages", owner, map[string]any{"to": "space:" + sp1, "body": "post no space"}), 200)
	for tok, cur := range map[string]any{owner: co, member: cm} {
		got := eventFeed(t, a, tok, map[string]any{"after": cur})
		require.Equal(t, []string{"space.post"}, eventKinds(got))
		data := got["events"].([]any)[0].(map[string]any)["data"].(map[string]any)
		require.Equal(t, sp1, data["space_id"])
		require.NotContains(t, data, "body")
	}
	require.Empty(t, eventFeed(t, a, outsider, map[string]any{"after": cx})["events"], "a non-member sees no post")
}
