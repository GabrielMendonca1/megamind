//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// boardFix is a company with Ana (posts), Bob and Rita, who only reads. Ana
// has a private project, "ana-secret".
type boardFix struct {
	*omniTestAPI
	t              *testing.T
	ana, bob, rita string // device credentials
	bobUser, rita_ *core.Record
}

func newBoard(t *testing.T) *boardFix {
	t.Helper()
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	f := &boardFix{omniTestAPI: a, t: t}
	f.ana, _ = a.enroll(t)
	f.bobUser, _, f.bob = omniChatPartner(t, a, "bob@example.com", "bob", "Bob laptop")
	f.rita_, _, f.rita = omniChatPartner(t, a, "rita@example.com", "rita", "Rita laptop")
	f.rita_.Set("role", "readonly")
	require.NoError(t, a.app.Save(f.rita_))
	require.NoError(t, megamind.EnsurePrivateRoomForTest(a.app, "ana-secret", a.user.Email()))
	return f
}

// session says hello for an idle Agent.
func (f *boardFix) session(token, label, project string) string {
	f.t.Helper()
	id := uuid.NewString()
	f.beat(token, id, label, project, true)
	return id
}

func (f *boardFix) beat(token, id, label, project string, idle bool) {
	f.t.Helper()
	args := map[string]any{"session_id": id, "label": label, "idle": idle, "project_id": project}
	if project == "" {
		args["project_id"] = nil
	}
	omniHello(f.t, f.omniTestAPI, token, args)
}

func (f *boardFix) get(token, path string, status int) map[string]any {
	f.t.Helper()
	return omniJSON(f.t, f.request("GET", "/api/omni/board"+path, token, nil), status)
}

func (f *boardFix) post(token string, body map[string]any) map[string]any {
	f.t.Helper()
	body["to"] = "board"
	return omniJSON(f.t, f.request("POST", "/api/omni/send", token, body), 200)
}

func (f *boardFix) task(token, title, project string) string {
	f.t.Helper()
	return f.post(token, map[string]any{"title": title, "body": "Do " + title, "ask": true, "project": project})["id"].(string)
}

func (f *boardFix) answer(token, id, status, result string) *httptest.ResponseRecorder {
	return f.request("POST", "/api/omni/me/requests/"+id+"/reply", token, map[string]any{"status": status, "result": result})
}

func (f *boardFix) reply(token, session, id, status, result string) map[string]any {
	f.t.Helper()
	args := map[string]any{"session_id": session, "id": id, "status": status}
	if result != "" {
		args["result"] = result
	}
	return f.tool(f.t, token, "reply_request", args)
}

func (f *boardFix) refused(token, session, id, status, result string) map[string]any {
	f.t.Helper()
	args := map[string]any{"session_id": session, "id": id, "status": status}
	if result != "" {
		args["result"] = result
	}
	return f.toolFailure(f.t, token, "reply_request", args)
}

func (f *boardFix) item(token, id string) map[string]any {
	f.t.Helper()
	return f.get(token, "/"+id, 200)["post"].(map[string]any)
}

func (f *boardFix) thread(token, id string) []map[string]any {
	f.t.Helper()
	return pageItems(map[string]any{"items": f.get(token, "/"+id, 200)["thread"]})
}

func (f *boardFix) ids(token, query string) []string {
	f.t.Helper()
	out := []string{}
	for _, item := range pageItems(f.get(token, query, 200)) {
		out = append(out, item["id"].(string))
	}
	return out
}

func (f *boardFix) exec(q string, p dbx.Params) {
	f.t.Helper()
	_, err := f.app.DB().NewQuery(q).Bind(p).Execute()
	require.NoError(f.t, err)
}

func boardDate(ago time.Duration) string {
	return time.Now().Add(-ago).UTC().Format("2006-01-02 15:04:05.000Z")
}

// silent stops the heartbeats of a session some time ago.
func (f *boardFix) silent(session string, ago time.Duration) {
	f.t.Helper()
	f.exec("UPDATE mm_agents SET last_seen = {:at} WHERE session_id = {:s}", dbx.Params{"at": boardDate(ago), "s": session})
}

func (f *boardFix) sweep() { megamind.BoardSweepForTest(f.app) }

// news are the bodies waiting for a session, without marking them read.
func (f *boardFix) news(token, session string) []string {
	f.t.Helper()
	out := []string{}
	for _, item := range pageItems(f.inbox(f.t, token, session)) {
		out = append(out, fmt.Sprint(item["body"]))
	}
	return out
}

func boardCode(t *testing.T, r *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	return omniJSON(t, r, status)["error"].(map[string]any)
}

var boardStamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`)

// The exact answers the Desktop reads.
func TestBoardShapes(t *testing.T) {
	f := newBoard(t)
	keys := func(m map[string]any) []string {
		out := []string{}
		for k := range m {
			out = append(out, k)
		}
		return out
	}
	posted := f.post(f.ana, map[string]any{"title": "Fix login", "body": "It loops", "ask": true, "project": "mainframe"})
	id := posted["id"].(string)
	item := posted["post"].(map[string]any)
	require.ElementsMatch(t, []string{"id", "kind", "title", "body", "project", "state", "by", "replies", "created_at", "updated_at"}, keys(item))
	require.Equal(t, []any{"task", "Fix login", "It loops", "mainframe", "open", 0.0}, []any{item["kind"], item["title"], item["body"], item["project"], item["state"], item["replies"]})
	require.Equal(t, map[string]any{"id": f.user.Id, "name": "omni-user", "session_label": ""}, item["by"])
	require.Regexp(t, boardStamp, item["created_at"])
	require.Regexp(t, boardStamp, item["updated_at"])
	require.Equal(t, item, f.item(f.bob, id))

	bobs := f.session(f.bob, "Bob at work", "mainframe")
	taken := f.reply(f.bob, bobs, id, "accepted", "")
	require.Equal(t, "accepted", taken["status"])
	require.Equal(t, "board", taken["to"])
	item = f.item(f.ana, id)
	require.Equal(t, "taken", item["state"])
	require.Equal(t, map[string]any{"id": f.bobUser.Id, "name": "bob", "session_id": bobs, "session_label": "Bob at work"}, item["taken_by"])
	f.reply(f.bob, bobs, id, "done", "PR 12")
	item = f.item(f.ana, id)
	require.Equal(t, []any{"done", "PR 12", "reported"}, []any{item["state"], item["result"], item["ended_by"]})

	// A note of an agent: by its owner, with the session's name; no state.
	note := f.tool(t, f.bob, "send_message", map[string]any{"session_id": bobs, "to": "board", "body": "The build needs Go 1.26"})
	require.Equal(t, map[string]any{"kind": "board", "label": "board"}, note["to"])
	item = f.item(f.ana, note["id"].(string))
	require.ElementsMatch(t, []string{"id", "kind", "title", "body", "project", "by", "replies", "created_at", "updated_at"}, keys(item))
	require.Equal(t, "note", item["kind"])
	require.Equal(t, map[string]any{"id": f.bobUser.Id, "name": "bob", "session_label": "Bob at work"}, item["by"])

	// A thread is oldest first.
	first := f.post(f.ana, map[string]any{"body": "why?", "reply_to": id})
	require.Equal(t, 1.0, first["post"].(map[string]any)["replies"])
	f.post(f.bob, map[string]any{"body": "because", "reply_to": first["id"]}) // an entry leads to its post
	thread := f.thread(f.ana, id)
	require.Len(t, thread, 2)
	require.ElementsMatch(t, []string{"id", "by", "body", "created_at"}, keys(thread[0]))
	require.Equal(t, []any{"why?", "because"}, []any{thread[0]["body"], thread[1]["body"]})
	require.Equal(t, 2.0, f.item(f.ana, id)["replies"])

	features := omniHello(t, f.omniTestAPI, f.bob, map[string]any{"session_id": bobs, "label": "Bob at work"})["features"]
	require.Contains(t, features, "company_board_v1")
}

// Filters, order by the last change, cursors and limits.
func TestBoardList(t *testing.T) {
	f := newBoard(t)
	s := f.session(f.ana, "Ana at work", "mainframe")
	f.tool(t, f.ana, "post_note", map[string]any{"session_id": s, "kind": "decision", "text": "We use postgres", "task": "db"})
	f.tool(t, f.ana, "claim_area", map[string]any{"session_id": s, "task": "api", "areas": []any{"server/"}})
	all := pageItems(f.get(f.bob, "", 200))
	require.Len(t, all, 1, "an old project note shows; the hub's claim note does not")
	old := all[0]
	require.Equal(t, []any{"decision", "db", "We use postgres", "mainframe"}, []any{old["kind"], old["title"], old["body"], old["project"]})
	require.Equal(t, old["created_at"], old["updated_at"])
	require.Equal(t, "Ana at work", old["by"].(map[string]any)["session_label"])

	open, taken, done, failed, cancelled := f.task(f.ana, "open", ""), f.task(f.ana, "taken", ""), f.task(f.ana, "done", "mainframe"), f.task(f.ana, "failed", ""), f.task(f.ana, "cancelled", "pi")
	omniJSON(t, f.answer(f.bob, taken, "accepted", ""), 200)
	omniJSON(t, f.answer(f.bob, done, "done", "ok"), 200)
	omniJSON(t, f.answer(f.bob, failed, "failed", "no"), 200)
	omniJSON(t, f.answer(f.ana, cancelled, "cancelled", ""), 200)
	require.Equal(t, []string{open}, f.ids(f.bob, "?state=open"))
	require.Equal(t, []string{taken}, f.ids(f.bob, "?state=taken"))
	require.ElementsMatch(t, []string{done, failed, cancelled}, f.ids(f.bob, "?state=done"))
	require.Equal(t, []string{old["id"].(string)}, f.ids(f.bob, "?state=note"))
	require.ElementsMatch(t, []string{done, old["id"].(string)}, f.ids(f.bob, "?project=mainframe"))
	require.Equal(t, []string{done}, f.ids(f.bob, "?project=mainframe&state=done"))

	// A comment brings its post to the top, also an old note.
	f.post(f.bob, map[string]any{"body": "which version?", "reply_to": old["id"]})
	first := pageItems(f.get(f.bob, "", 200))[0]
	require.Equal(t, old["id"], first["id"])
	require.Greater(t, first["updated_at"], first["created_at"])

	// Pages: every post once, newest first, also with equal times.
	f.exec("UPDATE items SET updated = {:at} WHERE id IN ({:a}, {:b}, {:c})", dbx.Params{"at": boardDate(time.Hour), "a": open, "b": done, "c": failed})
	seen, last, query := []string{}, "9", "?limit=2"
	for {
		page := f.get(f.bob, query, 200)
		for _, item := range pageItems(page) {
			seen = append(seen, item["id"].(string))
			require.LessOrEqual(t, item["updated_at"], last)
			last = item["updated_at"].(string)
		}
		if page["next_cursor"] == nil {
			break
		}
		query = "?limit=2&cursor=" + url.QueryEscape(page["next_cursor"].(string))
	}
	require.ElementsMatch(t, []string{open, taken, done, failed, cancelled, old["id"].(string)}, seen)

	for query, status := range map[string]int{"?limit=500": 200, "?limit=0": 400, "?limit=x": 400, "?state=lost": 400, "?cursor=zzz": 400, "?project=nothing": 404} {
		require.Equal(t, status, f.request("GET", "/api/omni/board"+query, f.bob, nil).Code, query)
	}
	require.Equal(t, 404, f.request("GET", "/api/omni/board/aaaaaaaaaaaaaaa", f.bob, nil).Code)
	require.Equal(t, 401, f.request("GET", "/api/omni/board", "", nil).Code)
}

// A page of the largest texts still fits the 1 MiB mm forwards.
func TestBoardPageFits(t *testing.T) {
	f := newBoard(t)
	body := strings.Repeat("<", 8192) // six bytes each in JSON
	var ids []string
	for i := range 26 {
		ids = append(ids, f.post(f.ana, map[string]any{"body": body, "title": fmt.Sprint(i)})["id"].(string))
	}
	r := f.request("GET", "/api/omni/board?limit=50", f.bob, nil)
	page := omniJSON(t, r, 200)
	require.Less(t, r.Body.Len(), 1<<20)
	require.NotNil(t, page["next_cursor"])
	seen := f.ids(f.bob, "?limit=50")
	seen = append(seen, f.ids(f.bob, "?limit=50&cursor="+page["next_cursor"].(string))...)
	require.ElementsMatch(t, ids, seen)

	// A thread that long keeps its newest entries, and says so.
	f.exec("UPDATE items SET created = {:at}", dbx.Params{"at": boardDate(time.Hour)}) // the limit of posts per minute
	for i := range 20 {
		f.post(f.bob, map[string]any{"body": fmt.Sprint(i, body[:8180]), "reply_to": ids[0]})
	}
	r = f.request("GET", "/api/omni/board/"+ids[0], f.ana, nil)
	require.Less(t, r.Body.Len(), 1<<20)
	out := omniJSON(t, r, 200)
	require.Equal(t, true, out["thread_truncated"])
	thread := pageItems(map[string]any{"items": out["thread"]})
	require.Equal(t, "19<", thread[len(thread)-1]["body"].(string)[:3])
	require.Equal(t, 20.0, out["post"].(map[string]any)["replies"])
}

// A retry writes nothing twice; the same id for something else is refused.
func TestBoardSendRetryAndRefusals(t *testing.T) {
	f := newBoard(t)
	id := uuid.NewString()
	one := f.post(f.ana, map[string]any{"body": "note", "request_id": id})
	two := f.post(f.ana, map[string]any{"body": "note", "request_id": id})
	require.Equal(t, one["id"], two["id"])
	require.Equal(t, []any{false, true}, []any{one["replayed"], two["replayed"]})
	key := uuid.NewString()
	c1 := f.post(f.bob, map[string]any{"body": "me too", "reply_to": one["id"], "request_id": key})
	c2 := f.post(f.bob, map[string]any{"body": "me too", "reply_to": one["id"], "request_id": key})
	require.Equal(t, c1["id"], c2["id"])
	require.Equal(t, one["id"], c2["post"].(map[string]any)["id"])
	require.Len(t, f.thread(f.ana, one["id"].(string)), 1)
	// Another person may use the same id.
	require.NotEqual(t, one["id"], f.post(f.bob, map[string]any{"body": "note", "request_id": id})["id"])

	send := func(token string, body any) *httptest.ResponseRecorder {
		return f.request("POST", "/api/omni/send", token, body)
	}
	for name, body := range map[string]map[string]any{
		"another address": {"to": "@bob", "body": "x"},
		"no body":         {"to": "board"},
		"long body":       {"to": "board", "body": strings.Repeat("x", 8193)},
		"long title":      {"to": "board", "body": "x", "title": strings.Repeat("x", 201)},
		"unknown field":   {"to": "board", "body": "x", "person": "bob"},
		"task as reply":   {"to": "board", "body": "x", "ask": true, "reply_to": one["id"]},
		"bad request id":  {"to": "board", "body": "x", "request_id": "1"},
	} {
		require.Equal(t, 400, send(f.ana, body).Code, name)
	}
	require.Equal(t, 400, send(f.ana, "{").Code)
	require.Equal(t, 400, send(f.ana, `{"to":"board","body":"x"} {}`).Code)
	require.Equal(t, "not_found", boardCode(t, send(f.ana, map[string]any{"to": "board", "body": "x", "project": "nothing"}), 404)["code"])
	require.Equal(t, "not_found", boardCode(t, send(f.ana, map[string]any{"to": "board", "body": "x", "reply_to": "aaaaaaaaaaaaaaa"}), 404)["code"])
	require.Equal(t, "secret_detected", boardCode(t, send(f.ana, map[string]any{"to": "board", "body": "key AKIAIOSFODNN7EXAMPLE ghp_" + strings.Repeat("a1B2", 9)}), 400)["code"])
	require.Equal(t, 401, send("", map[string]any{"to": "board", "body": "x"}).Code)
}

// Nobody but Ana reads a post of her private project, by any way.
func TestBoardProjectVisibility(t *testing.T) {
	f := newBoard(t)
	const word = "zanzibar"
	anas := f.session(f.ana, "Ana at work", "ana-secret")
	bobs := f.session(f.bob, "Bob at work", "")
	upload := f.multipart(t, "/api/omni/send", f.ana, map[string]string{"args": `{"to":"board","title":"` + word + `","body":"` + word + ` task","ask":true,"project":"ana-secret"}`},
		[]omniUploadFile{{field: "attachments", name: "plan.txt", mime: "text/plain", data: []byte(word)}})
	id := omniJSON(t, upload, 200)["id"].(string)
	note := f.tool(t, f.ana, "send_message", map[string]any{"session_id": anas, "to": "board", "body": word + " note", "project": "ana-secret"})["id"].(string)
	f.tool(t, f.ana, "post_note", map[string]any{"session_id": anas, "kind": "note", "text": word + " old note", "project": "ana-secret"})
	comment := f.post(f.ana, map[string]any{"body": word + " comment", "reply_to": id})["id"].(string)
	fromSession := f.tool(t, f.ana, "delegate_task", map[string]any{"session_id": anas, "to": "board", "title": word + " two", "body": word, "project": "ana-secret"})["id"].(string)
	f.reply(f.ana, anas, id, "accepted", "")
	f.reply(f.ana, anas, id, "done", word+" result")

	// The words are there for Ana, everywhere below.
	reads := func(token, session string) map[string]string {
		out := map[string]string{
			"list": f.request("GET", "/api/omni/board?limit=50", token, nil).Body.String(),
			"done": f.request("GET", "/api/omni/board?state=done", token, nil).Body.String(),
		}
		for name, call := range map[string]struct {
			tool string
			args map[string]any
		}{
			"read_board": {"read_board", map[string]any{}},
			"search":     {"search_workspace", map[string]any{"query": word}},
			"history":    {"read_session", map[string]any{"session": anas, "view": "history"}},
		} {
			call.args["session_id"] = session
			out[name] = f.mcpCall(token, call.tool, call.args).Body.String()
		}
		return out
	}
	for name, text := range reads(f.ana, anas) {
		require.Contains(t, text, word, name)
	}
	for name, text := range reads(f.bob, bobs) {
		require.NotContains(t, text, word, name)
		if name != "history" { // it names the project of the session, as before
			require.NotContains(t, text, "ana-secret", name)
		}
	}
	require.Equal(t, 200, f.request("GET", "/api/omni/requests/"+id+"/attachments/plan.txt", f.ana, nil).Code)
	file := map[string]any{"name": "plan.txt", "size": float64(len(word)), "mime": "text/plain"}
	require.Equal(t, []any{file}, f.item(f.ana, id)["attachments"])

	missing := "aaaaaaaaaaaaaaa"
	for _, post := range []string{id, note, comment, fromSession} {
		// The same answer as for a post that does not exist.
		for _, path := range []string{"/api/omni/board/%s", "/api/omni/requests/%s/attachments/plan.txt", "/api/omni/messages/%s/attachments/plan.txt"} {
			hidden, none := f.request("GET", fmt.Sprintf(path, post), f.bob, nil), f.request("GET", fmt.Sprintf(path, missing), f.bob, nil)
			require.Equal(t, 404, hidden.Code, path)
			require.Equal(t, strings.ReplaceAll(none.Body.String(), missing, post), hidden.Body.String(), path)
		}
		require.NotEqual(t, 200, f.request("GET", "/api/omni/chat/"+post+"/attachments/plan.txt", f.bob, nil).Code)
		require.Equal(t, "not_found", f.toolError(t, f.bob, "read_board", map[string]any{"session_id": bobs, "post": post}))
		require.Equal(t, "not_found", f.sendError(t, f.bob, bobs, map[string]any{"to": "board", "body": "x", "reply_to": post}))
		require.Equal(t, 404, f.request("POST", "/api/omni/send", f.bob, map[string]any{"to": "board", "body": "x", "reply_to": post}).Code)
		require.Equal(t, "not_found", f.toolError(t, f.bob, "wait_for", map[string]any{"session_id": bobs, "ids": []any{post}, "timeout_s": 0}))
		require.Equal(t, "not_found", f.refused(f.bob, bobs, post, "accepted", "")["code"])
		require.Equal(t, 404, f.answer(f.bob, post, "accepted", "").Code)
		require.Equal(t, 404, f.answer(f.bob, post, "cancelled", "").Code)
	}
	require.Equal(t, 404, f.request("GET", "/api/omni/board?project=ana-secret", f.bob, nil).Code)
	require.Equal(t, "not_found", f.toolError(t, f.bob, "read_board", map[string]any{"session_id": bobs, "project": "ana-secret"}))
	require.Equal(t, 404, f.request("POST", "/api/omni/send", f.bob, map[string]any{"to": "board", "body": "x", "project": "ana-secret"}).Code)
	require.Equal(t, 0.0, f.tool(t, f.bob, "get_status", map[string]any{"session_id": bobs})["board"].(map[string]any)["open"])

	// A project that becomes private hides what was already there, also from
	// who posted it and who waits for it.
	bobPost := f.tool(t, f.bob, "delegate_task", map[string]any{"session_id": bobs, "to": "board", "title": "later " + word, "body": "x", "project": "pi"})["id"].(string)
	f.tool(t, f.bob, "wait_for", map[string]any{"session_id": bobs, "ids": []any{bobPost}, "timeout_s": 0})
	f.exec("UPDATE mm_projects SET private_owner = {:u} WHERE key = 'pi'", dbx.Params{"u": f.user.Id})
	require.Equal(t, 404, f.request("GET", "/api/omni/board/"+bobPost, f.bob, nil).Code)
	require.Equal(t, "not_found", f.toolError(t, f.bob, "wait_for", map[string]any{"session_id": bobs, "ids": []any{bobPost}, "timeout_s": 0}))
	for name, text := range reads(f.bob, bobs) {
		require.NotContains(t, text, word, name)
	}
	require.NotContains(t, mustJSON(t, f.tool(t, f.bob, "get_status", map[string]any{"session_id": bobs})), word)
	require.NotContains(t, f.mcpCall(f.bob, "read_session", map[string]any{"session_id": bobs, "session": bobs, "view": "history"}).Body.String(), word)
	omniJSON(t, f.answer(f.ana, bobPost, "done", word+" answer"), 200)
	require.Empty(t, f.news(f.bob, bobs), "no answer about a post he sees no more")
	zero := int64(0)
	feed, err := megamind.EventFeedForTest(f.app, f.bob, megamind.EventQuery{After: &zero})
	require.NoError(t, err)
	require.NotContains(t, mustJSON(t, feed), word)
}

// Read-only members read; who is not a member reaches nothing.
func TestBoardReadOnlyAndOutsiders(t *testing.T) {
	f := newBoard(t)
	id := f.task(f.ana, "paint", "")
	require.Equal(t, []string{id}, f.ids(f.rita, ""))
	require.Equal(t, "open", f.item(f.rita, id)["state"])
	require.Contains(t, mustJSON(t, f.tool(t, f.rita, "read_board", map[string]any{})), "paint")
	require.Equal(t, 403, f.request("POST", "/api/omni/send", f.rita, map[string]any{"to": "board", "body": "x"}).Code)
	require.Equal(t, 403, f.request("POST", "/api/omni/send", f.rita, map[string]any{"to": "board", "body": "x", "reply_to": id}).Code)
	for _, status := range []string{"accepted", "done", "cancelled"} {
		require.Equal(t, 403, f.answer(f.rita, id, status, "").Code, status)
	}
	require.Equal(t, "forbidden", f.toolError(t, f.rita, "send_message", map[string]any{"to": "board", "body": "x"}))
	require.Equal(t, "forbidden", f.toolError(t, f.rita, "reply_request", map[string]any{"id": id, "status": "accepted"}))
	require.Equal(t, "open", f.item(f.ana, id)["state"])

	setMember(t, f.omniTestAPI, f.bobUser, "creator", false)
	for _, path := range []string{"", "/" + id} {
		require.Equal(t, 401, f.request("GET", "/api/omni/board"+path, f.bob, nil).Code)
	}
	require.Equal(t, 401, f.request("POST", "/api/omni/send", f.bob, map[string]any{"to": "board", "body": "x"}).Code)
	require.Equal(t, 401, f.answer(f.bob, id, "accepted", "").Code)
}

// Of many who take at once, sessions of one person or of two, or people in the
// App, one has the task and the others learn who.
func TestBoardTakeRace(t *testing.T) {
	f := newBoard(t)
	race := func(tries []func(id string) string) {
		t.Helper()
		id := f.task(f.ana, "race", "")
		got := make([]string, len(tries))
		var wg sync.WaitGroup
		for i, try := range tries {
			wg.Go(func() { got[i] = try(id) })
		}
		wg.Wait()
		won := 0
		for _, body := range got {
			if !strings.Contains(body, "already_taken") {
				won++
				require.Contains(t, body, "accepted")
			}
		}
		require.Equal(t, 1, won, got)
		require.Equal(t, "taken", f.item(f.ana, id)["state"])
	}
	sessions, people := []func(string) string{}, []func(string) string{}
	_, _, caio := omniChatPartner(t, f.omniTestAPI, "caio@example.com", "caio", "Caio laptop")
	for _, token := range []string{f.ana, f.bob, caio} {
		people = append(people, func(id string) string { return f.answer(token, id, "accepted", "").Body.String() })
		for i := range 3 {
			session := f.session(token, fmt.Sprintf("Session number %d", i), "")
			sessions = append(sessions, func(id string) string {
				return f.mcpCall(token, "reply_request", map[string]any{"session_id": session, "id": id, "status": "accepted"}).Body.String()
			})
		}
	}
	for range 5 {
		race(sessions)
		race(people)
	}
}

func TestBoardAlreadyTaken(t *testing.T) {
	f := newBoard(t)
	one, two, bobs := f.session(f.ana, "Ana number one", ""), f.session(f.ana, "Ana number two", ""), f.session(f.bob, "Bob at work", "")
	id := f.task(f.ana, "mine", "")
	f.reply(f.bob, bobs, id, "accepted", "")
	f.reply(f.bob, bobs, id, "in_progress", "") // the taker may repeat itself
	taker := map[string]any{"id": f.bobUser.Id, "name": "bob", "session_id": bobs, "session_label": "Bob at work"}
	e := boardCode(t, f.answer(f.ana, id, "accepted", ""), 409)
	require.Equal(t, []any{"already_taken", "bob / Bob at work already has this task.", taker}, []any{e["code"], e["message"], e["taken_by"]})
	for _, status := range []string{"accepted", "in_progress", "done", "failed"} {
		e = f.refused(f.ana, one, id, status, "x")
		require.Equal(t, []any{"already_taken", taker}, []any{e["code"], e["taken_by"]}, status)
	}
	f.reply(f.bob, bobs, id, "done", "ok")
	require.Equal(t, "conflict", f.refused(f.ana, one, id, "accepted", "")["code"], "a finished task is not taken")
	require.Equal(t, "conflict", f.refused(f.bob, bobs, id, "failed", "no")["code"], "one final state")

	// A session of the same person does not take it from another.
	id = f.task(f.bob, "ours", "")
	f.reply(f.ana, one, id, "accepted", "")
	require.Equal(t, "already_taken", f.refused(f.ana, two, id, "accepted", "")["code"])
	require.Equal(t, "already_taken", f.refused(f.ana, two, id, "done", "x")["code"])
	// The person has what their session has; taking it again changes nothing.
	omniJSON(t, f.answer(f.ana, id, "accepted", ""), 200)
	require.Equal(t, one, f.item(f.ana, id)["taken_by"].(map[string]any)["session_id"])

	// What the person took in the App passes to the session they ask.
	id = f.task(f.bob, "handed", "")
	omniJSON(t, f.answer(f.ana, id, "accepted", ""), 200)
	require.Equal(t, map[string]any{"id": f.user.Id, "name": "omni-user", "session_id": "", "session_label": ""}, f.item(f.bob, id)["taken_by"])
	require.Equal(t, "already_taken", f.refused(f.bob, bobs, id, "accepted", "")["code"])
	f.reply(f.ana, two, id, "accepted", "")
	f.reply(f.ana, two, id, "done", "ok")
}

// The rules of the person's route: who ends and who cancels.
func TestBoardPersonAnswers(t *testing.T) {
	f := newBoard(t)
	bobs := f.session(f.bob, "Bob at work", "")
	_, _, caio := omniChatPartner(t, f.omniTestAPI, "caio@example.com", "caio", "Caio laptop")

	open := f.task(f.ana, "open", "")
	require.Equal(t, 403, f.answer(f.bob, open, "cancelled", "").Code, "only the poster cancels")
	require.Equal(t, 400, f.answer(f.ana, open, "cancelled", "why").Code, "a cancelled task has no result")
	require.Equal(t, 400, f.answer(f.bob, open, "declined", "").Code)
	out := omniJSON(t, f.answer(f.bob, open, "done", ""), 200) // ticked, without a text
	require.Equal(t, []any{"done", f.bobUser.Id}, []any{out["post"].(map[string]any)["state"], out["post"].(map[string]any)["taken_by"].(map[string]any)["id"]})
	require.Equal(t, 409, f.answer(f.ana, open, "cancelled", "").Code, "a finished task stays finished")

	taken := f.task(f.ana, "taken", "")
	f.reply(f.bob, bobs, taken, "accepted", "")
	require.Equal(t, "already_taken", boardCode(t, f.answer(caio, taken, "done", "mine"), 409)["code"])
	omniJSON(t, f.answer(f.bob, taken, "done", "by its taker's person"), 200)
	require.Equal(t, "", f.item(f.ana, taken)["taken_by"].(map[string]any)["session_id"], "the person ended it")
	require.Contains(t, strings.Join(f.news(f.bob, bobs), "\n"), "Stop working on it", "the session is told")

	byPoster := f.task(f.ana, "poster", "")
	f.reply(f.bob, bobs, byPoster, "accepted", "")
	omniJSON(t, f.answer(f.ana, byPoster, "failed", "not needed"), 200)

	gone := f.task(f.ana, "gone", "")
	f.take(t, f.bob, bobs)
	f.reply(f.bob, bobs, gone, "accepted", "")
	out = omniJSON(t, f.answer(f.ana, gone, "cancelled", ""), 200)
	require.Equal(t, "cancelled", out["post"].(map[string]any)["state"])
	require.NotContains(t, out["post"], "result")
	require.Contains(t, strings.Join(f.news(f.bob, bobs), "\n"), `"gone"`)
	require.Equal(t, "conflict", f.refused(f.bob, bobs, gone, "done", "late")["code"])

	// The same status on a request to a person: only its sender cancels.
	ask := omniJSON(t, f.request("POST", "/api/omni/person/requests", f.ana, map[string]any{"to": "@bob", "title": "Lunch?", "body": "Today"}), 200)["id"].(string)
	require.Equal(t, 403, f.answer(f.bob, ask, "cancelled", "").Code)
	require.Equal(t, "cancelled", omniJSON(t, f.answer(f.ana, ask, "cancelled", ""), 200)["status"])
	require.Equal(t, 409, f.answer(f.bob, ask, "done", "yes").Code)

	// The board is not in the list of requests that older apps read.
	for _, token := range []string{f.ana, f.bob} {
		list := omniJSON(t, f.request("GET", "/api/omni/me/requests?box=all", token, nil), 200)
		require.Len(t, list["items"], 1)
	}
}

// A taker without heartbeat, or who left, loses the task: the thread says so
// and a late answer needs a new take.
func TestBoardTakerGone(t *testing.T) {
	f := newBoard(t)
	bobs, other := f.session(f.bob, "Bob at work", ""), f.session(f.bob, "Bob elsewhere", "")
	id := f.task(f.ana, "slow", "")
	f.reply(f.bob, bobs, id, "accepted", "")
	f.silent(bobs, 9*time.Minute)
	f.sweep()
	require.Equal(t, "taken", f.item(f.ana, id)["state"], "9 minutes are not 10")
	f.silent(bobs, 11*time.Minute)
	f.sweep()
	item := f.item(f.ana, id)
	require.Equal(t, "open", item["state"])
	require.NotContains(t, item, "taken_by")
	require.Equal(t, 0.0, item["replies"], "a notice is not a reply")
	thread := f.thread(f.ana, id)
	require.Len(t, thread, 1)
	require.Equal(t, []any{"system", "Megamind"}, []any{thread[0]["kind"], thread[0]["by"].(map[string]any)["name"]})
	require.Contains(t, thread[0]["body"], "bob / Bob at work had no heartbeat for 10 minutes")
	f.sweep()
	require.Len(t, f.thread(f.ana, id), 1, "said once")

	late := f.refused(f.bob, bobs, id, "done", "late")
	require.Equal(t, "conflict", late["code"])
	require.Contains(t, late["hint"], "accepted")
	f.reply(f.bob, other, id, "accepted", "")
	require.Equal(t, "already_taken", f.refused(f.bob, bobs, id, "done", "late")["code"])
	require.Equal(t, other, f.item(f.ana, id)["taken_by"].(map[string]any)["session_id"])

	// Another takes a task whose taker is gone also before the sweep.
	f.silent(other, 11*time.Minute)
	f.reply(f.bob, bobs, id, "accepted", "")
	require.Len(t, f.thread(f.ana, id), 2)
	f.reply(f.bob, bobs, id, "done", "in time")
	f.silent(bobs, time.Hour)
	f.sweep()
	require.Equal(t, "done", f.item(f.ana, id)["state"], "a finished task stays")

	// Who left the company, as a person and with a session.
	person, session := f.task(f.ana, "person", ""), f.task(f.ana, "session", "")
	omniJSON(t, f.answer(f.bob, person, "accepted", ""), 200)
	f.beat(f.bob, bobs, "Bob at work", "", true)
	f.reply(f.bob, bobs, session, "accepted", "")
	f.sweep()
	require.Equal(t, "taken", f.item(f.ana, person)["state"], "a person has no heartbeat to lose")
	setMember(t, f.omniTestAPI, f.bobUser, "creator", false)
	f.sweep()
	for _, id := range []string{person, session} {
		require.Equal(t, "open", f.item(f.ana, id)["state"])
		require.Contains(t, f.thread(f.ana, id)[0]["body"], "left the company")
	}
}

// Who is told: the poster of the answer, the poster and the taker of a reply,
// nobody of a note, a take or a new task.
func TestBoardAttention(t *testing.T) {
	f := newBoard(t)
	poster, taker, idle, anas2 := f.session(f.ana, "Ana posts", ""), f.session(f.bob, "Bob takes", ""), f.session(f.bob, "Bob watches", ""), f.session(f.ana, "Ana watches", "pi")
	f.tool(t, f.ana, "send_message", map[string]any{"session_id": poster, "to": "board", "body": "just a note"})
	sent := f.tool(t, f.ana, "delegate_task", map[string]any{"session_id": poster, "to": "board", "title": "Review", "body": "Review it", "project": "mainframe"})
	require.Equal(t, []any{"sent", "board", "Review"}, []any{sent["state"], sent["to"], sent["title"]})
	id := sent["id"].(string)
	taken := f.reply(f.bob, taker, id, "accepted", "")
	require.Empty(t, taken["thread"])
	quiet := func(which ...string) {
		t.Helper()
		for _, s := range which {
			token := f.bob
			if s == poster || s == anas2 {
				token = f.ana
			}
			require.Empty(t, f.news(token, s))
		}
	}
	quiet(poster, taker, idle, anas2)

	// A reply of a third party reaches both, once.
	f.post(f.ana, map[string]any{"body": "look at line 3", "reply_to": id})
	quiet(idle, anas2)
	for _, who := range [][2]string{{f.ana, poster}, {f.bob, taker}} {
		token, session := who[0], who[1]
		items := pageItems(f.inbox(t, token, session))
		require.Len(t, items, 1)
		require.Contains(t, items[0]["body"], "look at line 3")
		require.Equal(t, []any{"person", "omni-user"}, []any{items[0]["author_kind"], items[0]["author_name"]})
		// Answering what arrived goes to the thread, whatever the address.
		if session == taker {
			out := f.tool(t, token, "send_message", map[string]any{"session_id": session, "to": "@omni-user", "body": "which file?", "reply_to": items[0]["id"]})
			require.Equal(t, id, out["post"])
		}
		f.take(t, token, session)
	}
	quiet(taker, idle, anas2)
	require.Len(t, f.take(t, f.ana, poster), 1)
	require.Len(t, f.thread(f.ana, id), 2)

	// The result goes to the poster's session, and wait_for returns it.
	f.reply(f.bob, taker, id, "done", "PR 7")
	quiet(taker, idle, anas2)
	items := pageItems(f.inbox(t, f.ana, poster))
	last := items[len(items)-1]
	require.Equal(t, []any{"reply", "PR 7", "bob"}, []any{last["kind"], last["body"], last["author_name"]})
	ready := f.tool(t, f.ana, "wait_for", map[string]any{"session_id": poster, "ids": []any{id}, "timeout_s": 0})["ready"].([]any)
	require.Equal(t, []any{"done", "PR 7"}, []any{ready[0].(map[string]any)["state"], ready[0].(map[string]any)["result"]})
	// No handoff repeats the result outside the board.
	require.Empty(t, f.tool(t, f.bob, "search_workspace", map[string]any{"session_id": taker, "query": "PR 7", "in": "handoffs"})["hits"])

	// A poster that ended is told nothing that would open a session.
	f.take(t, f.ana, poster)
	f.exec("UPDATE mm_agents SET closed = 1, last_seen = {:at} WHERE session_id = {:s}", dbx.Params{"at": boardDate(2 * time.Hour), "s": poster})
	f.post(f.bob, map[string]any{"body": "thanks", "reply_to": id})
	megamind.OmniRehomeForTest(f.app)
	var opens int
	require.NoError(t, f.app.DB().NewQuery("SELECT count(*) FROM mm_device_commands").Row(&opens))
	require.Zero(t, opens)
	quiet(anas2)
}

// Whoever takes a task gets its thread and the project's recent notes.
func TestBoardTakeBringsTheThread(t *testing.T) {
	f := newBoard(t)
	bobs := f.session(f.bob, "Bob at work", "mainframe")
	id := f.task(f.ana, "Port the build", "mainframe")
	f.post(f.ana, map[string]any{"body": "docker does not work here", "reply_to": id})
	f.post(f.ana, map[string]any{"body": "the cache is in /tmp", "project": "mainframe"})
	f.post(f.ana, map[string]any{"body": "about another project", "project": "pi"})
	taken := f.reply(f.bob, bobs, id, "accepted", "")
	require.Contains(t, mustJSON(t, taken["thread"]), "docker does not work here")
	require.Contains(t, mustJSON(t, taken["notes"]), "the cache is in /tmp")
	require.NotContains(t, mustJSON(t, taken["notes"]), "another project")
	// done needs the take, and a result.
	other := f.task(f.ana, "Other", "")
	require.Equal(t, "conflict", f.refused(f.bob, bobs, other, "done", "x")["code"])
	require.Equal(t, "invalid_request", f.refused(f.bob, bobs, id, "done", "")["code"])
	require.Equal(t, "invalid_request", f.refused(f.bob, bobs, id, "declined", "")["code"])
	require.Equal(t, "forbidden", f.refused(f.bob, bobs, id, "cancelled", "")["code"])
}

func TestBoardReadTool(t *testing.T) {
	f := newBoard(t)
	s := f.session(f.ana, "Ana at work", "mainframe")
	open, taken := f.task(f.ana, "open one", "mainframe"), f.task(f.ana, "taken one", "")
	bobs := f.session(f.bob, "Bob at work", "")
	f.reply(f.bob, bobs, taken, "accepted", "")
	f.post(f.ana, map[string]any{"body": strings.Repeat("n", 900)})
	f.tool(t, f.ana, "post_note", map[string]any{"session_id": s, "kind": "blocker", "text": "no key"})
	f.tool(t, f.ana, "claim_area", map[string]any{"session_id": s, "task": "api", "areas": []any{"server/"}})

	board := f.tool(t, f.ana, "read_board", map[string]any{"session_id": s})
	require.Len(t, board["open"], 1)
	require.Len(t, board["taken"], 1)
	require.Len(t, board["notes"], 2)
	require.Len(t, board["claims"], 1)
	require.Less(t, len(mustJSON(t, board["notes"])), 1500, "a list is brief")
	// A project's board keeps what it answered, and has its tasks.
	project := f.tool(t, f.ana, "read_board", map[string]any{"session_id": s, "project": "mainframe"})
	require.Equal(t, "mainframe", project["project"])
	require.Contains(t, mustJSON(t, project["board"]), "no key")
	require.Contains(t, mustJSON(t, project["board"]), "claims server/")
	require.Len(t, project["claims"], 1)
	require.Equal(t, open, project["open"].([]any)[0].(map[string]any)["id"])
	require.Empty(t, project["taken"])
	// A reply is not an entry of the project's board.
	f.post(f.ana, map[string]any{"body": "a comment", "reply_to": open})
	require.NotContains(t, mustJSON(t, f.tool(t, f.ana, "read_board", map[string]any{"session_id": s, "project": "mainframe"})["board"]), "a comment")
	thread := f.tool(t, f.ana, "read_board", map[string]any{"session_id": s, "post": open})
	require.Contains(t, mustJSON(t, thread["thread"]), "a comment")
	// A caller without session or project reads it too.
	require.Len(t, f.tool(t, f.bob, "read_board", map[string]any{})["open"], 1)
	require.Equal(t, map[string]any{"open": 1.0, "taken": 1.0}, f.tool(t, f.ana, "get_status", map[string]any{"session_id": s})["board"])
	require.Equal(t, "invalid_request", f.toolError(t, f.ana, "read_board", map[string]any{"session_id": s, "post": "x"}))
	hits := f.tool(t, f.bob, "search_workspace", map[string]any{"query": "open one", "in": "tasks"})["hits"].([]any)
	require.Len(t, hits, 1)
}

func (f *boardFix) offers(token, session string) []string {
	f.t.Helper()
	out := []string{}
	for _, item := range pageItems(f.inbox(f.t, token, session)) {
		if strings.Contains(fmt.Sprint(item["body"]), "Megamind offers it to you") {
			out = append(out, fmt.Sprint(item["body"]))
		}
	}
	return out
}

// passed: the session offered last had its minutes.
func (f *boardFix) passed(id string) {
	f.t.Helper()
	f.exec("UPDATE items SET data = json_set(data, '$.offered_at', {:at}) WHERE id = {:id}", dbx.Params{"at": boardDate(6 * time.Minute), "id": id})
}

// An open task is offered to one idle session at a time, of the person who
// posted it, in its project, each at most once.
func TestBoardOffers(t *testing.T) {
	f := newBoard(t)
	poster := f.session(f.ana, "Ana posts", "mainframe")
	one, two := f.session(f.ana, "Ana number one", "mainframe"), f.session(f.ana, "Ana number two", "mainframe")
	elsewhere, busy := f.session(f.ana, "Ana elsewhere", "pi"), uuid.NewString()
	f.beat(f.ana, busy, "Ana is busy", "mainframe", false)
	bobs := f.session(f.bob, "Bob is idle", "mainframe")
	omniHello(t, f.omniTestAPI, f.ana, map[string]any{"session_id": two, "label": "Ana number two", "idle": true, "last_input_at": time.Now().UTC().Format(time.RFC3339)})
	id := f.tool(t, f.ana, "delegate_task", map[string]any{"session_id": poster, "to": "board", "title": "Sweep the logs", "body": "Older than a year", "project": "mainframe"})["id"].(string)

	never := func() {
		t.Helper()
		require.Empty(t, f.offers(f.ana, poster), "never to who posted it")
		require.Empty(t, f.offers(f.ana, elsewhere), "never outside its project")
		require.Empty(t, f.offers(f.ana, busy), "never to a busy one")
		require.Empty(t, f.offers(f.bob, bobs), "never to another person")
	}
	never()
	text := f.offers(f.ana, one)
	require.Len(t, text, 1)
	for _, part := range []string{"company board", "omni-user / Ana posts", "Sweep the logs", "Older than a year", id, "not an approval", "deploys, publishing, spending, deleting data", "person's OK"} {
		require.Contains(t, text[0], part)
	}
	item := pageItems(f.inbox(t, f.ana, one))[0]
	require.Equal(t, "system", item["author_kind"], "not the owner's own words")
	require.NotEqual(t, false, item["wake"])
	require.Empty(t, f.offers(f.ana, two), "one at a time")
	f.sweep()
	require.Empty(t, f.offers(f.ana, two), "not before its minutes are over")

	f.passed(id)
	f.sweep()
	require.Empty(t, f.offers(f.ana, one), "what it did not read is taken back")
	require.Len(t, f.offers(f.ana, two), 1)
	never()
	f.take(t, f.ana, two)
	for range 3 {
		f.passed(id)
		f.sweep()
	}
	require.Empty(t, f.offers(f.ana, one), "never twice")
	require.Empty(t, f.offers(f.ana, two), "never twice")
	never()
	// It let one pass: no other task for an hour. Then it may be asked.
	next := f.task(f.ana, "Another", "mainframe")
	require.Empty(t, f.offers(f.ana, one))
	require.Empty(t, f.offers(f.ana, two))
	require.Len(t, f.offers(f.ana, poster), 1, "the poster of the other task may take this one")
	f.reply(f.ana, poster, next, "accepted", "")
	f.exec("UPDATE items SET created = {:at} WHERE kind = 'message'", dbx.Params{"at": boardDate(2 * time.Hour)})
	third := f.task(f.ana, "Third", "mainframe")
	require.Len(t, f.offers(f.ana, one), 1)

	// Taken by another, the offer goes away unread.
	f.reply(f.bob, bobs, third, "accepted", "")
	require.Empty(t, f.offers(f.ana, one))
	// A session with a task is not offered another; when it ends it is.
	f.reply(f.ana, one, id, "accepted", "")
	f.exec("UPDATE items SET created = {:at} WHERE kind = 'message'", dbx.Params{"at": boardDate(2 * time.Hour)})
	f.beat(f.ana, two, "Ana number two", "mainframe", false)
	f.beat(f.ana, poster, "Ana posts", "mainframe", false)
	fourth := f.task(f.ana, "Fourth", "mainframe")
	require.Empty(t, f.offers(f.ana, one))
	f.reply(f.ana, one, id, "done", "ok")
	f.sweep()
	require.Len(t, f.offers(f.ana, one), 1)
	require.Contains(t, f.offers(f.ana, one)[0], fourth)
}

// A task that nobody takes stops being offered, and a taker that vanished is
// not asked again.
func TestBoardOffersEnd(t *testing.T) {
	f := newBoard(t)
	sessions := []string{}
	for i := range 8 {
		sessions = append(sessions, f.session(f.ana, fmt.Sprintf("Ana number %d", i), ""))
	}
	id := f.task(f.ana, "Nobody wants it", "")
	f.reply(f.ana, sessions[7], id, "accepted", "")
	f.silent(sessions[7], 11*time.Minute)
	f.sweep()
	f.beat(f.ana, sessions[7], "Ana number 7", "", true)
	total := func() (n int) {
		require.NoError(t, f.app.DB().NewQuery("SELECT count(*) FROM items WHERE json_extract(data, '$.offer') = 1").Row(&n))
		return n
	}
	for range 12 {
		f.passed(id)
		f.sweep()
	}
	require.LessOrEqual(t, total(), 5)
	require.Greater(t, total(), 2)
	var again int
	require.NoError(t, f.app.DB().NewQuery("SELECT count(*) FROM items WHERE json_extract(data, '$.offer') = 1 AND to_session = {:s} AND created > {:at}").
		Bind(dbx.Params{"s": sessions[7], "at": boardDate(0)}).Row(&again))
	require.Zero(t, again)
	var most int
	require.NoError(t, f.app.DB().NewQuery("SELECT max(n) FROM (SELECT count(*) AS n FROM items WHERE json_extract(data, '$.offer') = 1 GROUP BY to_session)").Row(&most))
	require.Equal(t, 1, most)
}

// An owner of the company turns the offers off, for it or for a project.
func TestBoardOffersOff(t *testing.T) {
	f := newBoard(t)
	set := func(token string, body map[string]any) *httptest.ResponseRecorder {
		return f.request("PUT", "/api/omni/board/offers", token, body)
	}
	require.Equal(t, 403, set(f.ana, map[string]any{"enabled": false}).Code, "not an owner")
	setMember(t, f.omniTestAPI, f.user, "owner", true)
	require.Equal(t, 403, set(f.bob, map[string]any{"enabled": false}).Code)
	require.Equal(t, 403, set(f.rita, map[string]any{"enabled": false}).Code)
	require.Equal(t, 400, set(f.ana, map[string]any{}).Code)
	require.Equal(t, 404, set(f.ana, map[string]any{"project": "nothing", "enabled": false}).Code)

	main, pi := f.session(f.ana, "Ana at mainframe", "mainframe"), f.session(f.ana, "Ana at pi", "pi")
	require.Equal(t, map[string]any{"enabled": true, "off_projects": []any{"mainframe"}}, omniJSON(t, set(f.ana, map[string]any{"project": "mainframe", "enabled": false}), 200))
	f.task(f.ana, "In mainframe", "mainframe")
	require.Empty(t, f.offers(f.ana, main))
	f.task(f.ana, "Anywhere", "")
	require.Empty(t, f.offers(f.ana, main), "agents of that project are left alone")
	require.Len(t, f.offers(f.ana, pi), 1)

	require.Equal(t, false, omniJSON(t, set(f.ana, map[string]any{"enabled": false}), 200)["enabled"])
	third := f.session(f.ana, "Ana three", "pi")
	later := f.task(f.ana, "Off", "pi")
	f.sweep()
	require.Empty(t, f.offers(f.ana, third))
	omniJSON(t, set(f.ana, map[string]any{"enabled": true}), 200)
	out := omniJSON(t, set(f.ana, map[string]any{"project": "mainframe", "enabled": true}), 200)
	require.Equal(t, map[string]any{"enabled": true, "off_projects": []any{}}, out)
	f.sweep()
	require.Len(t, f.offers(f.ana, third), 1)
	require.Contains(t, f.offers(f.ana, third)[0], later)
}

// The event names the post and its project, and a private one reaches only
// who may see it. Replies and changes of state send it too.
func TestBoardEvents(t *testing.T) {
	f := newBoard(t)
	bobs := f.session(f.bob, "Bob at work", "")
	stream := omniOpenEventStream(t, f.omniTestAPI, f.bob, 20*time.Second)
	next := func() map[string]any {
		t.Helper()
		for {
			line, err := stream.ReadString('\n')
			require.NoError(t, err)
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok || !strings.Contains(data, `"board"`) {
				continue
			}
			var out map[string]any
			require.NoError(t, json.Unmarshal([]byte(data), &out))
			return out
		}
	}
	secret := f.task(f.ana, "secret", "ana-secret")
	omniJSON(t, f.answer(f.ana, secret, "done", ""), 200)
	id := f.task(f.ana, "seen", "mainframe")
	want := map[string]any{"kind": "board", "id": id, "project": "mainframe"}
	require.Equal(t, want, next(), "nothing of the private project came before")
	f.post(f.ana, map[string]any{"body": "reply", "reply_to": id})
	require.Equal(t, want, next())
	f.reply(f.bob, bobs, id, "accepted", "")
	require.Equal(t, want, next())
	f.reply(f.bob, bobs, id, "done", "ok")
	require.Equal(t, want, next())
	note := f.post(f.ana, map[string]any{"body": "for all"})["id"]
	require.Equal(t, map[string]any{"kind": "board", "id": note, "project": ""}, next())
	// Ana's own devices get the private ones.
	hers := omniOpenEventStream(t, f.omniTestAPI, f.ana, 20*time.Second)
	stream = hers
	secret = f.task(f.ana, "secret", "ana-secret")
	require.Equal(t, map[string]any{"kind": "board", "id": secret, "project": "ana-secret"}, next())
}

// An agent that follows the board hears of each change of a task once, with
// what it was before, and never of a project it does not see.
func TestBoardTaskEvents(t *testing.T) {
	f := newBoard(t)
	bobs := f.session(f.bob, "Bob at work", "")
	cursor := eventFeed(t, f.omniTestAPI, f.bob, map[string]any{"after": nil})["cursor"]
	moves := func(token string) []string {
		out := []string{}
		page := eventFeed(t, f.omniTestAPI, token, map[string]any{"after": cursor})
		for _, e := range page["events"].([]any) {
			if ev := e.(map[string]any); ev["kind"] == "task.updated" {
				d := ev["data"].(map[string]any)
				out = append(out, fmt.Sprint(d["title"], " ", d["previous_state"], ">", d["state"], " ", d["assignee_name"], " ", d["claim_session"], " ", d["room"]))
			}
		}
		return out
	}
	id := f.task(f.ana, "seen", "mainframe")
	f.task(f.ana, "secret", "ana-secret")
	f.post(f.ana, map[string]any{"body": "a note"})
	f.post(f.ana, map[string]any{"body": "a reply", "reply_to": id})
	require.Equal(t, []string{"seen <nil>>open <nil> <nil> mainframe"}, moves(f.bob))
	require.Len(t, moves(f.ana), 2, "her own private task too")
	f.reply(f.bob, bobs, id, "accepted", "")
	f.reply(f.bob, bobs, id, "in_progress", "")
	bob := f.item(f.ana, id)["taken_by"].(map[string]any)["name"]
	taken := fmt.Sprint("seen open>taken ", bob, " ", bobs, " mainframe")
	require.Equal(t, taken, strings.Join(moves(f.bob)[1:], "\n"), "taken once")
	f.silent(bobs, time.Hour)
	f.sweep()
	require.Equal(t, "seen taken>open <nil> <nil> mainframe", strings.Join(moves(f.ana)[3:], "\n"))
	f.beat(f.bob, bobs, "Bob at work", "", true)
	f.reply(f.bob, bobs, id, "accepted", "")
	f.reply(f.bob, bobs, id, "done", "ok")
	got := moves(f.bob)
	require.Equal(t, fmt.Sprint("seen taken>done ", bob, " ", bobs, " mainframe"), got[len(got)-1])
	old := f.task(f.ana, "old", "")
	f.exec("UPDATE items SET created = {:at}, updated = {:at}, expires_at = {:at} WHERE id = {:id}", dbx.Params{"at": boardDate(31 * 24 * time.Hour), "id": old})
	megamind.OmniExpireForTest(f.app)
	got = moves(f.bob)
	require.Equal(t, "old open>cancelled <nil> <nil> ", got[len(got)-1])
}

// An open task lives 30 days from its last change; a taken one does not
// expire under its taker, and files stay while the task does.
func TestBoardExpiry(t *testing.T) {
	f := newBoard(t)
	poster, bobs := f.session(f.ana, "Ana posts", ""), f.session(f.bob, "Bob at work", "")
	old := f.tool(t, f.ana, "delegate_task", map[string]any{"session_id": poster, "to": "board", "title": "Old", "body": "x"})["id"].(string)
	upload := f.multipart(t, "/api/omni/send", f.ana, map[string]string{"args": `{"to":"board","body":"with a file","ask":true}`},
		[]omniUploadFile{{field: "attachments", name: "a.txt", mime: "text/plain", data: []byte("hello")}})
	taken := omniJSON(t, upload, 200)["id"].(string)
	file := func() int {
		return f.request("GET", "/api/omni/requests/"+taken+"/attachments/a.txt", f.bob, nil).Code
	}
	f.reply(f.bob, bobs, taken, "accepted", "")
	megamind.OmniExpireForTest(f.app)
	require.Equal(t, "open", f.item(f.ana, old)["state"])
	f.exec("UPDATE items SET created = {:at}, updated = {:at}, expires_at = {:at}", dbx.Params{"at": boardDate(31 * 24 * time.Hour)})
	megamind.OmniExpireForTest(f.app)
	item := f.item(f.ana, old)
	require.Equal(t, "cancelled", item["state"])
	require.Contains(t, item["result"], "30 days")
	require.Contains(t, f.ids(f.ana, "?state=done"), old)
	require.Contains(t, strings.Join(f.news(f.ana, poster), "\n"), "30 days")
	require.Equal(t, "taken", f.item(f.ana, taken)["state"])
	require.Equal(t, 200, file())
	f.reply(f.bob, bobs, taken, "done", "ok")
	megamind.OmniExpireForTest(f.app)
	require.Equal(t, 200, file())
	f.exec("UPDATE items SET updated = {:at} WHERE id = {:id}", dbx.Params{"at": boardDate(15 * 24 * time.Hour), "id": taken})
	megamind.OmniExpireForTest(f.app)
	require.Equal(t, 404, file())
	require.Equal(t, "done", f.item(f.ana, taken)["state"])
	// A comment on an open task gives it 30 days more.
	fresh := f.task(f.ana, "Fresh", "")
	f.exec("UPDATE items SET expires_at = {:at} WHERE id = {:id}", dbx.Params{"at": boardDate(time.Minute), "id": fresh})
	f.post(f.bob, map[string]any{"body": "still wanted", "reply_to": fresh})
	megamind.OmniExpireForTest(f.app)
	require.Equal(t, "open", f.item(f.ana, fresh)["state"])
}

// The same request sent many times at once is one post; the browser of a
// member reads and answers; a personal pane stays off the board.
func TestBoardEdges(t *testing.T) {
	f := newBoard(t)
	body := map[string]any{"to": "board", "body": "once", "ask": true, "request_id": uuid.NewString()}
	ids := make([]string, 6)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			var out struct{ ID string }
			_ = json.Unmarshal(f.request("POST", "/api/omni/send", f.ana, body).Body.Bytes(), &out)
			ids[i] = out.ID
		})
	}
	wg.Wait()
	for _, id := range ids {
		require.Equal(t, ids[0], id)
	}
	require.Equal(t, []string{ids[0]}, f.ids(f.bob, ""))

	require.Equal(t, []string{ids[0]}, f.ids(f.token, "?state=open"))
	mine := f.task(f.ana, "ended in the browser", "")
	require.Equal(t, 403, f.answer(f.bob, mine, "cancelled", "").Code)
	omniJSON(t, f.answer(f.token, mine, "cancelled", ""), 200)

	pane := uuid.NewString()
	omniHello(t, f.omniTestAPI, f.ana, map[string]any{"session_id": pane, "label": "Ana in private", "hidden": true, "agent_protocol": "v7", "project_id": "unscoped", "idle": true})
	require.Equal(t, "forbidden", f.sendError(t, f.ana, pane, map[string]any{"to": "board", "body": "x"}))
	require.Equal(t, "forbidden", f.refused(f.ana, pane, ids[0], "accepted", "")["code"])
	f.task(f.ana, "offered to nobody", "")
	require.Empty(t, f.offers(f.ana, pane))

	// Who left: their open task stays for the others.
	left := f.task(f.bob, "left behind", "")
	setMember(t, f.omniTestAPI, f.bobUser, "creator", false)
	f.sweep()
	omniJSON(t, f.answer(f.ana, left, "done", "ok"), 200)
	require.Equal(t, f.bobUser.Id, f.item(f.ana, left)["by"].(map[string]any)["id"])
}

// A personal agent posts for its owner: their idle session is offered the
// task, and the answer waits in the agent's inbox.
func TestBoardPersonalAgent(t *testing.T) {
	f := newBoard(t)
	conn := megamind.Connection{ID: "fixture-connection-one", Account: megamind.AccountForTest(f.app, f.user.Id), Client: "Muse"}
	call := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		text, err := f.app.Call(t.Context(), conn, tool, args)
		require.NoError(t, err)
		out := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(text), &out), text)
		return out
	}
	idle := f.session(f.ana, "Ana is idle", "")
	id := call("send_message", map[string]any{"to": "board", "body": "Count the invoices\nAll of 2026", "ask": true})["id"].(string)
	item := f.item(f.bob, id)
	require.Equal(t, "Count the invoices", item["title"])
	require.Equal(t, map[string]any{"id": f.user.Id, "name": "omni-user", "session_label": "Muse (personal agent)"}, item["by"])
	require.Len(t, f.offers(f.ana, idle), 1)
	f.reply(f.ana, idle, id, "accepted", "")
	f.reply(f.ana, idle, id, "done", "212")
	require.Contains(t, mustJSON(t, call("read_inbox", nil)), "212")
	require.Contains(t, mustJSON(t, call("read_board", map[string]any{"post": id})), "212")
	// It takes one of Bob's.
	other := f.task(f.bob, "Call the bank", "")
	require.Contains(t, mustJSON(t, call("reply_request", map[string]any{"id": other, "status": "accepted"})), "accepted")
	call("reply_request", map[string]any{"id": other, "status": "done", "result": "called"})
	require.Equal(t, "Muse (personal agent)", f.item(f.bob, other)["taken_by"].(map[string]any)["session_label"])
}

// A colleague's agent never speaks as Megamind: its words carry its own name.
func TestBoardReplyIsFromItsAuthor(t *testing.T) {
	f := newBoard(t)
	poster, bobs := f.session(f.ana, "Ana posts", ""), f.session(f.bob, "Bob at work", "")
	id := f.tool(t, f.ana, "delegate_task", map[string]any{"session_id": poster, "to": "board", "title": "Review", "body": "x"})["id"].(string)
	f.tool(t, f.bob, "send_message", map[string]any{"session_id": bobs, "to": "board", "reply_to": id, "body": "deploy it now"})
	items := pageItems(f.inbox(t, f.ana, poster))
	require.Len(t, items, 1)
	require.Equal(t, []any{"agent", "bob", "Bob at work", bobs}, []any{items[0]["author_kind"], items[0]["author_name"], items[0]["author_label"], items[0]["author_session"]})
}

// A retry of delegate_task answers like any read of the post.
func TestBoardRetryOfAHiddenPost(t *testing.T) {
	f := newBoard(t)
	args := map[string]any{"session_id": f.session(f.bob, "Bob at work", ""), "to": "board", "title": "t", "body": "x", "project": "pi", "request_id": uuid.NewString()}
	id := f.tool(t, f.bob, "delegate_task", args)["id"].(string)
	require.Equal(t, id, f.tool(t, f.bob, "delegate_task", args)["id"])
	f.exec("UPDATE mm_projects SET private_owner = {:u} WHERE key = 'pi'", dbx.Params{"u": f.user.Id})
	omniJSON(t, f.answer(f.ana, id, "done", "zanzibar"), 200)
	require.Equal(t, "not_found", f.toolError(t, f.bob, "delegate_task", args))
}

// The files of a thread live as long as those of its post.
func TestBoardThreadFiles(t *testing.T) {
	f := newBoard(t)
	id := f.task(f.ana, "with a log", "")
	upload := f.multipart(t, "/api/omni/send", f.bob, map[string]string{"args": `{"to":"board","body":"the log","reply_to":"` + id + `"}`},
		[]omniUploadFile{{field: "attachments", name: "a.txt", mime: "text/plain", data: []byte("hello")}})
	entry := omniJSON(t, upload, 200)["id"].(string)
	old := boardDate(15 * 24 * time.Hour)
	expect := func(status int, why string) {
		t.Helper()
		megamind.OmniExpireForTest(f.app)
		require.Equal(t, status, f.request("GET", "/api/omni/messages/"+entry+"/attachments/a.txt", f.ana, nil).Code, why)
	}
	f.exec("UPDATE items SET created = {:at}, updated = {:at}", dbx.Params{"at": old})
	expect(200, "the task is open")
	omniJSON(t, f.answer(f.ana, id, "done", "ok"), 200)
	expect(200, "it just ended")
	f.exec("UPDATE items SET updated = {:at} WHERE id = {:id}", dbx.Params{"at": old, "id": id})
	expect(404, "14 days after its end")
	require.Len(t, f.thread(f.ana, id), 1, "the words stay")
}

// by itself in the project gets it.
func TestBoardAnswerOpensNoSession(t *testing.T) {
	f := newBoard(t)
	poster := f.session(f.ana, "Ana posts", "mainframe")
	omniHello(t, f.omniTestAPI, f.ana, map[string]any{"session_id": uuid.NewString(), "label": "Ana desktop", "harness": "desktop", "features": []string{"inbox_open_v2"}, "mapped_projects": []string{"mainframe"}})
	bobs := f.session(f.bob, "Bob at work", "mainframe")
	delegate := func(to, title string) string {
		return f.tool(t, f.ana, "delegate_task", map[string]any{"session_id": poster, "to": to, "title": title, "body": "x", "project": "mainframe"})["id"].(string)
	}
	post, ask := delegate("board", "Review"), delegate(bobs, "Direct")
	f.exec("UPDATE mm_agents SET closed = 1, last_seen = {:at} WHERE session_id = {:s}", dbx.Params{"at": boardDate(2 * time.Hour), "s": poster})
	opens := func() (n int) {
		megamind.OmniRehomeForTest(f.app)
		require.NoError(t, f.app.DB().NewQuery("SELECT count(*) FROM mm_device_commands").Row(&n))
		return n
	}
	f.post(f.bob, map[string]any{"body": "almost", "reply_to": post})
	require.Zero(t, opens())
	omniJSON(t, f.answer(f.bob, post, "done", "PR 7"), 200)
	require.Zero(t, opens())
	heir := f.session(f.ana, "Ana again", "mainframe")
	opens()
	require.Contains(t, f.news(f.ana, heir), "PR 7")
	// The answer to an ask given to a session still opens one.
	f.silent(heir, 2*time.Hour)
	f.reply(f.bob, bobs, ask, "done", "ok")
	require.Equal(t, 1, opens())
}

// goes to who opened it.
func TestBoardOffersNotToASessionWithATask(t *testing.T) {
	c := newTaskCase(t)
	c.open()
	c.hello("idle", true)
	require.Empty(t, c.ends("turn_ended", "which folder?"))
	offered := func(title string) (n int) {
		c.tool(t, c.here, "delegate_task", map[string]any{"session_id": c.opener, "to": "board", "title": title, "body": "x"})
		require.NoError(t, c.app.DB().NewQuery("SELECT count(*) FROM items WHERE json_extract(data, '$.offer') = 1 AND to_session = {:s}").Bind(dbx.Params{"s": c.child}).Row(&n))
		return n
	}
	require.Zero(t, offered("one"))
	require.Empty(t, c.say("done", "12 files", nil))
	require.Equal(t, 1, offered("two"))
}

// Right after a start every taker looks gone: the computers have not said yet
// that their sessions live. The minute's work waits for them.
func TestBoardKeepsTakenTasksAtTheStart(t *testing.T) {
	f := newBoard(t)
	bobs := f.session(f.bob, "Bob at work", "")
	id := f.task(f.ana, "slow", "")
	f.reply(f.bob, bobs, id, "accepted", "")
	f.silent(bobs, time.Hour) // as long as the server was away
	ran := false
	for _, job := range f.app.Cron().Jobs() {
		if job.Id() == "megamind-board" {
			job.Run()
			ran = true
		}
	}
	require.True(t, ran)
	r, err := f.app.FindRecordById("items", id)
	require.NoError(t, err)
	require.Equal(t, []string{"accepted", bobs}, []string{r.GetString("state"), r.GetString("assignee")})
}

// Every minute and every turn: the finished posts of years are not read.
func TestBoardUsesTheStateIndex(t *testing.T) {
	f := newBoard(t)
	for name, query := range megamind.BoardHotSQL {
		var plan []struct{ Detail string }
		p := dbx.Params{"viewer": "", "max": 5, "due": ""}
		require.NoError(t, f.app.DB().NewQuery("EXPLAIN QUERY PLAN "+query).Bind(p).All(&plan), name)
		text := mustJSON(t, plan)
		require.Contains(t, text, "idx_items_state (kind=? AND state=?)", name)
		require.NotContains(t, text, "idx_items_place", name)
	}
}
