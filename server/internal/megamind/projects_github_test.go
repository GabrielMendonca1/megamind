//go:build testing

package megamind_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/stretchr/testify/require"
)

// fakeGitHub is the server's side of a company's GitHub connection.
type fakeGitHub struct {
	mu      sync.Mutex
	at      megamind.GitHubConnection
	token   string
	expires time.Time
}

func (g *fakeGitHub) connect(org, token string, expires time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.at = megamind.GitHubConnection{Org: org, OrgID: 100, Installation: 99, Rev: g.at.Rev + 1}
	g.token, g.expires = token, expires
}

func (g *fakeGitHub) disconnect() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.at = megamind.GitHubConnection{Rev: g.at.Rev + 1}
}

func (g *fakeGitHub) Connection() (megamind.GitHubConnection, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.at, g.at.Org != ""
}

func (g *fakeGitHub) Token(context.Context) (string, time.Time, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token == "" {
		return "", time.Time{}, errors.New("GitHub refused")
	}
	return g.token, g.expires, nil
}

func TestCompanyGitHub(t *testing.T) {
	github := new(fakeGitHub)
	a := newOmniTestAPIWith(t, github)
	const token = "test-installation-token"
	var calls atomic.Int32
	var managed atomic.Bool
	managed.Store(true)
	entered, release := make(chan struct{}, 8), make(chan struct{})
	var hold atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/installation/repositories" || r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		if hold.Load() {
			entered <- struct{}{}
			<-release
		}
		if managed.Load() {
			fmt.Fprint(w, `{"total_count":1,"repositories":[{"id":5,"name":"managed","owner":{"login":"acme"}}]}`)
		} else {
			fmt.Fprint(w, `{"total_count":0,"repositories":[]}`)
		}
	}))
	t.Cleanup(api.Close)
	t.Cleanup(megamind.OmniSetGitHubAPIForTest(api.URL))
	status := func(code string) {
		t.Helper()
		res := a.request("GET", "/api/omni/projects/status", a.token, nil)
		require.NotContains(t, res.Body.String(), token)
		require.Equal(t, code, omniJSON(t, res, 409)["error"].(map[string]any)["code"])
	}
	list := func() []any {
		res := a.request("GET", "/api/omni/projects", a.token, nil)
		require.NotContains(t, res.Body.String(), token)
		return omniJSON(t, res, 200)["items"].([]any)
	}
	// Not require.Never: it can leave one last request running past the test.
	staysVisible := func() {
		t.Helper()
		for range 15 {
			require.Nil(t, list()[0].(map[string]any)["hidden"])
			time.Sleep(20 * time.Millisecond)
		}
	}
	status("github_not_connected")
	github.connect("acme", "", time.Time{})
	status("github_token_expired")
	require.Zero(t, calls.Load())

	github.connect("acme", token, time.Now().Add(time.Hour))
	a.app.GitHubChanged()
	require.Eventually(t, func() bool { return len(list()) == 1 }, 3*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, "github", list()[0].(map[string]any)["source"])
	require.Equal(t, []any{"github.com/acme/managed"}, list()[0].(map[string]any)["repo_keys"])
	omniJSON(t, a.request("GET", "/api/omni/projects/status", a.token, nil), 200)

	// A disconnect while the inventory is read must not apply it: it would
	// hide the repository.
	managed.Store(false)
	hold.Store(true)
	a.app.GitHubChanged()
	<-entered
	github.disconnect()
	close(release)
	hold.Store(false)
	staysVisible()
	status("github_not_connected")
	// Nor one read with a token that expired meanwhile.
	github.connect("acme", token, time.Now().Add(-time.Second))
	a.app.GitHubChanged()
	staysVisible()
}

func TestCompanyProjectsManual(t *testing.T) {
	github := new(fakeGitHub)
	a := newOmniTestAPIWith(t, github)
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
	require.Equal(t, item["repo_keys"], a.tool(t, device, "list_projects", map[string]any{})["items"].([]any)[0].(map[string]any)["repo_keys"])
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
	github.connect("other", "manual-test-token", time.Now().Add(time.Hour))
	a.app.GitHubChanged()
	require.Eventually(t, func() bool {
		_, err := a.app.FindFirstRecordByData("mm_projects", "key", "managed")
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)
	repos.Store(false)
	a.app.GitHubChanged()
	require.Eventually(t, func() bool {
		r, err := a.app.FindFirstRecordByData("mm_projects", "key", "managed")
		return err == nil && r.GetBool("hidden")
	}, 3*time.Second, 10*time.Millisecond)
	out = omniJSON(t, a.request("GET", path, a.token, nil), 200)
	require.Equal(t, item, out["items"].([]any)[0])
	require.Equal(t, 409, add("https://github.com/other/managed").Code)
	require.Equal(t, 403, a.request("DELETE", path+"/"+id, a.token, nil).Code)
	setMember(t, a, a.user, "owner", true)
	omniJSON(t, a.request("DELETE", path+"/"+id, a.token, nil), 200)
	require.Len(t, omniJSON(t, a.request("GET", path, a.token, nil), 200)["items"], 1)
	omniJSON(t, add("https://github.com/other/example"), 200)
}
