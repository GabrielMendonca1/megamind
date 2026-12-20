//go:build testing

package megamind_test

import (
	"net/url"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func TestOmniOwnerOAuthConnectIsConsent(t *testing.T) {
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "0")
	client, _, path := operatorConsent(t, a)
	parsed, err := url.Parse(path)
	require.NoError(t, err)
	q := parsed.Query()
	q.Set("scope", "megamind owner")
	parsed.RawQuery = q.Encode()
	path = parsed.String()
	approve := func(scope string) map[string]any {
		return omniJSON(t, oauthForm(a, path, a.token, url.Values{"action": {"approve"}, "operator_scopes": {scope}}), 200)
	}
	grant := func() *core.Record {
		r, err := a.app.FindFirstRecordByFilter("mm_operator_grants", "actor={:actor} && oauth_client_id={:client}", dbx.Params{"actor": a.user.Id, "client": client})
		require.NoError(t, err)
		return r
	}
	// Without account login the owner scope is not offered at all.
	require.NotContains(t, a.request("GET", path, "", nil).Body.String(), "Agir como você")
	omniJSON(t, oauthForm(a, path, a.token, url.Values{"action": {"approve"}, "operator_scopes": {"owner"}}), 400)
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	page := a.request("GET", path, "", nil)
	require.Equal(t, 200, page.Code)
	body := page.Body.String()
	require.Contains(t, body, "Agir como você")
	require.Contains(t, body, "até você desconectar")
	require.NotContains(t, body, `value="owner"`)
	require.NotContains(t, body, "dias")
	// Approving the connection is the consent: the owner grant comes with it,
	// without a date. An old page that still sends the checkbox gets the same.
	connected := approve("")
	require.NotEmpty(t, connected["redirect_uri"])
	g := grant()
	require.Equal(t, []string{"owner"}, omniStringListTest(g, "scopes"))
	require.True(t, g.GetDateTime("expires_at").IsZero())
	require.True(t, g.GetDateTime("revoked_at").IsZero())
	items := omniJSON(t, a.request("GET", operatorGrants, pi, nil), 200)["items"].([]any)
	require.Len(t, items, 1)
	require.Equal(t, "", items[0].(map[string]any)["expires_at"])
	require.Equal(t, 204, a.request("DELETE", operatorGrants+"/"+g.Id, pi, nil).Code)
	require.False(t, grant().GetDateTime("revoked_at").IsZero())
	approve("owner")
	require.True(t, grant().GetDateTime("revoked_at").IsZero())
	require.True(t, grant().GetDateTime("expires_at").IsZero())
	// The old renewal page only says there is nothing to renew.
	old := a.request("GET", "/static/owner-consent", "", nil)
	require.Equal(t, 200, old.Code)
	require.Contains(t, old.Body.String(), "Não é mais preciso renovar")
	require.NotContains(t, old.Body.String(), "<script")
}

func omniStringListTest(r *core.Record, field string) []string {
	var out []string
	_ = r.UnmarshalJSONField(field, &out)
	return out
}

// A connection that holds the owner grant does not end after 90 days: each
// refresh extends it. Without the grant the 90 days from consent still apply.
func TestOmniOwnerOAuthRefreshSlides(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	connect := func(scope string) (string, map[string]any) {
		client := omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{
			"client_name": "Megamind broker", "redirect_uris": []string{claudeCallback}, "token_endpoint_auth_method": "none",
			"grant_types": []string{"authorization_code", "refresh_token"},
		}), 201)["client_id"].(string)
		q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"}, "state": {"s"}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "scope": {scope}}
		redirect, err := url.Parse(omniJSON(t, oauthForm(a, oauthBase+"/authorize?"+q.Encode(), a.token, url.Values{"action": {"approve"}}), 200)["redirect_uri"].(string))
		require.NoError(t, err)
		return client, omniJSON(t, oauthForm(a, oauthBase+"/token", "", url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {claudeCallback}, "code": {redirect.Query().Get("code")}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"}}), 200)
	}
	age := func(client string, days int) {
		c, err := a.app.FindFirstRecordByFilter("mm_oauth_clients", "client_id={:c}", dbx.Params{"c": client})
		require.NoError(t, err)
		_, err = a.app.DB().NewQuery(`UPDATE mm_oauth_refresh SET expires_at = {:at} WHERE client = {:c} AND used_at = ''`).
			Bind(dbx.Params{"at": time.Now().Add(time.Duration(days) * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05.000Z"), "c": c.Id}).Execute()
		require.NoError(t, err)
	}
	refresh := func(client, secret string) map[string]any {
		return omniJSON(t, oauthForm(a, oauthBase+"/token", "", url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {secret}}), 200)
	}
	expiry := func(client string) time.Time {
		c, err := a.app.FindFirstRecordByFilter("mm_oauth_clients", "client_id={:c}", dbx.Params{"c": client})
		require.NoError(t, err)
		r, err := a.app.FindFirstRecordByFilter("mm_oauth_refresh", "client={:c} && used_at=''", dbx.Params{"c": c.Id})
		require.NoError(t, err)
		return r.GetDateTime("expires_at").Time()
	}
	owner, tokens := connect("megamind owner")
	age(owner, 2)
	refresh(owner, tokens["refresh_token"].(string))
	require.WithinDuration(t, time.Now().Add(90*24*time.Hour), expiry(owner), time.Minute)
	plain, tokens := connect("megamind")
	age(plain, 2)
	refresh(plain, tokens["refresh_token"].(string))
	require.WithinDuration(t, time.Now().Add(2*24*time.Hour), expiry(plain), time.Minute)
}
