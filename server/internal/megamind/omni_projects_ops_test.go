//go:build testing

package megamind_test

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pocketbase/pocketbase/core"

	"testing"

	"github.com/henrygd/beszel/internal/megamind"

	"github.com/stretchr/testify/require"
)

func TestCompanyOpsCreatorManual(t *testing.T) {
	a, key := directoryTestHub(t)
	t.Setenv("MEGAMIND_OPS_V1", "1")
	cli := megamind.DirectoryCommand(a.app)
	cli.SetArgs([]string{"link", directoryTestAccount, a.user.Id})
	require.NoError(t, cli.Execute())
	directoryPut(t, a, key, 1, a.user.Email(), "creator", "active")
	path := "/api/omni/ops"
	omniJSON(t, a.request("PUT", path+"/manual", a.token, map[string]string{"manual": "# Deploy"}), 200)
	view := omniJSON(t, a.request("GET", path, a.token, nil), 200)
	require.Contains(t, view["manual"], "# Deploy")
	require.Contains(t, view["manual"], "detached")
	t.Setenv("MEGAMIND_BROKER_SERVICE_TOKEN", "fake-broker-service-credential")
	event := map[string]string{"event_id": "fake-durable-event-id", "user": a.user.Id, "vm": "omni:app", "preview": "deploy", "hmac": strings.Repeat("a", 64), "created": "2026-12-02T00:00:00Z"}
	for range 2 {
		omniJSON(t, a.request("POST", "/api/omni/broker/activity", "fake-broker-service-credential", event), 200)
	}
	history := a.request("GET", path+"/activity", a.token, nil)
	require.Equal(t, 200, history.Code)
	var entries []map[string]string
	require.NoError(t, json.Unmarshal(history.Body.Bytes(), &entries))
	require.Len(t, entries, 1)
	require.Equal(t, "deploy", entries[0]["preview"])
	start := map[string]any{"event_id": "fixture-start-event", "execution_id": "fixture-start-event", "company": "omni", "phase": "start", "user": a.user.Id, "vm": "omni:app", "command": "printf '%s' fixture", "preview": "printf", "hmac": strings.Repeat("a", 64), "created": "2026-12-02T00:00:00Z"}
	const activity = "/api/omni/broker/activity"
	const service = "fake-broker-service-credential"
	for range 2 {
		omniJSON(t, a.request("POST", activity, service, start), 200)
	}
	finish := maps.Clone(start)
	finish["event_id"], finish["phase"], finish["ended"], finish["exit_code"] = "fixture-finish-event", "finish", "2026-12-02T00:00:01Z", 7
	for range 2 {
		omniJSON(t, a.request("POST", activity, service, finish), 200)
	}
	var count, exit int
	var command string
	require.NoError(t, a.app.DB().NewQuery(`SELECT count(*) FROM mm_ops_exec_audit`).Row(&count))
	require.Equal(t, 2, count)
	require.NoError(t, a.app.DB().NewQuery(`SELECT command,exit_code FROM mm_ops_exec_audit WHERE phase='finish'`).Row(&command, &exit))
	require.Equal(t, start["command"], command)
	require.Equal(t, 7, exit)
	_, err := a.app.DB().NewQuery(`UPDATE mm_ops_exec_audit SET command='changed'`).Execute()
	require.Error(t, err)
	require.NotContains(t, a.request("GET", path+"/activity", a.token, nil).Body.String(), command)

	directoryPut(t, a, key, 2, a.user.Email(), "creator", "removed")
	omniJSON(t, a.request("GET", path, a.token, nil), 401)
}

func TestCompanyProjectsSeed(t *testing.T) {
	for _, tenant := range []string{"arca", "omni"} {
		t.Run(tenant, func(t *testing.T) {
			t.Setenv("MEGAMIND_TENANT", tenant)
			t.Setenv("MEGAMIND_PROJECTS_V1", "1")
			t.Setenv("MEGAMIND_GITHUB_APP_ID", "")
			path := filepath.Join(t.TempDir(), "projects.json")
			require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"projects":[{"id":"Original_Key","title":"Original title","status":"paused","repos":[{"url":"https://github.com/`+tenant+`/Repo-A"},{"url":"git@github.com:`+tenant+`/z.git"}]}]}`), 0600))
			t.Setenv("MEGAMIND_PROJECTS_FILE", path)
			a := newOmniTestAPI(t)
			row, err := a.app.FindFirstRecordByData("mm_projects", "key", "Original_Key")
			require.NoError(t, err)
			require.Equal(t, "Original title", row.GetString("title"))
			require.Equal(t, "paused", row.GetString("status"))
			var repos []string
			require.NoError(t, row.UnmarshalJSONField("repos", &repos))
			require.Equal(t, []string{"github.com/" + tenant + "/repo-a", "github.com/" + tenant + "/z"}, repos)
			require.False(t, row.GetBool("hidden"))
		})
	}
}

func TestCompanyProjectsWebhookAndCreator(t *testing.T) {
	a, key := directoryTestHub(t)
	cli := megamind.DirectoryCommand(a.app)
	cli.SetArgs([]string{"link", directoryTestAccount, a.user.Id})
	require.NoError(t, cli.Execute())
	directoryPut(t, a, key, 1, a.user.Email(), "creator", "active")
	omniProjectsFile(t, `{"version":1,"projects":[{"id":"github","title":"Legacy","repos":[{"url":"https://github.com/acme/legacy"}]},{"id":"github-acme","title":"Second legacy","repos":[]}]}`)
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", omniAdminToken(t, a), nil), 200)
	t.Setenv("MEGAMIND_PROJECTS_V1", "1")
	t.Setenv("MEGAMIND_GITHUB_APP_ID", "42")
	t.Setenv("MEGAMIND_GITHUB_INSTALLATION_ID", "99")
	t.Setenv("MEGAMIND_GITHUB_ORG", "acme")
	t.Setenv("MEGAMIND_GITHUB_WEBHOOK_SECRET", "fake-webhook-secret")
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "key.pem")
	require.NoError(t, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(private)}), 0600))
	t.Setenv("MEGAMIND_GITHUB_PRIVATE_KEY_FILE", file)
	var phase, scans atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app/installations/99/access_tokens":
			raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			token, err := jwt.Parse(raw, func(*jwt.Token) (any, error) { return &private.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer("42"))
			if err != nil || !token.Valid {
				http.Error(w, "bad app assertion", 401)
				return
			}
			fmt.Fprint(w, `{"token":"fake-installation-token"}`)
		case "/installation/repositories":
			if r.Header.Get("Authorization") != "Bearer fake-installation-token" {
				http.Error(w, "bad token", 401)
				return
			}
			if r.URL.Query().Get("page") == "2" {
				name := ".GitHub"
				if phase.Load() >= 2 {
					name = "renamed"
				}
				scans.Add(1)
				total := 2
				if phase.Load() == 1 {
					total = 3
				}
				fmt.Fprintf(w, `{"total_count":%d,"repositories":[{"id":201,"name":%q,"owner":{"login":"acme"}}]}`, total, name)
				return
			}
			total := 2
			if phase.Load() == 1 {
				total = 3
			}
			if phase.Load() == 3 {
				total = 1
			}
			extra := ""
			if phase.Load() == 1 {
				extra = `,{"id":202,"name":"by-creator","owner":{"login":"acme"}}`
			}
			fmt.Fprintf(w, `{"total_count":%d,"repositories":[{"id":200,"name":"legacy","owner":{"login":"acme"}}%s]}`, total, extra)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	defer megamind.OmniSetGitHubAPIForTest(api.URL)()
	hook := func(org string, good bool) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"action":"created","installation":{"id":99},"organization":{"login":%q},"fixture_phase":%d}`, org, phase.Load())
		r := httptest.NewRequest("POST", "https://hub.example/api/omni/github/webhook", strings.NewReader(body))
		m := hmac.New(sha256.New, []byte("fake-webhook-secret"))
		m.Write([]byte(body))
		if !good {
			m.Write([]byte("tampered"))
		}
		r.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", m.Sum(nil)))
		w := httptest.NewRecorder()
		a.mux.ServeHTTP(w, r)
		return w
	}
	omniJSON(t, hook("acme", false), 401)
	omniJSON(t, hook("other", true), 403)
	omniJSON(t, hook("acme", true), 200)
	before := scans.Load()
	omniJSON(t, hook("acme", true), 200)
	require.Equal(t, before, scans.Load(), "duplicate delivery started another inventory scan")
	oversized := httptest.NewRequest("POST", "https://hub.example/api/omni/github/webhook", strings.NewReader(strings.Repeat("x", (1<<20)+1)))
	oversized.ContentLength = -1
	oversized.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("0", 64))
	w := httptest.NewRecorder()
	a.mux.ServeHTTP(w, oversized)
	require.Equal(t, 413, w.Code)
	get := func(id string) *core.Record {
		r, err := a.app.FindFirstRecordByData("mm_projects", "key", id)
		require.NoError(t, err)
		return r
	}
	require.Equal(t, "Legacy", get("github").GetString("title"))
	require.Equal(t, ".GitHub", get("github-acme-2").GetString("title"))
	require.False(t, get("github-acme-2").GetBool("hidden"))
	phase.Store(1)
	// The installation's third repo is not synced until the add call.
	added := omniJSON(t, a.request("POST", "/api/omni/projects", a.token, map[string]string{"repo_url": "https://github.com/ACME/by-creator"}), 200)
	require.Equal(t, "by-creator", added["id"])
	require.Equal(t, a.user.Id, get("by-creator").GetString("added_by"))
	omniJSON(t, a.request("POST", "/api/omni/projects", a.token, map[string]string{"repo_url": "https://github.com.evil.invalid/acme/legacy"}), 400)
	omniJSON(t, a.request("PUT", "/api/omni/projects/github-acme-2/hidden", a.token, map[string]bool{"hidden": true}), 200)
	phase.Store(2)
	omniJSON(t, hook("acme", true), 200)
	renamed := get("github-acme-2")
	require.Contains(t, renamed.GetString("repos"), "github.com/acme/renamed")
	require.True(t, renamed.GetBool("hidden"))
	require.True(t, get("by-creator").GetBool("hidden"))
	omniJSON(t, a.request("PUT", "/api/omni/projects/github-acme-2/hidden", a.token, map[string]bool{"hidden": false}), 200)
	require.False(t, get("github-acme-2").GetBool("hidden"))
	phase.Store(3)
	omniJSON(t, hook("acme", true), 200)
	require.True(t, get("github-acme-2").GetBool("hidden"))
}

func TestCompanyOpsRemovalSSEAndResume(t *testing.T) {
	a, key := directoryTestHub(t)
	const token = "test-service-token-not-a-real-secret"
	t.Setenv("MEGAMIND_BROKER_SERVICE_TOKEN", token)
	directoryPut(t, a, key, 1, "p3@example.com", "creator", "active")
	member, err := a.app.FindAuthRecordByEmail("users", "p3@example.com")
	require.NoError(t, err)
	route := "/api/omni/broker/"
	omniJSON(t, a.request("POST", route+"check", "wrong", map[string]string{"user": member.Id}), 401)
	view := omniJSON(t, a.request("POST", route+"check", token, map[string]string{"user": member.Id}), 200)
	require.Equal(t, map[string]any{"active": true, "rev": float64(1)}, view)
	srv := httptest.NewTLSServer(a.mux)
	defer srv.Close()
	open := func(last string) *http.Response {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+route+"events", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Last-Event-ID", last)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		require.Equal(t, 200, resp.StatusCode)
		return resp
	}
	first := open("")
	defer first.Body.Close()
	scan := bufio.NewScanner(first.Body)
	require.True(t, scan.Scan())
	require.Equal(t, "event: ready", scan.Text())
	directoryPut(t, a, key, 2, "p3@example.com", "creator", "removed")
	event := func(scan *bufio.Scanner, rev int) string {
		var id string
		for scan.Scan() {
			if s, ok := strings.CutPrefix(scan.Text(), "id: "); ok {
				id = s
				continue
			}
			if strings.HasPrefix(scan.Text(), "data: {") && strings.Contains(scan.Text(), "rev") {
				require.JSONEq(t, fmt.Sprintf(`{"user":%q,"rev":%d}`, member.Id, rev), strings.TrimPrefix(scan.Text(), "data: "))
				require.NotEmpty(t, id)
				return id
			}
		}
		t.Fatalf("member_removed missing: %v", scan.Err())
		return ""
	}
	last := event(scan, 2)
	first.Body.Close()
	directoryPut(t, a, key, 3, "p3@example.com", "creator", "active")
	directoryPut(t, a, key, 4, "p3@example.com", "creator", "removed")
	next := open(last)
	defer next.Body.Close()
	require.NotEqual(t, last, event(bufio.NewScanner(next.Body), 4))
	view = omniJSON(t, a.request("POST", route+"check", token, map[string]string{"user": member.Id}), 200)
	require.Equal(t, map[string]any{"active": false, "rev": float64(4)}, view)
}

// Optional comparison against the operator's real, local catalogs. The
// catalog contents themselves are not fixtures in the shared repository.
func TestCompanyProjectsRealCatalogs(t *testing.T) {
	for _, tenant := range []string{"arca", "omni"} {
		t.Run(tenant, func(t *testing.T) {
			path := os.Getenv("MM_TEST_" + strings.ToUpper(tenant) + "_PROJECTS_FILE")
			if path == "" {
				t.Skip("no local catalog supplied")
			}
			t.Setenv("MEGAMIND_TENANT", tenant)
			t.Setenv("MEGAMIND_PROJECTS_V1", "1")
			t.Setenv("MEGAMIND_GITHUB_APP_ID", "")
			t.Setenv("MEGAMIND_PROJECTS_FILE", path)
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			var catalog struct {
				Projects []struct {
					ID, Title, Status string
					Repos             []struct{ URL string }
				}
			}
			require.NoError(t, json.Unmarshal(raw, &catalog))
			a := newOmniTestAPI(t)
			projects, err := a.app.FindAllRecords("mm_projects")
			require.NoError(t, err)
			require.Len(t, projects, len(catalog.Projects))
			byID := map[string]*core.Record{}
			for _, r := range projects {
				byID[r.GetString("key")] = r
			}
			for _, p := range catalog.Projects {
				row := byID[p.ID]
				require.NotNil(t, row)
				require.Equal(t, p.Title, row.GetString("title"))
				if p.Status == "" {
					p.Status = "active"
				}
				require.Equal(t, p.Status, row.GetString("status"))
				expected := []string{}
				for _, r := range p.Repos {
					key := strings.TrimPrefix(r.URL, "https://")
					key = strings.Replace(strings.TrimPrefix(key, "git@"), ":", "/", 1)
					key = strings.ToLower(strings.TrimSuffix(strings.Trim(key, "/"), ".git"))
					if !slices.Contains(expected, key) {
						expected = append(expected, key)
					}
				}
				actual := []string{}
				require.NoError(t, row.UnmarshalJSONField("repos", &actual))
				require.Equal(t, expected, actual)
			}
		})
	}
}
