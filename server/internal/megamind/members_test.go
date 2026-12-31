//go:build testing

package megamind_test

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

const testAccount = "acc_abcdefghijklmnopqrst"

// setMember is the server changing the membership of an existing user.
func setMember(t *testing.T, a *omniTestAPI, user *core.Record, role string, active bool) {
	t.Helper()
	require.NoError(t, a.app.SetMember(megamind.Member{Account: megamind.AccountForTest(a.app, user.Id), Email: user.Email(), Name: "Member", Role: role, Active: active}))
}

func failureCode(t *testing.T, err error, code string) {
	t.Helper()
	var f *megamind.Failure
	require.True(t, errors.As(err, &f), "%v", err)
	require.Equal(t, code, f.Code)
}

// Only active members get in, by browser or computer, from the moment the
// server says so.
func TestMemberGate(t *testing.T) {
	a := newOmniTestAPI(t)
	m := megamind.Member{Account: testAccount, Email: "member@example.com", Name: "Member", Role: "creator", Active: true}
	// The e-mail of a user of another account never joins the two.
	taken := m
	taken.Email = a.user.Email()
	require.ErrorIs(t, a.app.SetMember(taken), megamind.ErrUserExists)
	require.Zero(t, countRows(t, a, `SELECT count(*) FROM mm_members WHERE account='`+testAccount+`'`))
	// Someone who never was a member leaves no trace.
	never := m
	never.Active = false
	require.NoError(t, a.app.SetMember(never))
	_, err := a.app.FindAuthRecordByEmail("users", m.Email)
	require.Error(t, err)

	require.NoError(t, a.app.SetMember(m))
	user, err := a.app.FindAuthRecordByEmail("users", m.Email)
	require.NoError(t, err)
	browser, err := user.NewAuthToken()
	require.NoError(t, err)
	require.Equal(t, 200, a.request("GET", "/api/omni/devices", browser, nil).Code)
	credential := omniSecretTest(t)
	_, err = a.app.AddDevice(testAccount, omniHashTest(credential), "Member laptop")
	require.NoError(t, err)
	rev := func() int {
		return countRows(t, a, `SELECT CAST(rev AS INTEGER) FROM mm_members WHERE account='`+testAccount+`'`)
	}
	before := rev()
	require.NoError(t, a.app.SetMember(m), "repeating a membership")
	require.Equal(t, before, rev())
	require.Equal(t, 200, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", nil)).Code)

	m.Active = false
	require.NoError(t, a.app.SetMember(m))
	require.Equal(t, "not_a_member", omniJSON(t, a.request("GET", "/api/omni/devices", browser, nil), 403)["error"].(map[string]any)["code"])
	for _, route := range []struct {
		method, path string
		body         any
	}{{"POST", "/api/omni/mcp", omniRPCBody("initialize", nil)}, {"GET", "/api/omni/events", nil}, {"GET", "/api/omni/me/device-prefs", nil}} {
		require.Equal(t, 401, a.request(route.method, route.path, credential, route.body).Code, route.path)
	}
	_, err = a.app.AddDevice(testAccount, omniHashTest(omniSecretTest(t)), "Member laptop")
	failureCode(t, err, "not_a_member")

	m.Active = true
	require.NoError(t, a.app.SetMember(m))
	require.Equal(t, 200, a.request("GET", "/api/omni/devices", browser, nil).Code)
	require.Equal(t, 401, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", nil)).Code, "a rejoin does not revive old computers")
	again, err := a.app.FindAuthRecordByEmail("users", m.Email)
	require.NoError(t, err)
	require.Equal(t, user.Id, again.Id, "a rejoin keeps the user")
}

func TestAddDevice(t *testing.T) {
	a := newOmniTestAPI(t)
	m := megamind.Member{Account: testAccount, Email: "device@example.com", Name: "Member", Role: "creator", Active: true}
	require.NoError(t, a.app.SetMember(m))
	credential := omniSecretTest(t)
	hash := omniHashTest(credential)
	_, err := a.app.AddDevice("acc_bcdefghijklmnopqrstu", hash, "workstation Megamind")
	failureCode(t, err, "not_a_member")
	_, err = a.app.AddDevice(testAccount, "ABC", "workstation Megamind")
	failureCode(t, err, "invalid_request")
	_, err = a.app.AddDevice(testAccount, hash, "short")
	failureCode(t, err, "invalid_request")
	first, err := a.app.AddDevice(testAccount, hash, "workstation Megamind")
	require.NoError(t, err)
	user, err := a.app.FindAuthRecordByEmail("users", m.Email)
	require.NoError(t, err)
	require.Equal(t, megamind.Device{ID: first.ID, User: user.Id, Role: "creator"}, first)
	require.NotEmpty(t, first.ID)
	// A repeated call (lost answer) gets the same device, with today's role.
	m.Role = "owner"
	require.NoError(t, a.app.SetMember(m))
	user, err = a.app.FindRecordById("users", user.Id)
	require.NoError(t, err)
	require.Equal(t, "user", user.GetString("role"))
	again, err := a.app.AddDevice(testAccount, hash, "workstation Megamind")
	require.NoError(t, err)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, "owner", again.Role)
	// Nobody else can register the same credential.
	_, err = a.app.AddDevice(megamind.AccountForTest(a.app, a.user.Id), hash, "workstation Megamind")
	failureCode(t, err, "conflict")

	init := omniJSON(t, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", nil)), 200)
	features := init["result"].(map[string]any)["capabilities"].(map[string]any)["omni"].(map[string]any)["features"]
	require.Contains(t, features, "account_login")
	require.Contains(t, features, "member_gate")
	a.tool(t, credential, "hello", map[string]any{"session_id": sessionOne, "project_id": "test", "harness": "pi", "label": "Test directory device"})

	// Signing out everywhere ends the computers registered before it, however
	// often the server repeats it, and none registered after.
	stream := omniOpenEventStream(t, a, credential, 5*time.Second)
	m.SignedOut = time.Now()
	require.NoError(t, a.app.SetMember(m))
	_, err = stream.ReadByte()
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 401, a.request("POST", "/api/omni/mcp", credential, omniRPCBody("initialize", nil)).Code)
	_, err = a.app.AddDevice(testAccount, hash, "workstation Megamind")
	failureCode(t, err, "conflict")
	// lint:testclock two rows with their own millisecond
	time.Sleep(2 * time.Millisecond)
	later := omniSecretTest(t)
	_, err = a.app.AddDevice(testAccount, omniHashTest(later), "workstation Megamind")
	require.NoError(t, err)
	require.NoError(t, a.app.SetMember(m))
	require.Equal(t, 200, a.request("POST", "/api/omni/mcp", later, omniRPCBody("initialize", nil)).Code)

	for range 8 {
		_, err = a.app.AddDevice(testAccount, omniHashTest(omniSecretTest(t)), "workstation Megamind")
		require.NoError(t, err)
	}
	_, err = a.app.AddDevice(testAccount, omniHashTest(omniSecretTest(t)), "workstation Megamind")
	failureCode(t, err, "rate_limited")
}

func TestMemberRemovalRevokesSessionsAndWork(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("OMNI_OAUTH_REDIRECT_ALLOWLIST", "")
	credential, device := a.enroll(t)
	a.tool(t, credential, "hello", map[string]any{"session_id": sessionOne, "harness": "pi", "project_id": "test", "label": "Test local session"})
	client := omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{"client_name": "Directory test", "redirect_uris": []string{claudeCallback}, "token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}}), 201)["client_id"].(string)
	resource := "https://mainframe.example" + oauthMCP
	q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"}, "state": {"directory-test"}, "resource": {resource}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}}
	code := func() string {
		approved := oauthForm(a, oauthBase+"/authorize?"+q.Encode(), a.token, url.Values{"action": {"approve"}})
		require.Equal(t, 303, approved.Code, approved.Body.String())
		callback, err := url.Parse(approved.Header().Get("Location"))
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
	stream := omniOpenEventStream(t, a, credential, 5*time.Second)
	setMember(t, a, a.user, "creator", false)
	_, err := stream.ReadByte()
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 403, a.request("GET", "/api/omni/devices", a.token, nil).Code)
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
	setMember(t, a, a.user, "creator", true)
	require.Equal(t, 401, a.request("POST", oauthMCP, credential, omniRPCBody("initialize", nil)).Code)
}

// A directory member whose email local-part is not a valid handle still gets
// an addressable handle (Lumen showed "You: @ (gabrielrm.email)").
func TestDirectoryMemberGetsHandle(t *testing.T) {
	a := newOmniTestAPI(t)
	taken := omniChatUser(t, a, "other@example.com", "ana-paula")
	_ = taken
	require.NoError(t, a.app.SetMember(megamind.Member{Account: testAccount, Email: "ana.paula@example.com", Name: "Member", Role: "creator", Active: true}))
	member, err := a.app.FindAuthRecordByEmail("users", "ana.paula@example.com")
	require.NoError(t, err)
	require.Equal(t, "ana-paula-2", member.GetString("handle"))
	token, _ := a.enroll(t)
	require.Contains(t, omniChatMemberHandles(t, a, token), "ana-paula-2")
	// An explicit handle is never replaced on a later revision.
	member.Set("handle", "anap")
	require.NoError(t, a.app.Save(member))
	require.NoError(t, a.app.SetMember(megamind.Member{Account: testAccount, Email: "ana.paula@example.com", Name: "Member", Role: "creator", Active: true}))
	member, err = a.app.FindAuthRecordByEmail("users", "ana.paula@example.com")
	require.NoError(t, err)
	require.Equal(t, "anap", member.GetString("handle"))
}

// Members synced before handles were assigned get one at the next start.
func TestDirectoryBackfillHandles(t *testing.T) {
	a := newOmniTestAPI(t)
	require.NoError(t, a.app.SetMember(megamind.Member{Account: testAccount, Email: "gabriel.rm@example.com", Name: "Member", Role: "creator", Active: true}))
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
	a := newOmniTestAPI(t)
	m := megamind.Member{Account: testAccount, Email: "new.member@example.com", Name: "Member", Role: "creator", Active: true}
	require.NoError(t, a.app.SetMember(m))
	m.Active = false
	require.NoError(t, a.app.SetMember(m))
	user, err := a.app.FindAuthRecordByEmail("users", m.Email)
	require.NoError(t, err)
	user.Set("handle", "")
	require.NoError(t, a.app.Save(user))
	megamind.DirectoryBackfillHandlesForTest(a.app)
	member, err := a.app.FindAuthRecordByEmail("users", "new.member@example.com")
	require.NoError(t, err)
	require.Empty(t, member.GetString("handle"))
	require.NoError(t, a.app.SetMember(megamind.Member{Account: testAccount, Email: "new.member@example.com", Name: "Member", Role: "creator", Active: true}))
	member, err = a.app.FindAuthRecordByEmail("users", "new.member@example.com")
	require.NoError(t, err)
	require.Equal(t, "new-member", member.GetString("handle"))
}

func countRows(t *testing.T, a *omniTestAPI, query string) (n int) {
	t.Helper()
	require.NoError(t, a.app.DB().NewQuery(query).Row(&n))
	return
}

// `megamind admin` writes to the same file from another process. Both wait for
// their turn; neither fails.
func TestCompanyFileHasTwoWriters(t *testing.T) {
	a := newOmniTestAPI(t)
	db, err := sql.Open("sqlite", filepath.Join(a.app.DataDir(), "data.db")+"?_pragma=busy_timeout(10000)")
	require.NoError(t, err)
	defer db.Close()
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
				if _, err := db.Exec(`UPDATE users SET updated=updated`); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	for i := range 60 {
		require.NoError(t, a.app.SetMember(megamind.Member{Account: fmt.Sprintf("acc_%020d", i), Email: fmt.Sprintf("p%d@example.com", i), Role: "creator", Active: true}))
	}
	close(stop)
	require.NoError(t, <-done)
}

// What two people wrote to each other stays readable after one of them leaves,
// only to the other one, and nothing new reaches who left.
func TestConversationWithWhoLeft(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	enzo, _, his := omniChatPartner(t, a, "enzo@example.com", "enzo", "Enzo laptop")
	_, _, third := omniChatPartner(t, a, "rita@example.com", "rita", "Rita laptop")
	mine, theirs, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	a.register(t, token, map[string]any{"session_id": mine, "label": "my session", "harness": "pi"})
	a.register(t, his, map[string]any{"session_id": theirs, "label": "his session", "harness": "pi"})
	a.register(t, third, map[string]any{"session_id": other, "label": "third session", "harness": "pi"})
	a.v8(t, token, "send_message", map[string]any{"session_id": mine, "to": "@enzo", "project": "home", "body": "before he left"})

	people := func() string {
		return fmt.Sprint(a.tool(t, token, "who", map[string]any{"session_id": mine})["people"])
	}
	require.Contains(t, people(), "enzo")
	setMember(t, a, enzo, "creator", false)
	require.NotContains(t, people(), "enzo")
	require.Contains(t, people(), "rita")
	page, _ := a.v8(t, token, "read_inbox", map[string]any{"session_id": mine, "with": "@enzo"})
	require.Contains(t, fmt.Sprint(page["items"]), "before he left")
	require.Equal(t, "not_found", a.v8Error(t, token, "send_message", map[string]any{"session_id": mine, "to": "@enzo", "project": "home", "body": "x"})["code"])
	require.Equal(t, "not_found", a.v8Error(t, third, "read_inbox", map[string]any{"session_id": other, "with": "@enzo"})["code"])
	require.Equal(t, "not_found", a.v8Error(t, token, "read_inbox", map[string]any{"session_id": mine, "with": "@nobody"})["code"])
	require.Equal(t, 401, a.mcpCall(his, "read_inbox", map[string]any{"session_id": theirs, "with": "@gabriel"}).Code)
}
