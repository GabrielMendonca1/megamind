//go:build testing

package megamind_test

import (
	"net/url"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

// Taking back what a client may do as its owner disconnects it: its access and
// its refresh token end, or it would go on without the grant.
func TestDisconnectEndsTheCredentials(t *testing.T) {
	a := newOmniTestAPI(t)
	client := omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{
		"client_name": "Megamind broker", "redirect_uris": []string{claudeCallback}, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"},
	}), 201)["client_id"].(string)
	q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"}, "state": {"s"}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "scope": {"megamind owner"}}
	redirect, err := url.Parse(oauthRedirect(t, oauthForm(a, oauthBase+"/authorize?"+q.Encode(), a.token, url.Values{"action": {"approve"}})))
	require.NoError(t, err)
	token := func(form url.Values, code int) map[string]any {
		form.Set("client_id", client)
		return omniJSON(t, oauthForm(a, oauthBase+"/token", "", form), code)
	}
	issued := token(url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {claudeCallback}, "code": {redirect.Query().Get("code")}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"}}, 200)
	call := func() int {
		return a.mcpCall(issued["access_token"].(string), "list_people", map[string]any{}).Code
	}
	require.Equal(t, 200, call())
	grant, err := a.app.FindFirstRecordByFilter("mm_operator_grants", "oauth_client_id={:c}", dbx.Params{"c": client})
	require.NoError(t, err)
	pi, _ := a.enroll(t)
	require.Equal(t, 204, a.request("DELETE", operatorGrants+"/"+grant.Id, pi, nil).Code)
	require.Equal(t, 401, call())
	token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {issued["refresh_token"].(string)}}, 400)
}

// A task that ends takes with it what it asked a person to approve: a command
// approved afterwards would run for nobody.
func TestACancelledTaskEndsItsApprovals(t *testing.T) {
	c := newTeamCase(t)
	c.team("fixers")
	for _, approved := range []bool{false, true} {
		task := c.message("fixers", "Ship it")
		run := c.one("fixers", "work")
		id := omniJSON(t, c.request("POST", "/api/omni/teams/runs/"+run.id+"/approvals", c.credential, map[string]any{"title": "Merge", "why": "Right", "command": "true", "commit": teamCommit}), 200)["id"].(string)
		if approved {
			c.submit(t, url.Values{"action": {"approve"}, "id": {id}, "digest": {c.text("SELECT json_extract(data, '$.digest') FROM items WHERE id = '" + id + "'")}})
		}
		c.submit(t, url.Values{"action": {"cancel"}, "id": {task}})
		require.Equal(t, []string{"cancelled", "cancelled"}, []string{c.state(task), c.state(id)}, "approved before: %v", approved)
		c.says(run, 409, "ended_by", "closed")
	}
}
