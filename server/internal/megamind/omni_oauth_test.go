//go:build testing

package megamind_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"

	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/stretchr/testify/require"
)

const (
	oauthMCP       = "/api/omni/mcp"
	oauthBase      = "/api/omni/oauth"
	claudeCallback = "https://claude.ai/api/mcp/auth_callback"
)

func TestOmniOAuthDiscovery(t *testing.T) {
	t.Setenv("OMNI_PUBLIC_URL", "https://public.example/issuer")
	a := newOmniTestAPI(t)
	resource := "https://public.example" + oauthMCP
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource" + oauthMCP} {
		prm := omniJSON(t, a.request("GET", path, "", nil), 200)
		require.Equal(t, resource, prm["resource"])
		require.Equal(t, []any{"megamind"}, prm["scopes_supported"])
		require.Equal(t, []any{"https://public.example/issuer"}, prm["authorization_servers"])
	}
	for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/issuer"} {
		as := omniJSON(t, a.request("GET", path, "", nil), 200)
		require.Equal(t, "https://public.example/issuer", as["issuer"])
		for name, suffix := range map[string]string{"registration_endpoint": "register", "authorization_endpoint": "authorize", "token_endpoint": "token"} {
			require.Equal(t, "https://public.example"+oauthBase+"/"+suffix, as[name])
		}
		require.Equal(t, []any{"S256"}, as["code_challenge_methods_supported"])
		require.Equal(t, []any{"megamind"}, as["scopes_supported"])
	}
	for _, token := range []string{"", omniSecretTest(t)} {
		r := a.request("POST", oauthMCP, token, omniRPCBody("tools/list", nil))
		require.Equal(t, 401, r.Code)
		require.Equal(t, `Bearer resource_metadata="https://public.example/.well-known/oauth-protected-resource/api/omni/mcp"`, r.Header().Get("WWW-Authenticate"))
	}
}

func oauthForm(a *omniTestAPI, path, token string, values url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "https://mainframe.example"+path, strings.NewReader(values.Encode()))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	r := httptest.NewRecorder()
	a.mux.ServeHTTP(r, req)
	return r
}

func TestOmniOAuthConnectorLifecycle(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	t.Setenv("OMNI_OAUTH_REDIRECT_ALLOWLIST", "")
	register := func(uri string, status int) map[string]any {
		return omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{
			"client_name": "Claude", "redirect_uris": []string{uri}, "token_endpoint_auth_method": "none",
			"grant_types": []string{"authorization_code", "refresh_token"},
		}), status)
	}
	for _, uri := range []string{"https://evil.example/cb", claudeCallback + "/extra", "http://localhost.evil.example:1234/cb"} {
		require.Equal(t, "invalid_redirect_uri", register(uri, 400)["error"])
	}
	const local = "http://127.0.0.1:4545/cb"
	require.Equal(t, "invalid_redirect_uri", register(local, 400)["error"])
	t.Setenv("OMNI_OAUTH_REDIRECT_ALLOWLIST", "http://127.0.0.1:*")
	require.NotEmpty(t, register(local, 201)["client_id"])
	t.Setenv("OMNI_OAUTH_REDIRECT_ALLOWLIST", "")
	registered := register(claudeCallback, 201)
	require.NotContains(t, registered, "client_secret")
	client := registered["client_id"].(string)

	// RFC 7636 Appendix B test vector.
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	resource := "https://mainframe.example" + oauthMCP
	q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"},
		"state": {"claude-state"}, "resource": {resource}, "code_challenge_method": {"S256"}}
	authorize := func() string { return oauthBase + "/authorize?" + q.Encode() }
	require.Equal(t, 400, a.request("GET", authorize(), "", nil).Code)
	q.Set("code_challenge", "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM")
	q.Set("resource", "https://other.example/mcp")
	require.Equal(t, 400, a.request("GET", authorize(), "", nil).Code)
	q.Set("resource", resource)
	q.Set("redirect_uri", "https://claude.com/api/mcp/auth_callback") // allowed, but not registered for this client
	require.Equal(t, 400, a.request("GET", authorize(), "", nil).Code)
	q.Set("redirect_uri", claudeCallback)
	page := a.request("GET", authorize(), "", nil)
	require.Equal(t, 200, page.Code)
	require.Contains(t, page.Body.String(), "Entrar no hub")
	require.Contains(t, page.Body.String(), "não verificado")
	require.Contains(t, page.Body.String(), "claude.ai")
	nonce := regexp.MustCompile(`<script nonce="([A-Za-z0-9_-]+)">`).FindStringSubmatch(page.Body.String())
	require.Len(t, nonce, 2)
	require.Contains(t, page.Header().Get("Content-Security-Policy"), "'nonce-"+nonce[1]+"'")
	require.Equal(t, 401, oauthForm(a, authorize(), "", url.Values{"action": {"approve"}}).Code)
	omniJSON(t, oauthForm(a, authorize(), a.token, url.Values{"action": {"inspect"}}), 200)
	approved := omniJSON(t, oauthForm(a, authorize(), a.token, url.Values{"action": {"approve"}}), 200)
	callback, err := url.Parse(approved["redirect_uri"].(string))
	require.NoError(t, err)
	require.Equal(t, "claude.ai", callback.Host)
	require.Equal(t, "claude-state", callback.Query().Get("state"))
	code := callback.Query().Get("code")
	require.NotEmpty(t, code)

	tokenRequest := func(q url.Values, status int) map[string]any {
		return omniJSON(t, oauthForm(a, oauthBase+"/token", "", q), status)
	}
	grant := url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {claudeCallback},
		"code": {code}, "code_verifier": {strings.Repeat("x", 43)}, "resource": {resource}}
	require.Equal(t, "invalid_grant", tokenRequest(grant, 400)["error"])
	grant.Set("code_verifier", verifier)
	grant.Set("resource", "https://other.example/mcp")
	require.Equal(t, "invalid_target", tokenRequest(grant, 400)["error"])
	grant.Set("resource", resource)
	// PocketBase must serialize consumption of a code, even if two requests race.
	redeems := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { redeems <- oauthForm(a, oauthBase+"/token", "", grant) }()
	}
	first, second := <-redeems, <-redeems
	if first.Code != 200 {
		first, second = second, first
	}
	tokens := omniJSON(t, first, 200)
	require.Equal(t, "megamind", tokens["scope"])
	require.Equal(t, "invalid_grant", omniJSON(t, second, 400)["error"])
	require.Equal(t, "invalid_grant", tokenRequest(grant, 400)["error"])
	mcp := func(bearer string, status int) map[string]any {
		return omniJSON(t, a.request("POST", oauthMCP, bearer, omniRPCBody("tools/list", nil)), status)
	}
	access := tokens["access_token"].(string)
	require.NotEmpty(t, mcp(access, 200)["result"].(map[string]any)["tools"])
	for _, bearer := range []string{access, "", "invalid"} {
		get := a.request("GET", oauthMCP, bearer, nil)
		require.Equal(t, 405, get.Code)
		require.Equal(t, "POST", get.Header().Get("Allow"))
		require.Empty(t, get.Header().Get("WWW-Authenticate"))
		require.Empty(t, get.Body.String())
	}
	t.Setenv("MEGAMIND_OWNERS_SYNC_TOKEN", "vm-secret")
	omniSSHTestOwner(t, a)
	_, enrollment := a.startEnrollment(t)
	key, _ := omniSSHTestKey(t)
	for _, route := range []struct {
		method, path string
		body         any
	}{
		{"PUT", "/api/omni/devices/ssh-key", map[string]any{"public_key": key}},
		{"GET", "/api/omni/devices/ssh-profile", nil},
		{"POST", "/api/omni/devices/rotate", nil},
		{"POST", "/api/omni/devices/enrollments", map[string]any{"label": "Laptop", "credential_hash": omniHashTest(omniSecretTest(t))}},
		{"POST", "/api/omni/devices/enrollments/" + enrollment["enrollment_id"].(string) + "/poll", nil},
		{"POST", "/api/omni/devices/enrollments/approve", map[string]any{"user_code": enrollment["user_code"], "confirm": true}},
		{"GET", "/api/omni/owners/ssh-keys", nil},
		{"GET", "/api/omni/events", nil},
	} {
		omniJSON(t, a.request(route.method, route.path, access, route.body), 401)
	}
	// Simulate a stale key already stored on an OAuth device before the fix.
	devices, err := a.app.FindAllRecords("mm_devices")
	require.NoError(t, err)
	require.Len(t, devices, 1)
	device := devices[0]
	require.Equal(t, "OAuth connector: Claude (não verificado)", device.GetString("label"))
	device.Set("ssh_public_key", key)
	require.NoError(t, a.app.Save(device))
	owners := omniJSON(t, a.request("GET", "/api/omni/owners/ssh-keys", "vm-secret", nil), 200)["owners"].([]any)
	require.Len(t, owners, 1)
	require.Empty(t, owners[0].(map[string]any)["keys"])
	mcp(access, 200)
	t.Setenv("OMNI_PUBLIC_URL", "https://different.example")
	mcp(access, 401)
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {tokens["refresh_token"].(string)}}
	// An unused refresh token still counts as a live grant after the access token expires.
	device.Set("expires_at", time.Now().Add(-time.Hour))
	require.NoError(t, a.app.Save(device))
	clientRecord, err := a.app.FindRecordById("mm_oauth_clients", device.GetString("oauth_client"))
	require.NoError(t, err)
	clientRecord.Set("last_used_at", time.Now().Add(-25*time.Hour))
	require.NoError(t, a.app.Save(clientRecord))
	runOAuthCleanup(t, a)
	refresh.Set("scope", "")
	rotated := tokenRequest(refresh, 200)
	require.Equal(t, "megamind", rotated["scope"])
	require.NotEqual(t, tokens["refresh_token"], rotated["refresh_token"])
	mcp(access, 401)
	mcp(rotated["access_token"].(string), 200)
	require.Equal(t, "invalid_grant", tokenRequest(refresh, 400)["error"])
	mcp(rotated["access_token"].(string), 401)
	refresh.Set("refresh_token", rotated["refresh_token"].(string))
	require.Equal(t, "invalid_grant", tokenRequest(refresh, 400)["error"])
}

func TestOmniOAuthSharedClientKeepsPartnerIdentity(t *testing.T) {
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	t.Setenv("OMNI_OAUTH_REDIRECT_ALLOWLIST", "")
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", omniAdminToken(t, a), map[string]any{"confirm": true}), 200)
	partner, err := beszelTests.CreateUserWithRole(a.app, "other-partner@example.com", "password123", "user")
	require.NoError(t, err)
	partnerToken, err := partner.NewAuthToken()
	require.NoError(t, err)

	registered := omniJSON(t, a.request("POST", oauthBase+"/register", a.token, map[string]any{
		"client_name": "Claude", "redirect_uris": []string{claudeCallback}, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"},
	}), 201)
	client := registered["client_id"].(string)
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk" // RFC 7636 Appendix B
	for _, tc := range []struct{ token, email, handle, scope, session string }{
		{a.token, a.user.Email(), "omni-user", "megamind", sessionOne},
		{partnerToken, partner.Email(), "other-partner", "unknown:scope other", sessionTwo},
	} {
		t.Run(tc.handle, func(t *testing.T) {
			q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"},
				"state": {tc.handle}, "scope": {tc.scope}, "code_challenge_method": {"S256"},
				"code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}}
			authorize := oauthBase + "/authorize?" + q.Encode()
			require.Equal(t, 200, a.request("GET", authorize, "", nil).Code)
			form := func(path, token string, values url.Values) map[string]any {
				return omniJSON(t, oauthForm(a, path, token, values), 200)
			}
			inspected := form(authorize, tc.token, url.Values{"action": {"inspect"}})
			require.Equal(t, tc.email, inspected["account"])
			approved := form(authorize, tc.token, url.Values{"action": {"approve"}})
			callback, err := url.Parse(approved["redirect_uri"].(string))
			require.NoError(t, err)
			require.Equal(t, tc.handle, callback.Query().Get("state"))
			tokens := form(oauthBase+"/token", "", url.Values{"grant_type": {"authorization_code"}, "client_id": {client},
				"redirect_uri": {claudeCallback}, "code": {callback.Query().Get("code")}, "code_verifier": {verifier}, "scope": {tc.scope}})
			require.Equal(t, "megamind", tokens["scope"])
			hello := omniHello(t, a, tokens["access_token"].(string), map[string]any{"session_id": tc.session, "label": "Claude Duet"})
			require.Equal(t, tc.handle, hello["you"].(map[string]any)["handle"])
			rotated := form(oauthBase+"/token", "", url.Values{"grant_type": {"refresh_token"}, "client_id": {client},
				"refresh_token": {tokens["refresh_token"].(string)}, "scope": {tc.scope}})
			require.Equal(t, "megamind", rotated["scope"])
			hello = omniHello(t, a, rotated["access_token"].(string), map[string]any{"session_id": tc.session, "label": "Claude Duet"})
			require.Equal(t, tc.handle, hello["you"].(map[string]any)["handle"])
		})
	}
}

func TestOmniOAuthDisabledWithoutPublicURL(t *testing.T) {
	a := newOmniTestAPI(t)
	for _, publicURL := range []string{"", "https://example.com?invalid=1"} {
		t.Setenv("OMNI_PUBLIC_URL", publicURL)
		for _, route := range []struct{ method, path string }{
			{"GET", "/.well-known/oauth-protected-resource"},
			{"GET", "/.well-known/oauth-protected-resource" + oauthMCP},
			{"GET", "/.well-known/oauth-authorization-server"},
			{"GET", "/.well-known/oauth-authorization-server/issuer"},
			{"POST", oauthBase + "/register"}, {"GET", oauthBase + "/authorize"},
			{"POST", oauthBase + "/authorize"}, {"POST", oauthBase + "/token"},
		} {
			require.Contains(t, []int{404, 503}, a.request(route.method, route.path, "", nil).Code, route.path)
		}
		r := a.request("POST", oauthMCP, "", omniRPCBody("tools/list", nil))
		require.Equal(t, 401, r.Code)
		require.Empty(t, r.Header().Get("WWW-Authenticate"))
	}
	device, _ := a.enroll(t)
	omniJSON(t, a.request("POST", oauthMCP, device, omniRPCBody("tools/list", nil)), 200)
}

func TestOmniOAuthRegistrationQuotaAndCleanup(t *testing.T) {
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	a := newOmniTestAPI(t)
	register := func() *httptest.ResponseRecorder {
		return a.request("POST", oauthBase+"/register", "", map[string]any{"redirect_uris": []string{claudeCallback}})
	}
	authorizeURL := func(id string) string {
		q := url.Values{"client_id": {id}, "redirect_uri": {claudeCallback}, "response_type": {"code"}, "state": {"state"},
			"code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}}
		return oauthBase + "/authorize?" + q.Encode()
	}
	complete := func(id string) string {
		authorize := authorizeURL(id)
		require.Equal(t, 200, a.request("GET", authorize, "", nil).Code)
		approved := omniJSON(t, oauthForm(a, authorize, a.token, url.Values{"action": {"approve"}}), 200)
		callback, err := url.Parse(approved["redirect_uri"].(string))
		require.NoError(t, err)
		grant := url.Values{"grant_type": {"authorization_code"}, "client_id": {id}, "redirect_uri": {claudeCallback},
			"code": {callback.Query().Get("code")}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"}}
		return omniJSON(t, oauthForm(a, oauthBase+"/token", "", grant), 200)["access_token"].(string)
	}
	active := omniJSON(t, register(), 201)["client_id"].(string)
	activeToken := complete(active)
	oldest := omniJSON(t, register(), 201)["client_id"].(string)
	age := func(id string, duration time.Duration) {
		_, err := a.app.DB().NewQuery(`UPDATE mm_oauth_clients SET last_used_at = {:used} WHERE client_id = {:id}`).Bind(map[string]any{
			"used": time.Now().Add(-duration).UTC().Format("2006-01-02 15:04:05.000Z"), "id": id,
		}).Execute()
		require.NoError(t, err)
	}
	age(active, 25*time.Hour)
	age(oldest, 50*time.Minute)
	expired := omniJSON(t, register(), 201)["client_id"].(string)
	age(expired, 40*time.Minute)
	_, err := a.app.DB().NewQuery(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 198)
		INSERT INTO mm_oauth_clients (id, client_id, client_name, redirect_uris, last_used_at)
		SELECT printf('fixture%08d',i), printf('client%08d',i), 'Fixture', '[]', {:used} FROM n`).Bind(map[string]any{
		"used": time.Now().Add(-30 * time.Minute).UTC().Format("2006-01-02 15:04:05.000Z"),
	}).Execute()
	require.NoError(t, err)
	newClient := omniJSON(t, register(), 201)["client_id"].(string)
	newToken := complete(newClient)
	require.Equal(t, 400, a.request("GET", authorizeURL(oldest), "", nil).Code)
	require.Equal(t, 200, a.request("GET", authorizeURL(expired), "", nil).Code)
	age(expired, 61*time.Minute)
	runOAuthCleanup(t, a)
	require.Equal(t, 400, a.request("GET", authorizeURL(expired), "", nil).Code)
	for _, token := range []string{activeToken, newToken} {
		omniJSON(t, a.request("POST", oauthMCP, token, omniRPCBody("tools/list", nil)), 200)
	}
	require.Equal(t, 200, a.request("GET", authorizeURL(active), "", nil).Code)
}

func runOAuthCleanup(t *testing.T, a *omniTestAPI) {
	t.Helper()
	for _, job := range a.app.Cron().Jobs() {
		if job.Id() == "omni-oauth-cleanup" {
			job.Run()
			return
		}
	}
	t.Fatal("OAuth cleanup job not registered")
}

// The production smoke mints a short-lived OAuth connector token from the
// server CLI; it works on /mcp like a consented connector and is revocable.
func TestOmniSmokeOAuthToken(t *testing.T) {
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	a := newOmniTestAPI(t)
	token, err := megamind.SmokeOAuthTokenForTest(a.app, a.user.Email())
	require.NoError(t, err)
	require.NotEmpty(t, omniJSON(t, a.request("POST", oauthMCP, token, omniRPCBody("tools/list", nil)), 200)["result"].(map[string]any)["tools"])
	require.NoError(t, megamind.SmokeOAuthRevokeForTest(a.app))
	require.Equal(t, 401, a.request("POST", oauthMCP, token, omniRPCBody("tools/list", nil)).Code)
	_, err = megamind.SmokeOAuthTokenForTest(a.app, "nobody@example.com")
	require.Error(t, err)
}
