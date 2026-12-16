//go:build testing

package megamind_test

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

const operatorGrants = "/api/omni/me/operator-grants"
const operatorCommands = "/api/omni/device/commands"

func operatorConsent(t *testing.T, a *omniTestAPI) (string, func(string, string) *httptest.ResponseRecorder, string) {
	t.Helper()
	t.Setenv("OMNI_PUBLIC_URL", "https://mainframe.example")
	client := omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{"client_name": "Duet", "redirect_uris": []string{claudeCallback}}), 201)["client_id"].(string)
	q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"}, "state": {"test"}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "scope": {"megamind open close read speak attach"}}
	path := oauthBase + "/authorize?" + q.Encode()
	return client, func(token, scope string) *httptest.ResponseRecorder {
		return oauthForm(a, path, token, url.Values{"action": {"approve"}, "operator_scopes": {scope}})
	}, path
}

func operatorRedeem(t *testing.T, a *omniTestAPI, client string, r *httptest.ResponseRecorder) string {
	t.Helper()
	redirect, err := url.Parse(omniJSON(t, r, 200)["redirect_uri"].(string))
	require.NoError(t, err)
	token := omniJSON(t, oauthForm(a, oauthBase+"/token", "", url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {claudeCallback}, "code": {redirect.Query().Get("code")}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"}}), 200)
	return token["access_token"].(string)
}

func TestOmniOperatorConsentFailsClosed(t *testing.T) {
	for _, mode := range []string{"AUTO_LOGIN", "BESZEL_HUB_TRUSTED_AUTH_HEADER"} {
		t.Run(mode, func(t *testing.T) {
			a := newOmniTestAPI(t)
			_, approve, path := operatorConsent(t, a)
			t.Setenv(mode, "enabled")
			page := a.request("GET", path, "", nil)
			require.Equal(t, 200, page.Code)
			require.Contains(t, page.Body.String(), "Permissões de operador indisponíveis neste servidor.")
			require.NotContains(t, page.Body.String(), `type="checkbox"`)
			omniJSON(t, approve(a.token, "open"), 403)
			omniJSON(t, approve(a.token, ""), 200)
			require.Empty(t, omniJSON(t, a.request("GET", operatorGrants, a.token, nil), 200)["items"])
		})
	}
}

func TestOmniOperatorGrants(t *testing.T) {
	a := newOmniTestAPI(t)
	pi, _ := a.enroll(t)
	client, approve, path := operatorConsent(t, a)
	page := a.request("GET", path, "", nil)
	require.Equal(t, 200, page.Code)
	require.Equal(t, 5, strings.Count(page.Body.String(), `type="checkbox"`))
	require.NotContains(t, page.Body.String(), ` checked`)
	require.Equal(t, 401, approve(pi, "close").Code)
	require.Contains(t, []int{404, 405}, a.request("POST", operatorGrants, pi, map[string]any{"oauth_client_id": client, "scopes": []string{"close"}}).Code)
	duet := operatorRedeem(t, a, client, approve(a.token, ""))
	list := func(token string) []any {
		return omniJSON(t, a.request("GET", operatorGrants, token, nil), 200)["items"].([]any)
	}
	require.Empty(t, list(duet))
	require.Equal(t, 401, approve(duet, "close").Code)
	tools := func() []any {
		return omniJSON(t, a.request("POST", oauthMCP, duet, omniRPCBody("tools/list", nil)), 200)["result"].(map[string]any)["tools"].([]any)
	}
	has := func(name string) bool {
		for _, v := range tools() {
			if v.(map[string]any)["name"] == name {
				return true
			}
		}
		return false
	}
	require.False(t, has("session_close"))
	require.Equal(t, "forbidden", a.toolError(t, duet, "session_close", map[string]any{"session_id": sessionOne}))
	omniJSON(t, approve(a.token, "close read"), 200)
	require.True(t, has("session_close"))
	require.True(t, has("session_transcript"))
	require.False(t, has("session_open"))
	grant := list(pi)[0].(map[string]any)
	require.Equal(t, "consent", grant["created_via"])
	require.Equal(t, client, grant["oauth_client_id"])
	omniJSON(t, approve(a.token, "open"), 200)
	require.False(t, has("session_close"))
	require.True(t, has("session_open"))
	require.Len(t, list(pi), 1)
	require.Equal(t, 204, a.request("DELETE", operatorGrants+"/"+grant["id"].(string), pi, nil).Code)
	open := map[string]any{"harness": "pi", "cwd": "/repo"}
	require.Equal(t, "forbidden", a.toolError(t, duet, "session_open", open))
	omniJSON(t, approve(a.token, "open"), 200)
	_, err := a.app.DB().Update("mm_operator_grants", dbx.Params{"expires_at": "2000-01-01 00:00:00.000Z"}, dbx.HashExp{"id": grant["id"]}).Execute()
	require.NoError(t, err)
	require.Equal(t, "forbidden", a.toolError(t, duet, "session_open", open))
	require.Equal(t, 404, a.request("DELETE", "/api/arca/me/operator-grants/"+grant["id"].(string), pi, nil).Code)
	audit := omniJSON(t, a.request("GET", "/api/omni/me/operator-audit?limit=3", pi, nil), 200)["items"].([]any)
	require.Len(t, audit, 3)
	for _, item := range audit {
		require.Equal(t, "forbidden", item.(map[string]any)["error_code"])
	}
}

func TestOmniOperatorDeviceRevokesOwnGrantWithDirectory(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	_, _, peer := omniChatPartner(t, a, "grant-peer@example.com", "grant-peer", "Peer laptop")
	client, approve, _ := operatorConsent(t, a)
	connector := operatorRedeem(t, a, client, approve(a.token, "open"))
	grants := omniJSON(t, a.request("GET", operatorGrants, owner, nil), 200)["items"].([]any)
	require.Len(t, grants, 1)
	path := operatorGrants + "/" + grants[0].(map[string]any)["id"].(string)
	// An OAuth connector is not a management principal: it may never revoke
	// grants, not even its own account's (review 2026-12-06).
	require.Equal(t, 403, a.request("DELETE", path, connector, nil).Code)
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	t.Setenv("MEGAMIND_MEMBER_GATE", "1")
	require.Equal(t, 404, a.request("DELETE", path, peer, nil).Code)
	require.Equal(t, 204, a.request("DELETE", path, owner, nil).Code)
	t.Setenv("MEGAMIND_DIRECTORY_CUTOVER", "2026-01-01T00:00:00Z")
	require.Equal(t, 403, a.request("DELETE", path, owner, nil).Code)
}

func TestOmniOperatorCommandsAndAttachments(t *testing.T) {
	a := newOmniTestAPI(t)
	pi, device := a.enroll(t)
	_, _, other := omniChatPartner(t, a, "other@example.com", "other", "Other laptop")
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "open close read speak attach"))
	omniHello(t, a, duet, map[string]any{"session_id": sessionTwo, "label": "Duet session"})
	omniHello(t, a, pi, map[string]any{"session_id": chatSessionEnzoDesktop, "harness": "desktop", "label": "Desktop session"})
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "Pi session", "inbox_pin": true, "pid": 123, "pid_birth": "2026-01-01T00:00:00Z"})
	omniHello(t, a, other, map[string]any{"session_id": coreSessionMate, "label": "Other session"})
	require.Equal(t, "forbidden", a.toolError(t, duet, "session_close", map[string]any{"session_id": coreSessionMate}))
	require.Equal(t, "forbidden", a.toolError(t, duet, "session_transcript", map[string]any{"session_id": coreSessionMate}))
	command := func(name string, args map[string]any) string {
		return a.tool(t, duet, name, args)["command_id"].(string)
	}
	status := func(id string) map[string]any {
		return a.tool(t, duet, "operator_command_status", map[string]any{"command_id": id})
	}
	poll := func() []any { return omniJSON(t, a.request("GET", operatorCommands, pi, nil), 200)["items"].([]any) }
	id := command("session_open", map[string]any{"harness": "codex", "cwd": "/repo", "prompt": "initial"})
	require.Equal(t, "queued", status(id)["status"])
	require.Equal(t, id, poll()[0].(map[string]any)["id"])
	require.Empty(t, poll())
	require.Equal(t, "running", status(id)["status"])
	require.Equal(t, 404, a.request("POST", operatorCommands+"/"+id+"/result", other, map[string]any{"ok": true}).Code)
	omniHello(t, a, pi, map[string]any{"session_id": coreSessionTwin, "label": "Launched session", "open_command_id": id})
	require.Equal(t, 204, a.request("POST", operatorCommands+"/"+id+"/result", pi, map[string]any{"ok": true, "terminal_handle": "t1"}).Code)
	require.Equal(t, map[string]any{"ok": true, "session_id": coreSessionTwin, "terminal_handle": "t1"}, status(id)["result"])
	id = command("session_transcript", map[string]any{"session_id": sessionOne, "limit": 3})
	inbox := func() map[string]any { return a.tool(t, pi, "inbox", map[string]any{"session_id": sessionOne}) }
	item := inbox()["items"].([]any)[0].(map[string]any)
	require.Equal(t, map[string]any{"kind": "control", "action": "transcript", "command_id": id, "id": id, "limit": float64(3), "from_via": "oauth", "from_owner_id": a.user.Id, "from_self": true}, item)
	a.tool(t, pi, "acknowledge", map[string]any{"session_id": sessionOne, "cursor": inbox()["cursor"]})
	transcript := []map[string]any{{"role": "user", "at": "2026-01-01T00:00:00Z", "text": "not in audit"}}
	a.tool(t, pi, "command_result", map[string]any{"session_id": sessionOne, "command_id": id, "ok": true, "transcript": transcript})
	require.Contains(t, status(id)["result"], "transcript")
	_, err := a.app.DB().Update("mm_device_commands", dbx.Params{"transcript_purge_at": "2000-01-01 00:00:00.000Z"}, dbx.HashExp{"id": id}).Execute()
	require.NoError(t, err)
	require.NotContains(t, status(id)["result"], "transcript")
	self := a.tool(t, duet, "send", map[string]any{"session_id": sessionTwo, "to": "@omni-user", "body": "speak", "request_id": requestIDOne})
	require.Equal(t, sessionOne, self["delivery"].(map[string]any)["session_id"])
	require.Equal(t, "oauth", inbox()["items"].([]any)[0].(map[string]any)["from_via"])
	data := []byte(strings.Repeat("a", 300<<10))
	b64 := base64.StdEncoding.EncodeToString
	upload := map[string]any{"name": "large.txt", "mime": "text/plain", "size": len(data), "sha256": fmt.Sprintf("%x", sha256.Sum256(data)), "offset": 0, "chunk_base64": b64(data[:256<<10])}
	first := a.tool(t, duet, "attachment_upload", upload)
	require.Equal(t, false, first["complete"])
	upload["upload_id"] = first["upload_id"]
	upload["offset"] = 256 << 10
	upload["chunk_base64"] = b64(data[256<<10:])
	completed := a.tool(t, duet, "attachment_upload", upload)
	require.Equal(t, true, completed["complete"])
	for i, files := range []map[string]any{{"attachment_ids": []any{completed["attachment_id"]}}, {"attachments": []any{map[string]any{"name": "small.txt", "mime": "text/plain", "data_base64": "YQ=="}}}} {
		files["session_id"], files["to"], files["body"], files["request_id"] = sessionTwo, sessionOne, "", fmt.Sprintf("abcdef90-1111-4111-8111-%012d", i)
		sent := a.tool(t, duet, "send", files)
		name := []string{"large.txt", "small.txt"}[i]
		path := "/api/omni/messages/" + sent["id"].(string) + "/attachments/" + name
		downloaded := a.request("GET", path, pi, nil)
		require.Equal(t, 200, downloaded.Code)
		require.Equal(t, []int{len(data), 1}[i], downloaded.Body.Len())
		require.Equal(t, 403, a.request("GET", path, other, nil).Code)
	}
	id = command("session_close", map[string]any{"session_id": sessionOne})
	// A repeated close is the same close, and the session's heartbeat neither
	// conflicts with it nor cancels it.
	require.Equal(t, id, command("session_close", map[string]any{"session_id": sessionOne}))
	omniHello(t, a, pi, map[string]any{"session_id": sessionOne, "label": "Still running"})
	require.Equal(t, id, command("session_close", map[string]any{"session_id": sessionOne}))
	require.Equal(t, "queued", status(id)["status"])
	require.Empty(t, poll())
	// An older mm answers the session's control with unsupported: the close
	// waits for the device, available at once.
	require.Contains(t, fmt.Sprint(inbox()["items"]), id)
	a.tool(t, pi, "command_result", map[string]any{"session_id": sessionOne, "command_id": id, "ok": false, "error_code": "unsupported"})
	require.Equal(t, "queued", status(id)["status"])
	close := poll()[0].(map[string]any)
	require.Equal(t, device, a.appRecordDeviceForOperator(t, id))
	require.Equal(t, float64(123), close["pid"])
	require.Equal(t, 204, a.request("POST", operatorCommands+"/"+id+"/result", pi, map[string]any{"ok": true}).Code)
	require.Equal(t, "done", status(id)["status"])
	audit := a.request("GET", "/api/omni/me/operator-audit", pi, nil)
	require.Equal(t, 200, audit.Code)
	require.NotContains(t, audit.Body.String(), "not in audit")
	require.Contains(t, audit.Body.String(), "307200")
	require.Contains(t, audit.Body.String(), "forbidden")
}

func (a *omniTestAPI) appRecordDeviceForOperator(t *testing.T, id string) string {
	t.Helper()
	r, err := a.app.FindRecordById("mm_device_commands", id)
	require.NoError(t, err)
	return r.GetString("device")
}

func TestOmniOperatorUploadRejectsSecretsAndDiscardsStage(t *testing.T) {
	a := newOmniTestAPI(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "attach"))
	const marker = "synthetic-upload-fixture-secret"
	t.Setenv("MEGAMIND_SECRET_VALUES", marker)
	makeChunk := func(name, data string, offset int, chunk string) map[string]any {
		return map[string]any{"name": name, "mime": "text/plain", "size": len(data), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(data))), "offset": offset, "chunk_base64": base64.StdEncoding.EncodeToString([]byte(chunk))}
	}
	require.Equal(t, "secret_detected", a.toolError(t, duet, "attachment_upload", makeChunk(marker+".txt", "safe", 0, "safe")))
	require.Equal(t, "secret_detected", a.toolError(t, duet, "attachment_upload", makeChunk("fixture.txt", marker, 0, marker)))
	data := marker + " unread suffix"
	cut := 9
	first := a.tool(t, duet, "attachment_upload", makeChunk("fixture.txt", data, 0, data[:cut]))
	require.Equal(t, false, first["complete"])
	second := makeChunk("fixture.txt", data, cut, data[cut:len(marker)])
	second["upload_id"] = first["upload_id"]
	require.Equal(t, "secret_detected", a.toolError(t, duet, "attachment_upload", second))
	require.Equal(t, "forbidden", a.toolError(t, duet, "attachment_upload", second))
	for _, table := range []string{"mm_operator_uploads", "mm_operator_upload_chunks"} {
		var n int
		require.NoError(t, a.app.DB().Select("count(*)").From(table).Row(&n))
		require.Zero(t, n, table)
	}
}

func TestOmniOperatorUploadRejectsLongMatchBeforeFinalChunk(t *testing.T) {
	a := newOmniTestAPI(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "attach"))
	t.Setenv("MEGAMIND_SECRET_VALUES", "")
	// A synthetic encoded token spans more than the old 4 KiB overlap.
	// It becomes detectable only in the third, non-final chunk.
	chunks := []string{"eyJ" + strings.Repeat("%41", 950) + ".", "eyJ" + strings.Repeat("%42", 950) + ".", strings.Repeat("C", 12), " later data"}
	data := strings.Join(chunks, "")
	args := map[string]any{"name": "fixture.txt", "mime": "text/plain", "size": len(data), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	offset := 0
	for _, chunk := range chunks[:2] {
		args["offset"], args["chunk_base64"] = offset, base64.StdEncoding.EncodeToString([]byte(chunk))
		staged := a.tool(t, duet, "attachment_upload", args)
		offset += len(chunk)
		require.EqualValues(t, offset, staged["received"])
		require.Equal(t, false, staged["complete"])
		args["upload_id"] = staged["upload_id"]
	}
	args["offset"], args["chunk_base64"] = offset, base64.StdEncoding.EncodeToString([]byte(chunks[2]))
	require.Equal(t, "secret_detected", a.toolError(t, duet, "attachment_upload", args))
	require.Equal(t, "forbidden", a.toolError(t, duet, "attachment_upload", args))
	for _, table := range []string{"mm_operator_uploads", "mm_operator_upload_chunks"} {
		var n int
		require.NoError(t, a.app.DB().Select("count(*)").From(table).Row(&n))
		require.Zero(t, n, table)
	}
}

func TestOmniOperatorUploadCompletionRejectsLongCredentials(t *testing.T) {
	a := newOmniTestAPI(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "attach"))
	t.Setenv("MEGAMIND_SECRET_VALUES", "")
	for _, tc := range []struct{ name, fixture string }{
		{"URL username", "https://" + strings.Repeat("u", 257) + ":fake@fixture.invalid"},
		{"URL password", "https://fixture:" + strings.Repeat("p", 257) + "@fixture.invalid"},
		{"JWT first segment", "eyJ" + strings.Repeat("A", 1001) + ".eyJfixture." + strings.Repeat("C", 12)},
		{"JWT second segment", "eyJfixture.eyJ" + strings.Repeat("B", 1001) + "." + strings.Repeat("C", 12)},
		{"PEM header", "-----BEGIN " + strings.Repeat("A", 65) + "PRIVATE KEY-----"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suffix := "\nfixture suffix"
			data := tc.fixture + suffix
			args := map[string]any{"name": "fixture.txt", "mime": "text/plain", "size": len(data), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(data))), "offset": 0, "chunk_base64": base64.StdEncoding.EncodeToString([]byte(tc.fixture))}
			first := a.tool(t, duet, "attachment_upload", args)
			require.Equal(t, false, first["complete"])
			args["upload_id"], args["offset"], args["chunk_base64"] = first["upload_id"], len(tc.fixture), base64.StdEncoding.EncodeToString([]byte(suffix))
			require.Equal(t, "secret_detected", a.toolError(t, duet, "attachment_upload", args))
			require.Equal(t, "forbidden", a.toolError(t, duet, "attachment_upload", args))
			assertOmniUploadStageEmpty(t, a)
		})
	}
}

func TestOmniOperatorAbandonedUploadExpires(t *testing.T) {
	a := newOmniTestAPI(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "attach"))
	args := map[string]any{"name": "fixture.txt", "mime": "text/plain", "size": 2, "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("ab"))), "offset": 0, "chunk_base64": "YQ=="}
	first := a.tool(t, duet, "attachment_upload", args)
	require.Equal(t, false, first["complete"])
	id := first["upload_id"]
	var expiry string
	require.NoError(t, a.app.DB().Select("expires_at").From("mm_operator_uploads").Where(dbx.HashExp{"id": id}).Row(&expiry))
	deadline, err := time.Parse("2006-01-02 15:04:05.000Z", expiry)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(time.Hour), deadline, time.Minute)
	_, err = a.app.DB().Update("mm_operator_uploads", dbx.Params{"expires_at": "2000-01-01 00:00:00.000Z"}, dbx.HashExp{"id": id}).Execute()
	require.NoError(t, err)
	for _, job := range a.app.Cron().Jobs() {
		if job.Id() == "omni-operator-retention" {
			job.Run()
			assertOmniUploadStageEmpty(t, a)
			return
		}
	}
	t.Fatal("operator retention job not registered")
}

func assertOmniUploadStageEmpty(t *testing.T, a *omniTestAPI) {
	t.Helper()
	for _, table := range []string{"mm_operator_uploads", "mm_operator_upload_chunks"} {
		var count int
		require.NoError(t, a.app.DB().Select("count(*)").From(table).Row(&count))
		require.Zero(t, count, table)
	}
}
