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
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const operatorGrants = "/api/omni/me/operator-grants"
const operatorCommands = "/api/omni/device/commands"

func operatorConsent(t *testing.T, a *omniTestAPI) (string, func(string, string) *httptest.ResponseRecorder, string) {
	t.Helper()
	client := omniJSON(t, a.request("POST", oauthBase+"/register", "", map[string]any{"client_name": "Duet", "redirect_uris": []string{claudeCallback}}), 201)["client_id"].(string)
	q := url.Values{"client_id": {client}, "redirect_uri": {claudeCallback}, "response_type": {"code"}, "state": {"test"}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "scope": {"megamind open close read speak attach"}}
	path := oauthBase + "/authorize?" + q.Encode()
	return client, func(token, scope string) *httptest.ResponseRecorder {
		return oauthForm(a, path, token, url.Values{"action": {"approve"}, "operator_scopes": {scope}})
	}, path
}

func operatorRedeem(t *testing.T, a *omniTestAPI, client string, r *httptest.ResponseRecorder) string {
	t.Helper()
	redirect, err := url.Parse(oauthRedirect(t, r))
	require.NoError(t, err)
	token := omniJSON(t, oauthForm(a, oauthBase+"/token", "", url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "redirect_uri": {claudeCallback}, "code": {redirect.Query().Get("code")}, "code_verifier": {"dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"}}), 200)
	return token["access_token"].(string)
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
	require.Equal(t, 404, a.request("DELETE", path, peer, nil).Code)
	require.Equal(t, 204, a.request("DELETE", path, owner, nil).Code)
	setMember(t, a, a.user, "creator", false)
	require.Equal(t, 401, a.request("DELETE", path, owner, nil).Code)
	require.Equal(t, 403, a.request("DELETE", path, a.token, nil).Code)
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

// The search for credentials reads a whole file, and a company has one writer:
// it is over before the upload asks for it, or everybody waits.
func TestUploadsAreSearchedWithoutTheWriter(t *testing.T) {
	a := newOmniTestAPI(t)
	client, approve, _ := operatorConsent(t, a)
	duet := operatorRedeem(t, a, client, approve(a.token, "attach"))
	const marker = "synthetic-upload-fixture-secret"
	t.Setenv("MEGAMIND_SECRET_VALUES", marker)
	part := func(offset int, chunk string) map[string]any {
		return map[string]any{"name": "fixture.txt", "mime": "text/plain", "size": len(marker), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(marker))), "offset": offset, "chunk_base64": base64.StdEncoding.EncodeToString([]byte(chunk))}
	}
	last := part(9, marker[9:])
	last["upload_id"] = a.tool(t, duet, "attachment_upload", part(0, marker[:9]))["upload_id"]
	queries := countQueries(t, a)
	taken, free, ended, refused := make(chan struct{}), make(chan struct{}), make(chan error, 1), make(chan string, 1)
	go func() {
		ended <- a.app.RunInTransaction(func(core.App) error { close(taken); <-free; return nil })
	}()
	<-taken
	go func() { refused <- a.toolError(t, duet, "attachment_upload", last) }()
	read := func() bool { // the parts stored before
		queries.Lock()
		defer queries.Unlock()
		for query := range queries.by {
			if strings.HasPrefix(query, "SELECT substr(data") {
				return true
			}
		}
		return false
	}
	assert.Eventually(t, read, 20*time.Second, 10*time.Millisecond, "the search waits for the writer")
	close(free)
	require.NoError(t, <-ended)
	require.Equal(t, "secret_detected", <-refused)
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
