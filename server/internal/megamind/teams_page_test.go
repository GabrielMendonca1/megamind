//go:build testing

package megamind_test

import (
	"html"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

const teamsPagePath = "/companies/omni/teams"

type teamsPageFix struct {
	*omniTestAPI
	credential, device string
}

func newTeamsPage(t *testing.T) *teamsPageFix {
	t.Helper()
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	setMember(t, a, a.user, "owner", true)
	credential, device := a.enroll(t)
	return &teamsPageFix{a, credential, device}
}

func (p *teamsPageFix) page(token string, form url.Values) *httptest.ResponseRecorder {
	if form == nil {
		return p.request("GET", teamsPagePath, token, nil)
	}
	r := httptest.NewRequest("POST", "https://mainframe.example"+teamsPagePath, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	p.mux.ServeHTTP(w, r)
	return w
}

func (p *teamsPageFix) lead() url.Values {
	return url.Values{"action": {"save"}, "new": {"1"}, "name": {"lead"}, "job": {"Give work to the right team."},
		"device": {p.device}, "project": {"mainframe"}, "model": {"openai/gpt-5"}, "reviewer": {"anthropic/claude-sonnet-4-5"},
		"limit_usd": {"12.50"}, "enabled": {"on"}, "tz": {"UTC"}}
}

func (p *teamsPageFix) submit(t *testing.T, form url.Values) {
	t.Helper()
	w := p.page(p.token, form)
	require.Equal(t, 303, w.Code, w.Body.String())
	require.Equal(t, teamsPagePath, w.Header().Get("Location"))
}

func TestTeamsPageAccess(t *testing.T) {
	p := newTeamsPage(t)
	w := p.page("", nil)
	require.Equal(t, 303, w.Code)
	require.Equal(t, "/login?next="+url.QueryEscape(teamsPagePath), w.Header().Get("Location"))
	p.submit(t, p.lead())
	member, token, _ := omniChatPartner(t, p.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	w = p.page(token, nil)
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), "@lead")
	for _, owners := range []string{"save", "remove", "stop", "approve"} {
		require.NotContains(t, w.Body.String(), `value="`+owners+`"`)
	}
	require.Contains(t, w.Body.String(), `value="message"`)
	for _, action := range []string{"save", "remove", "stop", "approve", "decline"} {
		form := p.lead()
		form.Set("action", action)
		require.Equal(t, 403, p.page(token, form).Code, action)
		require.Equal(t, 401, p.page(p.credential, form).Code, action)
	}
	// A message is a board task. It needs a writer, not a company owner.
	message := url.Values{"action": {"message"}, "name": {"lead"}, "body": {"Plan the launch"}}
	require.Equal(t, 401, p.page(p.credential, message).Code)
	require.Equal(t, 303, p.page(token, message).Code)
	member.Set("role", "readonly")
	require.NoError(t, p.app.Save(member))
	require.Equal(t, 403, p.page(token, message).Code)
	require.Equal(t, 1, countRows(t, p.omniTestAPI, `SELECT count(*) FROM teams WHERE enabled=1`))
	require.Contains(t, p.page(p.token, nil).Body.String(), "Plan the launch")
}

func TestTeamsPageBrowserRechecked(t *testing.T) {
	p := newTeamsPage(t)
	for _, bearer := range []string{"", p.credential} {
		r := httptest.NewRequest("POST", "https://mainframe.example"+teamsPagePath, strings.NewReader(p.lead().Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		// A signed-out browser, or a still valid browser alongside a bearer.
		b := megamind.Browser{Account: megamind.AccountForTest(p.app, p.user.Id), Valid: func() bool { return bearer != "" }}
		w := httptest.NewRecorder()
		p.app.ServeHTTP(w, r.WithContext(megamind.WithBrowser(r.Context(), b)))
		require.Equal(t, 401, w.Code)
	}
	require.Zero(t, countRows(t, p.omniTestAPI, "SELECT count(*) FROM teams"))
}

func TestTeamsPageSettings(t *testing.T) {
	p := newTeamsPage(t)
	w := p.page(p.token, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Contains(t, w.Header().Get("Content-Security-Policy"), "default-src 'none'")
	require.Contains(t, w.Body.String(), "Turn on your first team")
	require.Contains(t, w.Body.String(), `value="lead"`)
	require.Contains(t, w.Body.String(), "not connected")
	form := p.lead()
	form.Set("job", strings.Repeat("a", 101<<10))
	require.Equal(t, 400, p.page(p.token, form).Code)
	form.Set("job", strings.Repeat("&", 4000))
	form.Set("memory", strings.Repeat("%", 8192))
	form.Set("schedule", "0 9 * * 1-5")
	form.Set("schedule_text", "Check the board.\r\nReport back.")
	form.Set("web", "on")
	form.Add("name", "other")
	require.Equal(t, 400, p.page(p.token, form).Code)
	form.Set("name", "lead")
	p.submit(t, form)
	var job, memory, scheduled, owner, computer string
	require.NoError(t, p.app.DB().NewQuery(`SELECT job, memory, schedule_text, owner, device FROM teams
 WHERE name='lead' AND enabled=1 AND web=1 AND limit_usd=12.5`).Row(&job, &memory, &scheduled, &owner, &computer))
	require.Equal(t, form.Get("job"), job)
	require.Equal(t, form.Get("memory"), memory)
	require.Equal(t, "Check the board.\nReport back.", scheduled)
	require.Equal(t, p.user.Id, owner)
	require.Equal(t, p.device, computer)

	form.Del("new")
	form.Set("was", form.Get("project"))
	form.Del("web")
	form.Set("job", "Keep this new job")
	form.Set("memory", "Remember this")
	form.Set("limit_usd", "not money")
	w = p.page(p.token, form)
	require.Equal(t, 400, w.Code)
	for _, text := range []string{`role="alert"`, `value="not money"`, "Keep this new job", "Remember this", "<details open>"} {
		require.Contains(t, w.Body.String(), text)
	}
	form.Set("limit_usd", "0")
	p.submit(t, form)
	w = p.page(p.token, nil)
	require.Contains(t, w.Body.String(), "Keep this new job")
	require.Contains(t, w.Body.String(), `value="fixers"`)
	form.Set("name", "fixers")
	form.Set("new", "1")
	p.submit(t, form)
	require.Contains(t, p.page(p.token, nil).Body.String(), "Stop all teams")
	p.submit(t, url.Values{"action": {"stop"}})
	require.Equal(t, 2, countRows(t, p.omniTestAPI, "SELECT count(*) FROM teams WHERE enabled=0"))
	require.NotContains(t, p.page(p.token, nil).Body.String(), "Stop all teams")
	p.submit(t, url.Values{"action": {"remove"}, "name": {"fixers"}})
	require.Equal(t, 1, countRows(t, p.omniTestAPI, "SELECT count(*) FROM teams"))
}

func TestTeamsPageChoices(t *testing.T) {
	p := newTeamsPage(t)
	other, _, _ := omniChatPartner(t, p.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	require.NoError(t, megamind.EnsurePrivateRoomForTest(p.app, "bob-secret", other.Email()))
	omniHello(t, p.omniTestAPI, p.credential, map[string]any{"session_id": sessionTwo, "harness": "desktop", "label": "Old desktop"})
	body := p.page(p.token, nil).Body.String()
	require.Contains(t, body, "update mm")
	require.Contains(t, body, "mainframe")
	require.NotContains(t, body, "bob-secret")
	require.NotContains(t, body, "Bob laptop")
	form := p.lead()
	form.Set("project", "bob-secret")
	require.Equal(t, 400, p.page(p.token, form).Code)
	require.Zero(t, countRows(t, p.omniTestAPI, "SELECT count(*) FROM teams"))
}

func TestTeamsPageRecentTasks(t *testing.T) {
	p := newTeamsPage(t)
	p.submit(t, p.lead())
	for _, body := range []string{"Oldest task", "Second task", "Third task", "Fourth task", "Fifth task", "Newest task"} {
		p.submit(t, url.Values{"action": {"message"}, "name": {"lead"}, "body": {body}})
	}
	body := p.page(p.token, nil).Body.String()
	require.NotContains(t, body, "Oldest task")
	require.Contains(t, body, "Second task")
	require.Contains(t, body, "Newest task")
	require.Less(t, strings.Index(body, "Newest task"), strings.Index(body, "Second task"))
}

func TestTeamsPageApproval(t *testing.T) {
	p := newTeamsPage(t)
	omniHello(t, p.omniTestAPI, p.credential, map[string]any{"session_id": sessionTwo, "harness": "desktop", "label": "Office desktop", "features": []string{"teams_v1"}})
	form := p.lead()
	const hostile = `</textarea></pre><script>alert(1)</script>`
	form.Set("job", "Job "+hostile)
	p.submit(t, form)
	p.submit(t, url.Values{"action": {"message"}, "name": {"lead"}, "body": {"Prepare the release"}})
	var run string
	require.NoError(t, p.app.DB().NewQuery(`SELECT id FROM items WHERE client_id LIKE 'open:%'`).Row(&run))
	ask := map[string]any{"title": "Title " + hostile, "why": "Ship the fix", "command": "Command " + hostile, "commit": strings.Repeat("b", 40),
		"files": "README | 1 +", "diff": "Diff " + hostile + strings.Repeat("a", 130), "cut": true}
	approval := omniJSON(t, p.request("POST", "/api/omni/teams/runs/"+run+"/approvals", p.credential, ask), 200)
	var digest string
	require.NoError(t, p.app.DB().NewQuery(`SELECT json_extract(data, '$.digest') FROM items WHERE place='approval'`).Row(&digest))
	w := p.page(p.token, nil)
	require.Equal(t, 200, w.Code)
	body := w.Body.String()
	require.NotContains(t, body, "<script")
	for _, field := range []string{"Job", "Title", "Command", "Diff"} {
		require.Contains(t, body, field+" "+html.EscapeString(hostile))
	}
	for _, text := range []string{`name="digest" value="` + digest + `"`, approval["id"].(string), "No other model checked this version", "cut short", "with your logins"} {
		require.Contains(t, body, text)
	}
	other, token, _ := omniChatPartner(t, p.omniTestAPI, "bob@example.com", "bob", "Bob laptop")
	setMember(t, p.omniTestAPI, other, "owner", true)
	body = p.page(token, nil).Body.String()
	owner, err := p.app.FindRecordById("users", p.user.Id)
	require.NoError(t, err)
	require.Contains(t, body, "Waiting for "+owner.GetString("handle")+".")
	require.NotContains(t, body, `value="approve"`)
	require.NotContains(t, body, digest)
	decision := url.Values{"action": {"approve"}, "id": {approval["id"].(string)}, "digest": {digest}}
	require.Equal(t, 403, p.page(token, decision).Code)
	require.Equal(t, 401, p.page(p.credential, decision).Code)
	decision.Set("digest", "changed")
	require.Equal(t, 409, p.page(p.token, decision).Code)
	decision.Set("digest", digest)
	p.submit(t, decision)
	require.Equal(t, 409, p.page(p.token, decision).Code)
	require.Equal(t, 1, countRows(t, p.omniTestAPI, `SELECT count(*) FROM mm_device_commands WHERE json_extract(args, '$.team_act') IS NOT NULL`))

	ask["command"] = "Another command"
	refused := omniJSON(t, p.request("POST", "/api/omni/teams/runs/"+run+"/approvals", p.credential, ask), 200)
	require.NoError(t, p.app.DB().NewQuery(`SELECT json_extract(data, '$.digest') FROM items WHERE place='approval' AND state='open'`).Row(&digest))
	p.submit(t, url.Values{"action": {"decline"}, "id": {refused["id"].(string)}, "digest": {digest}})
	require.Equal(t, 1, countRows(t, p.omniTestAPI, `SELECT count(*) FROM items WHERE place='approval' AND state='declined'`))
}
