//go:build testing

package megamind_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// Reading a list one row at a time gives the same rows, in the same order, as
// reading it whole. The rows here share an instant or arrive out of order,
// where a page that follows another order skips or repeats one.
func TestPagesJoinUp(t *testing.T) {
	p := newPeople(t)
	now := time.Now().UTC()
	at := []int{5, 5, 9, 5, 2, 9, 5, 2}
	moments := func(filter string, params dbx.Params) {
		var ids []string
		require.NoError(t, p.app.DB().NewQuery("SELECT id FROM items WHERE "+filter+" ORDER BY rowid").Bind(params).Column(&ids))
		require.Len(t, ids, len(at), filter)
		for i, id := range ids {
			_, err := p.app.DB().NewQuery("UPDATE items SET created = {:at} WHERE id = {:id}").Bind(dbx.Params{"at": now.Add(-time.Duration(at[i]) * time.Minute).Format("2006-01-02 15:04:05.000Z"), "id": id}).Execute()
			require.NoError(t, err)
		}
	}
	for i := range at {
		p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": fmt.Sprint("ask ", i), "body": "please", "project": "mainframe"})
		p.send(t, p.ana, p.sender, map[string]any{"to": "#omni", "body": fmt.Sprint("@bob post ", i)})
		omniJSON(t, p.request("POST", "/api/omni/send", p.ana, map[string]any{"to": "board", "body": fmt.Sprint("board ", i)}), 200)
	}
	moments("kind = 'ask' AND place = ''", nil)
	moments("body LIKE '@bob post %'", nil)
	moments("body LIKE 'board %'", nil)

	get := func(path string) ([]string, string) {
		body := omniJSON(t, p.request("GET", "/api/omni"+path, p.bob, nil), 200)
		ids := []string{}
		for _, item := range pageItems(body) {
			ids = append(ids, fmt.Sprint(item["kind"], item["id"]))
		}
		next, _ := body["next_cursor"].(string)
		return ids, next
	}
	for path, cursor := range map[string]string{
		"/me/requests?box=all": "cursor", "/me/mentions?": "since", "/board?": "cursor", "/projects?": "cursor",
		"/sessions/" + p.sender + "/history?": "cursor",
	} {
		whole, _ := get(path + "&limit=100")
		if !strings.HasPrefix(path, "/projects") {
			require.GreaterOrEqual(t, len(whole), len(at), path)
		}
		joined, next := get(path + "&limit=1")
		for next != "" && len(joined) <= len(whole) {
			var page []string
			page, next = get(path + "&limit=1&" + cursor + "=" + url.QueryEscape(next))
			joined = append(joined, page...)
		}
		require.Equal(t, whole, joined, path)
	}
	// A conversation is read from any of its items onwards.
	for _, path := range []string{"/person/conversations/omni/messages", "/person/conversations/omni-user/messages"} {
		whole, _ := get(path)
		require.GreaterOrEqual(t, len(whole), len(at), path)
		for i, id := range whole {
			rest, _ := get(path + "?since=" + id[len(id)-15:])
			require.Equal(t, whole[i+1:], rest, "%s after item %d", path, i)
		}
	}
}

// A full page of answers comes with a receipt that the session can send back.
func TestTheReceiptOfAFullPageIsAccepted(t *testing.T) {
	p := newPeople(t)
	his := p.session(p.bob)
	for i := range 25 {
		ask := p.delegate(t, p.ana, p.sender, map[string]any{"to": "@bob", "title": fmt.Sprint("ask ", i), "body": "please", "project": "mainframe"})
		p.tool(t, p.bob, "reply_request", map[string]any{"session_id": his, "id": ask["id"], "status": "in_progress"})
	}
	read := func(args map[string]any) map[string]any {
		args["session_id"] = p.sender
		return p.tool(t, p.ana, "read_inbox", args)
	}
	first := read(map[string]any{})
	require.Greater(t, len(first["cursor"].(string)), 1500, "a full page of answers")
	second := read(map[string]any{"cursor": first["cursor"]})
	require.Len(t, append(pageItems(first), pageItems(second)...), 25, "the receipt confirms the page")
}

// Somebody past their limit is refused before the server reads the upload.
func TestUploadsPastTheLimitAreNotRead(t *testing.T) {
	p := newPeople(t)
	for _, path := range []string{"/send", "/chat"} {
		last := 0
		var body *readBody
		for i := 0; i < 200 && last != http.StatusTooManyRequests; i++ {
			body = &readBody{Reader: strings.NewReader("not multipart")}
			req := httptest.NewRequest("POST", "https://mainframe.example/api/omni"+path, body)
			req.Header.Set("Authorization", "Bearer "+p.bob)
			req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
			rec := httptest.NewRecorder()
			p.mux.ServeHTTP(rec, req)
			last = rec.Code
		}
		require.Equal(t, http.StatusTooManyRequests, last, "%s has no limit", path)
		require.False(t, body.read, "%s reads what it refuses", path)
	}
}
