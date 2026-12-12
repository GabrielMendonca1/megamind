package megamind_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

func TestDirectoryGitHubPush(t *testing.T) {
	a, key := directoryTestHub(t)
	t.Setenv("MEGAMIND_PROJECTS_V1", "0")
	const path = "/api/omni/directory/github"
	const token = "test-pushed-installation-token"
	const rotated = "test-rotated-installation-token"
	now := time.Now().UTC()
	send := func(method, suffix, body string, seconds int64) *httptest.ResponseRecorder {
		w := directorySigned(a, key, method, path+suffix, now.Unix()+seconds, body, body)
		require.NotContains(t, w.Body.String(), token)
		require.NotContains(t, w.Body.String(), rotated)
		return w
	}
	config := `{"rev":2,"org":"acme","org_id":100,"installation_id":99}`
	push := func(rev int, secret string, expires time.Time) string {
		return fmt.Sprintf(`{"rev":%d,"token":%q,"expires_at":%q}`, rev, secret, expires.Format(time.RFC3339Nano))
	}
	good := push(2, token, now.Add(time.Hour))
	require.Equal(t, 401, a.request("PUT", path+"/token", "", map[string]any{"rev": 2, "token": token, "expires_at": now.Add(time.Hour)}).Code)
	require.Equal(t, 401, send("PUT", "/token", good, -301).Code)
	require.Equal(t, true, omniJSON(t, send("PUT", "", config, 0), 200)["ok"])
	require.Equal(t, "MEGAMIND_PROJECTS_V1", omniJSON(t, send("POST", "/sync", `{}`, 0), 501)["flag"])
	t.Setenv("MEGAMIND_PROJECTS_V1", "1")
	require.Equal(t, true, omniJSON(t, send("DELETE", "", `{"rev":1}`, 0), 200)["stale"])
	mismatch := send("PUT", "", `{"rev":3,"org":"other","org_id":101,"installation_id":98}`, 0)
	require.Equal(t, "github_org_mismatch", omniJSON(t, mismatch, 409)["error"].(map[string]any)["code"])
	var calls atomic.Int32
	var managed atomic.Bool
	managed.Store(true)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/installation/repositories" || r.Header.Get("Authorization") != "Bearer "+rotated {
			w.WriteHeader(401)
			return
		}
		if managed.Load() {
			fmt.Fprint(w, `{"total_count":1,"repositories":[{"id":5,"name":"managed","owner":{"login":"acme"}}]}`)
		} else {
			fmt.Fprint(w, `{"total_count":0,"repositories":[]}`)
		}
	}))
	t.Cleanup(api.Close)
	t.Cleanup(megamind.OmniSetGitHubAPIForTest(api.URL))
	expired := send("PUT", "/token", push(2, "already-expired", now.Add(-time.Minute)), 0)
	require.Equal(t, 409, expired.Code)
	require.Equal(t, "github_token_expired", omniJSON(t, send("POST", "/sync", `{}`, 4), 409)["error"].(map[string]any)["code"])
	require.Zero(t, calls.Load())
	omniJSON(t, send("PUT", "/token", good, 0), 200)
	for _, rev := range []int{1, 2, 3} {
		expiry := now.Add(2 * time.Hour)
		if rev == 2 {
			expiry = now.Add(30 * time.Minute)
		}
		require.Equal(t, true, omniJSON(t, send("PUT", "/token", push(rev, "wrong-token", expiry), 0), 200)["stale"])
	}
	omniJSON(t, send("PUT", "/token", push(2, rotated, now.Add(2*time.Hour)), 0), 200)
	accepted := send("POST", "/sync", `{}`, 1)
	omniJSON(t, accepted, 202)
	require.Eventually(t, func() bool {
		_, err := a.app.FindFirstRecordByData("mm_projects", "key", "managed")
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, accepted.Body.String(), send("POST", "/sync", `{}`, 1).Body.String())
	require.EqualValues(t, 1, calls.Load())
	list := func() []any {
		res := a.request("GET", "/api/omni/projects", a.token, nil)
		require.NotContains(t, res.Body.String(), rotated)
		return omniJSON(t, res, 200)["items"].([]any)
	}
	require.Equal(t, "github", list()[0].(map[string]any)["source"])
	require.Equal(t, []any{"github.com/acme/managed"}, list()[0].(map[string]any)["repo_keys"])
	// An expired token must not apply a snapshot that would hide the existing repo.
	omniJSON(t, send("PUT", "", `{"rev":3,"org":"acme","org_id":100,"installation_id":99}`, 0), 200)
	expiredAt := time.Now().Add(650 * time.Millisecond)
	omniJSON(t, send("PUT", "/token", push(3, rotated, expiredAt), 0), 200)
	managed.Store(false)
	time.Sleep(time.Until(expiredAt))
	status := a.request("GET", "/api/omni/projects/status", a.token, nil)
	require.NotContains(t, status.Body.String(), rotated)
	require.Equal(t, "github_token_expired", omniJSON(t, status, 409)["error"].(map[string]any)["code"])
	require.Equal(t, "github_token_expired", omniJSON(t, send("POST", "/sync", `{}`, 5), 409)["error"].(map[string]any)["code"])
	require.NotContains(t, list()[0], "hidden")
	require.EqualValues(t, 1, calls.Load())
	// Disconnect while a usable token exists; reconnect must not reuse it.
	omniJSON(t, send("PUT", "/token", push(3, rotated, now.Add(2*time.Hour)), 0), 200)
	omniJSON(t, send("DELETE", "", `{"rev":4}`, 0), 200)
	require.Equal(t, "github_not_connected", omniJSON(t, send("POST", "/sync", "", 2), 409)["error"].(map[string]any)["code"])
	require.Equal(t, true, omniJSON(t, send("PUT", "", config, 6), 200)["stale"])
	omniJSON(t, send("PUT", "", `{"rev":5,"org":"acme","org_id":100,"installation_id":99}`, 0), 200)
	require.Equal(t, "github_token_expired", omniJSON(t, send("POST", "/sync", "", 3), 409)["error"].(map[string]any)["code"])
	require.EqualValues(t, 1, calls.Load())
}

func TestCompanyProjectsManual(t *testing.T) {
	a, key := directoryTestHub(t)
	t.Setenv("MEGAMIND_PROJECTS_V1", "1")
	cli := megamind.DirectoryCommand(a.app)
	cli.SetArgs([]string{"link", directoryTestAccount, a.user.Id})
	require.NoError(t, cli.Execute())
	directoryPut(t, a, key, 1, a.user.Email(), "creator", "active")
	const path = "/api/omni/projects"
	add := func(repo string) *httptest.ResponseRecorder {
		return a.request("POST", path, a.token, map[string]string{"repo_url": repo})
	}
	id := omniJSON(t, add("https://github.com/Other/example.git"), 200)["id"].(string)
	require.Equal(t, 409, add("https://github.com/other/EXAMPLE").Code)
	out := omniJSON(t, a.request("GET", path, a.token, nil), 200)
	item := out["items"].([]any)[0].(map[string]any)
	require.Equal(t, id, item["id"])
	require.Equal(t, "manual", item["source"])
	require.Equal(t, []any{"github.com/other/example"}, item["repo_keys"])
	device, _ := a.enroll(t)
	require.Equal(t, item["repo_keys"], a.tool(t, device, "projects_list", map[string]any{})["items"].([]any)[0].(map[string]any)["repo_keys"])
	// A previously manual repo can become visible to the installation; it
	// still belongs to that manual project after being removed from GitHub.
	var repos atomic.Bool
	repos.Store(true)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if repos.Load() {
			fmt.Fprint(w, `{"total_count":2,"repositories":[{"id":1,"name":"example","owner":{"login":"other"}},{"id":2,"name":"managed","owner":{"login":"other"}}]}`)
		} else {
			fmt.Fprint(w, `{"total_count":0,"repositories":[]}`)
		}
	}))
	t.Cleanup(api.Close)
	t.Cleanup(megamind.OmniSetGitHubAPIForTest(api.URL))
	signed := func(method, suffix, body string, offset int64, status int) {
		omniJSON(t, directorySigned(a, key, method, "/api/omni/directory/github"+suffix, time.Now().Unix()+offset, body, body), status)
	}
	signed("PUT", "", `{"rev":1,"org":"other","org_id":100,"installation_id":99}`, 0, 200)
	signed("PUT", "/token", fmt.Sprintf(`{"rev":1,"token":"manual-test-token","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)), 0, 200)
	signed("POST", "/sync", `{}`, 0, 202)
	require.Eventually(t, func() bool {
		_, err := a.app.FindFirstRecordByData("mm_projects", "key", "managed")
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)
	repos.Store(false)
	signed("POST", "/sync", `{}`, 1, 202)
	require.Eventually(t, func() bool {
		r, err := a.app.FindFirstRecordByData("mm_projects", "key", "managed")
		return err == nil && r.GetBool("hidden")
	}, 3*time.Second, 10*time.Millisecond)
	out = omniJSON(t, a.request("GET", path, a.token, nil), 200)
	require.Equal(t, item, out["items"].([]any)[0])
	require.Equal(t, 409, add("https://github.com/other/managed").Code)
	require.Equal(t, 403, a.request("DELETE", path+"/"+id, a.token, nil).Code)
	directoryPut(t, a, key, 2, a.user.Email(), "owner", "active")
	omniJSON(t, a.request("DELETE", path+"/"+id, a.token, nil), 200)
	require.Len(t, omniJSON(t, a.request("GET", path, a.token, nil), 200)["items"], 1)
	omniJSON(t, add("https://github.com/other/example"), 200)
}
