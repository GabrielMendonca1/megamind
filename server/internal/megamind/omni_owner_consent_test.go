//go:build testing

package megamind_test

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

func TestOmniOwnerConsentEntry(t *testing.T) {
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	t.Setenv("MEGAMIND_COLLAB_V7_OMNI", "1")

	omniProjectsFile(t, omniProjectsSample)
	a, key := directoryTestHub(t)
	t.Setenv("OMNI_OAUTH_REDIRECT_ALLOWLIST", "")
	link := megamind.DirectoryCommand(a.app)
	link.SetArgs([]string{"link", directoryTestAccount, a.user.Id})
	require.NoError(t, link.Execute())
	directoryPut(t, a, key, 1, a.user.Email(), "creator", "active")
	otherUser, otherBrowser, _ := omniChatPartner(t, a, "owner-consent-other@example.com", "other-consent", "Other consent laptop")
	otherLink := megamind.DirectoryCommand(a.app)
	otherLink.SetArgs([]string{"link", "acc_bcdefghijklmnopqrstu", otherUser.Id})
	require.NoError(t, otherLink.Execute())
	selected, approve, _ := operatorConsent(t, a)
	chosenOAuth := operatorRedeem(t, a, selected, approve(a.token, ""))
	sharedOAuth := operatorRedeem(t, a, selected, approve(otherBrowser, ""))
	other, approveOther, _ := operatorConsent(t, a)
	otherOAuth := operatorRedeem(t, a, other, approveOther(a.token, ""))
	foreign, approveForeign, _ := operatorConsent(t, a)
	operatorRedeem(t, a, foreign, approveForeign(otherBrowser, ""))
	pending, approvePending, _ := operatorConsent(t, a)
	omniJSON(t, approvePending(a.token, ""), 200) // unredeemed codes are not connections

	const page = "/static/owner-consent"
	const api = "/api/omni/me/owner-consent"
	const origin = "https://mainframe.example"
	html := a.request("GET", page+"?client="+url.QueryEscape(selected), "", nil)
	require.Equal(t, 200, html.Code, html.Body.String())
	require.Contains(t, html.Body.String(), `src="`+page+`.js"`)
	require.Contains(t, html.Body.String(), `data-api="`+api+`"`)
	require.NotContains(t, html.Body.String(), selected)
	require.Contains(t, html.Header().Get("Content-Security-Policy"), "script-src 'self'")
	script := a.request("GET", page+".js", "", nil)
	require.Equal(t, 200, script.Code)
	require.Equal(t, "text/javascript; charset=utf-8", script.Header().Get("Content-Type"))

	post := func(bearer, from, csrf, action, id string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", origin+api, strings.NewReader(fmt.Sprintf(`{"action":%q,"id":%q}`, action, id)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Origin", from)
		r.Header.Set("X-Owner-Consent-CSRF", csrf)
		w := httptest.NewRecorder()
		a.mux.ServeHTTP(w, r)
		return w
	}
	update := func(want int, bearer, from, csrf, action, id string) {
		w := post(bearer, from, csrf, action, id)
		require.Equal(t, want, w.Code, w.Body.String())
	}
	load := func(bearer string) map[string]any {
		return omniJSON(t, a.request("GET", api, bearer, nil), 200)
	}
	// Use the token before granting anything so the page can show its last use.
	omniHello(t, a, chosenOAuth, map[string]any{"session_id": sessionOne, "harness": "desktop", "label": "Claude connector"})
	pi, _ := a.enroll(t)
	omniHello(t, a, pi, map[string]any{"session_id": sessionTwo, "harness": "desktop", "label": "Local desktop session"})
	for _, token := range []string{"", chosenOAuth} {
		omniJSON(t, a.request("GET", api, token, nil), 401)
	}
	view := load(a.token)
	clients := map[string]map[string]any{}
	for _, item := range view["clients"].([]any) {
		client := item.(map[string]any)
		clients[client["id"].(string)] = client
	}
	require.Len(t, clients, 2)
	require.Contains(t, clients, selected)
	require.Contains(t, clients, other)
	require.NotEmpty(t, clients[selected]["registered"])
	require.NotEmpty(t, clients[selected]["last_used"])
	require.NotEmpty(t, clients[selected]["hosts"])
	csrf := view["csrf"].(string)
	update(403, a.token, origin, "", "grant", selected)
	update(403, a.token, "https://other.example", csrf, "grant", selected)
	update(403, otherBrowser, origin, csrf, "grant", selected)
	update(401, chosenOAuth, origin, csrf, "grant", selected)
	update(404, a.token, origin, csrf, "grant", foreign)
	update(404, a.token, origin, csrf, "grant", pending)
	require.Empty(t, load(a.token)["grants"])

	before := time.Now().Truncate(time.Second)
	update(204, a.token, origin, csrf, "grant", selected)
	grants := load(a.token)["grants"].([]any)
	require.Len(t, grants, 1)
	grant := grants[0].(map[string]any)
	require.Equal(t, a.user.Id, grant["actor"])
	require.Equal(t, selected, grant["oauth_client_id"])
	require.Equal(t, []any{"owner"}, grant["scopes"])
	require.Equal(t, "consent", grant["created_via"])
	expires, err := time.Parse("2006-01-02 15:04:05.000Z", grant["expires_at"].(string))
	require.NoError(t, err)
	require.WithinRange(t, expires, before.Add(90*24*time.Hour), time.Now().Add(90*24*time.Hour))
	// The owner scope takes effect on the connector's already-issued token.
	spawn := map[string]any{"harness": "pi", "cwd": "/repo/mainframe"}
	require.NotEmpty(t, a.tool(t, chosenOAuth, "session_open", spawn)["command_id"])
	for _, token := range []string{otherOAuth, sharedOAuth} {
		require.Equal(t, "forbidden", a.toolError(t, token, "session_open", spawn))
	}
	id := grant["id"].(string)
	update(404, otherBrowser, origin, load(otherBrowser)["csrf"].(string), "revoke", id)
	update(204, a.token, origin, csrf, "revoke", id)
	require.NotEmpty(t, load(a.token)["grants"].([]any)[0].(map[string]any)["revoked_at"])
	require.Equal(t, "forbidden", a.toolError(t, chosenOAuth, "session_open", map[string]any{"harness": "pi", "cwd": "/repo/mainframe"}))

	directoryPut(t, a, key, 2, a.user.Email(), "creator", "removed")
	omniJSON(t, a.request("GET", api, a.token, nil), 401) // the removal rotated the token key
	removed, err := a.app.FindRecordById("users", a.user.Id)
	require.NoError(t, err)
	removedBearer, err := removed.NewAuthToken()
	require.NoError(t, err)
	omniJSON(t, a.request("GET", api, removedBearer, nil), 403)
	update(403, removedBearer, origin, csrf, "grant", selected)
}
