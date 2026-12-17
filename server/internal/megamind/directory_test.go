package megamind_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/golang-jwt/jwt/v5"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const directoryTestAccount = "acc_abcdefghijklmnopqrst"
const directoryTestPath = "/api/omni/directory/members"

func directoryTestHub(t *testing.T) (*omniTestAPI, ed25519.PrivateKey) {
	t.Setenv("MEGAMIND_TENANT", "omni")
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	t.Setenv("MEGAMIND_MEMBER_GATE", "0")
	t.Setenv("MEGAMIND_DIRECTORY_CUTOVER", "")
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	t.Setenv("MEGAMIND_DIRECTORY_KEY", base64.StdEncoding.EncodeToString(pub))
	return newOmniTestAPI(t), key
}

func directorySigned(a *omniTestAPI, key ed25519.PrivateKey, method, path string, ts int64, signedBody, sentBody string) *httptest.ResponseRecorder {
	msg := fmt.Sprintf("megamind-directory-v1\nomni\n%s\n%s\n%d\n%x", method, path, ts, sha256.Sum256([]byte(signedBody)))
	r := httptest.NewRequest(method, "https://mainframe.example"+path, strings.NewReader(sentBody))
	r.Header.Set("Authorization", fmt.Sprintf("MegamindDirectory ts=%d,sig=%s", ts, base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(msg)))))
	w := httptest.NewRecorder()
	a.mux.ServeHTTP(w, r)
	return w
}

func directoryPut(t *testing.T, a *omniTestAPI, key ed25519.PrivateKey, rev int64, email, role, state string) {
	t.Helper()
	body := fmt.Sprintf(`{"rev":%d,"email":%q,"name":"Member","role":%q,"state":%q}`, rev, email, role, state)
	omniJSON(t, directorySigned(a, key, "PUT", directoryTestPath+"/"+directoryTestAccount, time.Now().Unix(), body, body), 200)
}

func TestDirectorySyncAndGate(t *testing.T) {
	a, key := directoryTestHub(t)
	path := directoryTestPath + "/" + directoryTestAccount
	now := time.Now().Unix()
	body := func(rev int, state string) string {
		return fmt.Sprintf(`{"rev":%d,"email":"member@example.com","name":"Member","role":"creator","state":%q}`, rev, state)
	}
	signed := func(ts int64, sign, sent string) *httptest.ResponseRecorder {
		return directorySigned(a, key, "PUT", path, ts, sign, sent)
	}
	require.Equal(t, 413, signed(now, "", strings.Repeat("x", (8<<10)+1)).Code)
	require.Equal(t, "stale_signature", omniJSON(t, signed(now-301, body(1, "active"), body(1, "active")), 401)["error"])
	require.Equal(t, "bad_signature", omniJSON(t, signed(now, body(1, "active"), body(2, "active")), 401)["error"])
	require.Equal(t, "link_required", omniJSON(t, signed(now, strings.ReplaceAll(body(1, "active"), "member@example.com", a.user.Email()), strings.ReplaceAll(body(1, "active"), "member@example.com", a.user.Email())), 409)["error"])
	first := omniJSON(t, signed(now, body(1, "active"), body(1, "active")), 200)
	member, err := a.app.FindAuthRecordByEmail("users", "member@example.com")
	require.NoError(t, err)
	token, err := member.NewAuthToken()
	require.NoError(t, err)
	require.Equal(t, 200, a.request("GET", "/api/omni/devices", token, nil).Code)
	omniJSON(t, signed(now, body(3, "removed"), body(3, "removed")), 200)
	require.Equal(t, first, omniJSON(t, signed(now, body(1, "active"), body(1, "active")), 200))
	require.Equal(t, true, omniJSON(t, signed(now+1, body(1, "active"), body(1, "active")), 200)["stale"])
	require.Equal(t, "rev_conflict", omniJSON(t, signed(now, body(3, "active"), body(3, "active")), 409)["error"])
	require.Equal(t, 401, a.request("GET", "/api/omni/devices", token, nil).Code)
	member, err = a.app.FindRecordById("users", member.Id)
	require.NoError(t, err)
	token, err = member.NewAuthToken()
	require.NoError(t, err)
	require.Equal(t, 200, a.request("GET", "/api/omni/devices", token, nil).Code)
	credential, _ := a.enroll(t)
	t.Setenv("MEGAMIND_MEMBER_GATE", "1")
	require.Equal(t, "not_a_member", omniJSON(t, a.request("GET", "/api/omni/devices", token, nil), 403)["error"].(map[string]any)["code"])
	require.Equal(t, 200, a.request("GET", "/api/omni/devices", a.token, nil).Code)
	t.Setenv("MEGAMIND_DIRECTORY_CUTOVER", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	require.Equal(t, "not_a_member", omniJSON(t, a.request("GET", "/api/omni/devices", a.token, nil), 403)["error"].(map[string]any)["code"])
	for _, route := range []struct {
		method, path string
		body         any
	}{{"POST", "/api/omni/mcp", omniRPCBody("initialize", nil)}, {"GET", "/api/omni/inbox", nil}, {"GET", "/api/omni/events", nil}} {
		require.Equal(t, "not_a_member", omniJSON(t, a.request(route.method, route.path, credential, route.body), 403)["error"].(map[string]any)["code"])
	}
	require.Equal(t, "not_a_member", omniJSON(t, a.request("GET", "/api/collections/mm_chat_messages/records", a.token, nil), 403)["error"])
	omniJSON(t, signed(now, body(4, "active"), body(4, "active")), 200)
	require.Equal(t, 200, a.request("GET", "/api/omni/devices", token, nil).Code)
}

func TestDirectoryExchange(t *testing.T) {
	a, key := directoryTestHub(t)
	pub, signer, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	var jwksRequests atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			origin := "http://" + r.Host
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": origin, "jwks_uri": origin + "/jwks"})
		case "/jwks":
			jwksRequests.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": "test", "kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "x": base64.RawURLEncoding.EncodeToString(pub)}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer issuer.Close()
	t.Setenv("MEGAMIND_SITE_ISSUER", issuer.URL)
	t.Setenv("MEGAMIND_ALLOW_LOCAL_HTTP", "1")
	var rev, generation int64 = 1, 0
	assertion := func(sub, aud, id, hash string, expires time.Time) string {
		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"iss": issuer.URL, "sub": sub, "aud": aud, "azp": "megamind-app", "purpose": "device_exchange", "membership_rev": rev, "session_generation": generation, "jti": id, "cnf": map[string]string{"credential_hash": hash}, "exp": expires.Unix(), "iat": expires.Add(-120 * time.Second).Unix()})
		token.Header["typ"], token.Header["kid"] = "megamind-exchange+jwt", "test"
		signed, err := token.SignedString(signer)
		require.NoError(t, err)
		return signed
	}
	const email = "exchange@example.com"
	directoryPut(t, a, key, 1, email, "creator", "active")
	expires := time.Now().Add(110 * time.Second)
	credential := omniSecretTest(t)
	hash := omniHashTest(credential)
	other := omniHashTest(omniSecretTest(t))
	submit := func(assertion, hash string, status int) map[string]any {
		return omniJSON(t, a.request("POST", "/api/omni/devices/exchange", "", map[string]string{"assertion": assertion, "credential_hash": hash, "label": "workstation Megamind"}), status)
	}
	unusedHash := omniHashTest(omniSecretTest(t))
	beforeLogout := assertion(directoryTestAccount, "hub:omni", "before-logout", unusedHash, expires)

	valid := assertion(directoryTestAccount, "hub:omni", "jti-1", hash, expires)
	require.Equal(t, "invalid_assertion", submit(assertion(directoryTestAccount, "hub:arca", "jti-1", hash, expires), hash, 401)["error"].(map[string]any)["code"])
	require.Equal(t, "invalid_assertion", submit(assertion(directoryTestAccount, "hub:omni", "jti-1", hash, time.Now().Add(-time.Second)), hash, 401)["error"].(map[string]any)["code"])
	require.Equal(t, "not_a_member", submit(assertion("acc_bcdefghijklmnopqrstu", "hub:omni", "jti-1", hash, expires), hash, 403)["error"])
	checkRegistration := func(offset int64, want bool) {
		t.Helper()
		out := directorySigned(a, key, "GET", directoryTestPath, time.Now().Unix()+offset, "", "")
		require.Equal(t, 200, out.Code)
		var list []map[string]any
		require.NoError(t, json.Unmarshal(out.Body.Bytes(), &list))
		require.Len(t, list, 1)
		require.Equal(t, directoryTestAccount, list[0]["account"])
		_, seen := list[0]["has_exchange_device"]
		require.Equal(t, want, seen)
		require.NotContains(t, out.Body.String(), "workstation")
	}
	checkRegistration(0, false)
	first := submit(valid, hash, 200)
	checkRegistration(10, true)
	require.NotEmpty(t, first["device_id"])
	user, err := a.app.FindAuthRecordByEmail("users", email)
	require.NoError(t, err)
	require.Equal(t, user.Id, first["user"])
	require.Equal(t, "creator", first["role"])
	directoryPut(t, a, key, 2, email, "owner", "active")
	user, err = a.app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.Equal(t, "user", user.GetString("role"))
	require.Equal(t, first, submit(valid, hash, 200))
	require.Equal(t, "invalid_assertion", submit(valid, other, 401)["error"].(map[string]any)["code"])
	require.Equal(t, "assertion_used", submit(assertion(directoryTestAccount, "hub:omni", "jti-1", other, expires), other, 409)["error"].(map[string]any)["code"])
	require.Equal(t, "credential_conflict", submit(assertion(directoryTestAccount, "hub:omni", "jti-2", hash, expires), hash, 409)["error"].(map[string]any)["code"])
	require.EqualValues(t, 1, jwksRequests.Load())
	t.Setenv("MEGAMIND_MEMBER_GATE", "1")
	init := omniJSON(t, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", nil)), 200)
	features := init["result"].(map[string]any)["capabilities"].(map[string]any)["omni"].(map[string]any)["features"]
	require.Contains(t, features, "account_login")
	require.Contains(t, features, "member_gate")
	a.tool(t, credential, "hello", map[string]any{"session_id": sessionOne, "project_id": "test", "harness": "pi", "label": "Test directory device"})
	logoutBody := `{"generation":1}`
	omniJSON(t, directorySigned(a, key, "POST", directoryTestPath+"/"+directoryTestAccount+"/sessions/revoke", time.Now().Unix(), logoutBody, logoutBody), 200)
	require.Equal(t, "invalid_assertion", submit(beforeLogout, unusedHash, 401)["error"].(map[string]any)["code"])
	checkRegistration(20, false)
	generation, rev = 1, 2
	beforeRejoin := assertion(directoryTestAccount, "hub:omni", "before-rejoin", unusedHash, expires)
	directoryPut(t, a, key, 3, email, "owner", "removed")
	require.Equal(t, "not_a_member", submit(valid, hash, 403)["error"])
	require.Equal(t, 401, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", nil)).Code)
	directoryPut(t, a, key, 4, email, "owner", "active")
	require.Equal(t, "invalid_assertion", submit(beforeRejoin, unusedHash, 401)["error"].(map[string]any)["code"])
	rev = 4
	require.NotEmpty(t, submit(assertion(directoryTestAccount, "hub:omni", "after-rejoin", unusedHash, expires), unusedHash, 200)["device_id"])

}

func TestDirectoryRemovalRevokesSessionsAndWork(t *testing.T) {
	a, key := directoryTestHub(t)
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	t.Setenv("OMNI_OAUTH_REDIRECT_ALLOWLIST", "")
	cli := megamind.DirectoryCommand(a.app)
	cli.SetArgs([]string{"link", directoryTestAccount, a.user.Id})
	require.NoError(t, cli.Execute())
	links := directorySigned(a, key, "GET", directoryTestPath, time.Now().Unix(), "", "")
	require.Equal(t, 200, links.Code, links.Body.String())
	require.JSONEq(t, `[{"account":"`+directoryTestAccount+`","rev":0,"role":"creator","state":"active"}]`, links.Body.String())
	directoryPut(t, a, key, 1, a.user.Email(), "creator", "active")
	credential, device := a.enroll(t)
	a.tool(t, credential, "hello", map[string]any{"session_id": sessionOne, "harness": "pi", "project_id": "test", "label": "Test local session"})
	client := omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{"client_name": "Directory test", "redirect_uris": []string{claudeCallback}, "token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}}), 201)["client_id"].(string)
	resource := "https://mainframe.example" + oauthMCP
	q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"}, "state": {"directory-test"}, "resource": {resource}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}}
	code := func() string {
		approved := omniJSON(t, oauthForm(a, oauthBase+"/authorize?"+q.Encode(), a.token, url.Values{"action": {"approve"}}), 200)
		callback, err := url.Parse(approved["redirect_uri"].(string))
		require.NoError(t, err)
		return callback.Query().Get("code")
	}
	grant := url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {claudeCallback}, "code": {code()}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"}, "resource": {resource}}
	tokens := omniJSON(t, oauthForm(a, oauthBase+"/token", "", grant), 200)
	grant.Set("code", code())
	insert := func(name string, fields map[string]any) *core.Record {
		c, err := a.app.FindCollectionByNameOrId(name)
		require.NoError(t, err)
		r := core.NewRecord(c)
		for k, v := range fields {
			r.Set(k, v)
		}
		require.NoError(t, a.app.Save(r))
		return r
	}
	now := time.Now()
	command := func(status string) *core.Record {
		return insert("mm_device_commands", map[string]any{"actor": a.user.Id, "device": device, "status": status})
	}
	queued, running, done := command("queued"), command("running"), command("done")
	operator := insert("mm_operator_grants", map[string]any{"actor": a.user.Id, "oauth_client_id": client})
	enrollment := insert("mm_device_enrollments", map[string]any{"approving_user": a.user.Id, "status": "approved", "label": "unclaimed desktop", "credential_hash": omniHashTest("unclaimed desktop"), "code_hash": omniHashTest("unclaimed approval code"), "expires_at": now.Add(time.Hour), "retain_until": now.Add(time.Hour)})
	task := insert("mm_requests", map[string]any{"from_session": sessionOne, "to_kind": "actor", "to_value": a.user.Id, "title": "Claimed task", "body": "Test the claim release", "status": "sent", "request_id": requestIDOne, "updated_at": now, "expires_at": now.Add(time.Hour), "board_state": "claimed", "claim_session": sessionOne, "revision": 2})
	stream := omniOpenEventStream(t, a, credential, 5*time.Second)
	directoryPut(t, a, key, 2, a.user.Email(), "creator", "removed")
	_, err := stream.ReadByte()
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 401, a.request("GET", "/api/omni/devices", a.token, nil).Code)
	for _, bearer := range []string{credential, tokens["access_token"].(string)} {
		require.Equal(t, 401, a.request("POST", oauthMCP, bearer, omniRPCBody("initialize", nil)).Code)
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "resource": {resource}, "refresh_token": {tokens["refresh_token"].(string)}}
	require.Equal(t, "invalid_grant", omniJSON(t, oauthForm(a, oauthBase+"/token", "", refresh), 400)["error"])
	require.Equal(t, "invalid_grant", omniJSON(t, oauthForm(a, oauthBase+"/token", "", grant), 400)["error"])
	_, err = a.app.FindRecordById("mm_device_enrollments", enrollment.Id)
	require.Error(t, err)
	for _, command := range []*core.Record{queued, running, done} {
		fresh, err := a.app.FindRecordById(command.Collection(), command.Id)
		require.NoError(t, err)
		expected := "cancelled"
		if command.Id == done.Id {
			expected = "done"
		}
		require.Equal(t, expected, fresh.GetString("status"))
	}
	grantRow, err := a.app.FindRecordById(operator.Collection(), operator.Id)
	require.NoError(t, err)
	require.False(t, grantRow.GetDateTime("revoked_at").IsZero())
	agent, err := a.app.FindFirstRecordByFilter("mm_agents", "session_id={:id}", dbx.Params{"id": sessionOne})
	require.NoError(t, err)
	require.True(t, agent.GetBool("closed"))
	task, err = a.app.FindRecordById("mm_requests", task.Id)
	require.NoError(t, err)
	require.Equal(t, "open", task.GetString("board_state"))
	require.Empty(t, task.GetString("claim_session"))
	require.Equal(t, 3, task.GetInt("revision"))
	var outbox int
	require.NoError(t, a.app.DB().NewQuery(`SELECT count(*) FROM mm_directory_outbox WHERE kind='member_removed' AND slug='omni' AND user={:user} AND account={:account} AND rev=2`).Bind(dbx.Params{"user": a.user.Id, "account": directoryTestAccount}).Row(&outbox))
	require.Equal(t, 1, outbox)
	directoryPut(t, a, key, 3, a.user.Email(), "creator", "active")
	require.Equal(t, 401, a.request("POST", oauthMCP, credential, omniRPCBody("initialize", nil)).Code)
	cli = megamind.DirectoryCommand(a.app)
	cli.SetArgs([]string{"enforce-directory"})
	require.NoError(t, cli.Execute())
	t.Setenv("MEGAMIND_MEMBER_GATE", "0")
	health := omniJSON(t, a.request("GET", "/api/health", "", nil), 200)["directory"].(map[string]any)
	require.Equal(t, true, health["enforced"])
	require.Contains(t, health["features"], "member_gate")
}

func TestDirectoryRegisteredPrefixAndSessionRevoke(t *testing.T) {
	t.Setenv("MEGAMIND_API_PREFIX", "/api/registered")
	a, key := directoryTestHub(t)
	root := "/api/registered/directory/members"
	path := root + "/" + directoryTestAccount
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "0")
	body := `{"rev":9223372036854775807,"email":"prefix@example.com","name":"Member","role":"creator","state":"active"}`
	stamp := time.Now().Unix()
	disabled := directorySigned(a, key, "PUT", path, stamp, body, body)
	require.Equal(t, "feature_disabled", omniJSON(t, disabled, 501)["error"].(map[string]any)["code"])
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	omniJSON(t, directorySigned(a, key, "PUT", path, stamp, body, body), 200)
	member, err := a.app.FindAuthRecordByEmail("users", "prefix@example.com")
	require.NoError(t, err)
	token, err := member.NewAuthToken()
	require.NoError(t, err)
	require.Equal(t, 200, a.request("GET", "/api/registered/devices", token, nil).Code)
	revoke := func() { omniJSON(t, directorySigned(a, key, "POST", path+"/sessions/revoke", stamp, "", ""), 200) }
	revoke()
	require.Equal(t, 401, a.request("GET", "/api/registered/devices", token, nil).Code)
	member, err = a.app.FindRecordById("users", member.Id)
	require.NoError(t, err)
	newToken, err := member.NewAuthToken()
	require.NoError(t, err)
	revoke()
	require.Equal(t, 200, a.request("GET", "/api/registered/devices", newToken, nil).Code)
	listed := directorySigned(a, key, "GET", root, stamp, "", "")
	require.Equal(t, 200, listed.Code)
	require.Contains(t, listed.Body.String(), `"rev":9223372036854775807`)
	require.Contains(t, listed.Body.String(), `"state":"active"`)
}

func TestDirectoryRegistrationProof(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "arca-test")
	t.Setenv("MEGAMIND_REGISTRATION_SECRET", "local-registration-fixture")
	a := newOmniTestAPI(t)
	const path = "/api/arca-test/directory/verify"
	out := omniJSON(t, a.request("POST", path, "", map[string]string{"nonce": "fixture-Nonce_1234"}), 200)
	require.Equal(t, "arca-test", out["tenant"])
	require.Equal(t, "a01d0b8bddbf9657d758e0f089bd26ad405544751a1d9002e225912a363a17cf", out["hmac"])
	require.Equal(t, 400, a.request("POST", path, "", map[string]string{"nonce": ""}).Code)
	t.Setenv("MEGAMIND_REGISTRATION_SECRET", "")
	require.Equal(t, 404, a.request("POST", path, "", map[string]string{"nonce": "fixture-Nonce_1234"}).Code)
}

func TestDirectoryDeregistration(t *testing.T) {
	a, key := directoryTestHub(t)
	credential, _ := a.enroll(t)
	const path = "/api/omni/directory/deregister"
	const devices = "/api/omni/devices"
	const mcp = "/api/omni/mcp"
	require.Equal(t, 200, a.request("GET", devices, a.token, nil).Code)
	require.Equal(t, 200, a.request("POST", mcp, credential, omniRPCBody("initialize", nil)).Code)
	require.Equal(t, 401, a.request("POST", path, a.token, nil).Code)
	stamp := time.Now().Unix()
	for _, ts := range []int64{stamp, stamp, stamp + 1} {
		require.Equal(t, true, omniJSON(t, directorySigned(a, key, "POST", path, ts, "", ""), 200)["deregistered"])
	}
	require.Equal(t, 410, a.request("GET", devices, a.token, nil).Code)
	require.Equal(t, 410, a.request("POST", mcp, credential, omniRPCBody("initialize", nil)).Code)
	require.Equal(t, 410, a.request("GET", "/api/omni/auth/oidc/start", "", nil).Code)
	require.Equal(t, 410, a.request("POST", "/api/collections/users/auth-with-password", "", nil).Code)
	_, err := a.app.FindAuthRecordByToken(a.token, core.TokenTypeAuth)
	require.Error(t, err, "the browser token key must actually be rotated")
}

// A directory member whose email local-part is not a valid handle still gets
// an addressable handle (Lumen showed "You: @ (gabrielrm.email)").
func TestDirectoryMemberGetsHandle(t *testing.T) {
	a, key := directoryTestHub(t)
	taken := omniChatUser(t, a, "other@example.com", "ana-paula")
	_ = taken
	directoryPut(t, a, key, 1, "ana.paula@example.com", "creator", "active")
	member, err := a.app.FindAuthRecordByEmail("users", "ana.paula@example.com")
	require.NoError(t, err)
	require.Equal(t, "ana-paula-2", member.GetString("handle"))
	token, _ := a.enroll(t)
	require.Contains(t, omniChatMemberHandles(t, a, token), "ana-paula-2")
	// An explicit handle is never replaced on a later revision.
	member.Set("handle", "anap")
	require.NoError(t, a.app.Save(member))
	directoryPut(t, a, key, 2, "ana.paula@example.com", "creator", "active")
	member, err = a.app.FindAuthRecordByEmail("users", "ana.paula@example.com")
	require.NoError(t, err)
	require.Equal(t, "anap", member.GetString("handle"))
}

// Members synced before handles were assigned get one at the next start.
func TestDirectoryBackfillHandles(t *testing.T) {
	a, key := directoryTestHub(t)
	directoryPut(t, a, key, 1, "gabriel.rm@example.com", "creator", "active")
	member, err := a.app.FindAuthRecordByEmail("users", "gabriel.rm@example.com")
	require.NoError(t, err)
	member.Set("handle", "")
	require.NoError(t, a.app.Save(member))
	megamind.DirectoryBackfillHandlesForTest(a.app)
	member, err = a.app.FindAuthRecordByEmail("users", "gabriel.rm@example.com")
	require.NoError(t, err)
	require.Equal(t, "gabriel-rm", member.GetString("handle"))
}

func TestDirectoryRemovedMemberDoesNotTakeHandle(t *testing.T) {
	a, key := directoryTestHub(t)
	directoryPut(t, a, key, 1, "new.member@example.com", "creator", "removed")
	megamind.DirectoryBackfillHandlesForTest(a.app)
	member, err := a.app.FindAuthRecordByEmail("users", "new.member@example.com")
	require.NoError(t, err)
	require.Empty(t, member.GetString("handle"))
	directoryPut(t, a, key, 2, "new.member@example.com", "creator", "active")
	member, err = a.app.FindAuthRecordByEmail("users", "new.member@example.com")
	require.NoError(t, err)
	require.Equal(t, "new-member", member.GetString("handle"))
}
