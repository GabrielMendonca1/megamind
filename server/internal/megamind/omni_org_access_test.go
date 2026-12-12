//go:build testing

package megamind_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

func omniAccessRecord(t *testing.T, a *omniTestAPI, user *core.Record) *core.Record {
	t.Helper()
	record, err := a.app.FindFirstRecordByFilter("mm_org_access", "user = {:u}", dbx.Params{"u": user.Id})
	require.NoError(t, err)
	return record
}

func TestOmniOrgAccess(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("MEGAMIND_GITHUB_ORG", "omni-ogtech")
	t.Setenv("MEGAMIND_GITHUB_TOKEN", "fake-token")
	token, _ := a.enroll(t)
	partner, _, _ := omniChatPartner(t, a, "maintainer@example.com", "maintainer", "Maintainer laptop")
	orgMember, _, _ := omniChatPartner(t, a, "member@example.com", "member", "Member laptop")
	orgMember.Set("github_login", "Member")
	require.NoError(t, a.app.Save(orgMember))
	a.user.Set("github_login", "Founder")
	partner.Set("github_login", "Maintainer")
	require.NoError(t, a.app.Save(a.user))
	require.NoError(t, a.app.Save(partner))
	col, err := a.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	project := core.NewRecord(col)
	project.Set("key", "mainframe")
	project.Set("title", "Mainframe")
	project.Set("status", "active")
	project.Set("synced_at", time.Now())
	project.Set("repos", []string{"github.com/omni-ogtech/mainframe", "github.com/omni-ogtech/second", "github.com/elsewhere/ignored"})
	require.NoError(t, a.app.Save(project))
	duplicate := core.NewRecord(col)
	duplicate.Set("key", "duplicate")
	duplicate.Set("title", "Duplicate")
	duplicate.Set("status", "active")
	duplicate.Set("synced_at", time.Now())
	duplicate.Set("repos", []string{"github.com/omni-ogtech/mainframe"})
	require.NoError(t, a.app.Save(duplicate))
	var calls atomic.Int32
	var forbidden atomic.Bool
	var paginate atomic.Bool
	var membersForbidden atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.Equal(t, "Bearer fake-token", r.Header.Get("Authorization"))
		require.Equal(t, "2022-11-28", r.Header.Get("X-GitHub-Api-Version"))
		require.Equal(t, "application/vnd.github+json", r.Header.Get("Accept"))
		require.Equal(t, "100", r.URL.Query().Get("per_page"))
		if forbidden.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/orgs/omni-ogtech/members":
			role := r.URL.Query().Get("role")
			require.Contains(t, []string{"", "admin"}, role)
			if role == "" && membersForbidden.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if paginate.Load() && r.URL.Query().Get("page") == "" {
				w.Header().Set("Link", `<?role=`+role+`&per_page=100&page=2>; rel="next"`)
				fmt.Fprint(w, `[]`)
			} else if role == "admin" {
				fmt.Fprint(w, `[{"login":"founder"}]`)
			} else {
				fmt.Fprint(w, `[{"login":"FOUNDER"},{"login":"MEMBER"}]`)
			}
		case "/repos/omni-ogtech/mainframe/collaborators", "/repos/omni-ogtech/second/collaborators":
			require.Equal(t, "all", r.URL.Query().Get("affiliation"))
			fmt.Fprint(w, `[{"login":"founder","role_name":"admin"},{"login":"maintainer","role_name":"maintain"}]`)
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()
	megamind.OmniRunOrgSyncForTest(a.app)
	require.Equal(t, int32(4), calls.Load())
	ownerAccess := omniAccessRecord(t, a, a.user)
	require.Equal(t, "owner", ownerAccess.GetString("org_role"))
	require.Equal(t, "none", omniAccessRecord(t, a, partner).GetString("org_role"))
	memberAccess := omniAccessRecord(t, a, orgMember)
	require.Equal(t, "member", memberAccess.GetString("org_role"))
	var memberRepos map[string]string
	require.NoError(t, memberAccess.UnmarshalJSONField("repos", &memberRepos))
	require.Empty(t, memberRepos)
	var externalRepos map[string]string
	require.NoError(t, omniAccessRecord(t, a, partner).UnmarshalJSONField("repos", &externalRepos))
	require.Equal(t, "maintain", externalRepos["github.com/omni-ogtech/mainframe"])
	var repos map[string]string
	require.NoError(t, ownerAccess.UnmarshalJSONField("repos", &repos))
	require.Len(t, repos, 2)
	require.Empty(t, ownerAccess.GetString("error"))
	require.False(t, ownerAccess.GetDateTime("synced_at").IsZero())

	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "Organization authority"})
	can := func(action string, extra map[string]any) map[string]any {
		args := map[string]any{"session_id": sessionOne, "action": action}
		for key, value := range extra {
			args[key] = value
		}
		return a.tool(t, token, "can", args)
	}
	self := can("push", map[string]any{"repo": "omni-ogtech/mainframe"})
	require.Equal(t, true, self["autonomous"])
	require.Equal(t, "self", self["authority"])
	require.Equal(t, "omni-ogtech", self["org"])
	require.Equal(t, false, self["stale"])
	require.Equal(t, []any{}, self["approvers"])
	require.Equal(t, "self", can("third_party", map[string]any{"repo": "omni-ogtech/mainframe"})["authority"])
	require.Equal(t, true, can("other", map[string]any{"repo": "omni-ogtech/mainframe"})["autonomous"])
	require.Equal(t, "self", can("push", nil)["authority"], "session project includes a foreign repo")
	project.Set("repos", []string{"github.com/omni-ogtech/mainframe", "github.com/omni-ogtech/second"})
	require.NoError(t, a.app.Save(project))
	require.Equal(t, "self", can("push", nil)["authority"], "project does not affect the no-op")
	require.Equal(t, "self", can("push", map[string]any{"project_id": "duplicate"})["authority"])
	require.Equal(t, "self", can("push", map[string]any{"repo": "elsewhere/no"})["authority"])
	require.Equal(t, "self", can("push", map[string]any{"project_id": "missing"})["authority"])

	send := func(id int) map[string]any {
		return a.tool(t, token, "send", map[string]any{"session_id": sessionOne, "to": "@maintainer", "body": "Posso fazer push?", "request_id": omniUUIDn(id), "ask": map[string]any{"title": "Push", "action": "push"}})
	}
	sent := send(101)
	require.Equal(t, "self", sent["authority"])
	require.Equal(t, []any{}, sent["approvers"])
	require.Equal(t, "approvals disabled", sent["notice"])
	approval, err := a.app.FindRecordById("mm_approvals", sent["id"].(string))
	require.NoError(t, err)
	require.Equal(t, "self", approval.GetString("authority"))
	ownerAccess.Set("org_role", "member")
	ownerAccess.Set("synced_at", time.Now().Add(-2*time.Hour))
	require.NoError(t, a.app.Save(ownerAccess))
	member := can("push", nil)
	require.Equal(t, true, member["autonomous"])
	require.Equal(t, false, member["stale"])
	require.Equal(t, []any{}, member["approvers"])
	sent = send(102)
	require.Equal(t, "self", sent["authority"])
	require.Equal(t, "approvals disabled", sent["notice"])

	who := a.tool(t, token, "who", map[string]any{"project_id": "mainframe"})
	require.Equal(t, "member", omniPersonByHandle(t, who, "omni-user")["org_role"])
	require.Equal(t, []any{"@maintainer", "@omni-user"}, who["maintainers"])
	require.Equal(t, "omni-ogtech", who["org"])

	forbidden.Store(true)
	before := omniAccessRecord(t, a, a.user)
	megamind.OmniRunOrgSyncForTest(a.app)
	failed := omniAccessRecord(t, a, a.user)
	require.Equal(t, before.GetString("repos"), failed.GetString("repos"))
	require.Equal(t, before.GetString("synced_at"), failed.GetString("synced_at"))
	require.Equal(t, before.GetString("org_role"), failed.GetString("org_role"))
	require.Contains(t, failed.GetString("error"), "403")
	require.Equal(t, "self", can("push", nil)["authority"])
	sent = send(103)
	require.Equal(t, "self", sent["authority"])
	require.Equal(t, "approvals disabled", sent["notice"])
	who = a.tool(t, token, "who", map[string]any{"project_id": "mainframe"})
	require.Contains(t, who["org_sync_error"], "403")
	t.Setenv("MEGAMIND_GITHUB_TOKEN", "")
	count := calls.Load()
	megamind.OmniRunOrgSyncForTest(a.app)
	require.Equal(t, count, calls.Load())
	failed = omniAccessRecord(t, a, a.user)
	require.Equal(t, before.GetString("repos"), failed.GetString("repos"))
	require.Contains(t, failed.GetString("error"), "403") // With no token the cached sync state is untouched.
	require.Equal(t, "no authority levels", can("push", nil)["reason"])

	t.Setenv("MEGAMIND_GITHUB_TOKEN", "fake-token")
	forbidden.Store(false)
	paginate.Store(true)
	calls.Store(0)
	megamind.OmniRunOrgSyncForTest(a.app)
	require.Equal(t, int32(6), calls.Load())
	require.Equal(t, "self", can("push", nil)["authority"])
	require.Equal(t, "member", omniAccessRecord(t, a, orgMember).GetString("org_role"))
	membersForbidden.Store(true)
	megamind.OmniRunOrgSyncForTest(a.app)
	require.Contains(t, omniAccessRecord(t, a, a.user).GetString("error"), "403")
	require.Equal(t, "self", can("push", nil)["authority"])
	membersForbidden.Store(false)
	a.user.Set("github_login", "")
	require.NoError(t, a.app.Save(a.user))
	megamind.OmniRunOrgSyncForTest(a.app)
	missing := omniAccessRecord(t, a, a.user)
	require.Equal(t, "unknown", missing.GetString("org_role"))
	require.Contains(t, missing.GetString("error"), "github_login")
	repos = nil
	require.NoError(t, missing.UnmarshalJSONField("repos", &repos))
	require.Empty(t, repos)
	require.Equal(t, "no authority levels", can("push", nil)["reason"])
	sent = send(104)
	require.Equal(t, "self", sent["authority"])
	require.Equal(t, "approvals disabled", sent["notice"])
}

func TestOmniOrgAccessRules(t *testing.T) {
	a := newOmniTestAPI(t)
	admin := omniAdminToken(t, a)
	col, err := a.app.FindCollectionByNameOrId("mm_org_access")
	require.NoError(t, err)
	require.Equal(t, "@request.auth.role = 'admin'", *col.ListRule)
	require.Equal(t, *col.ListRule, *col.ViewRule)
	require.Nil(t, col.CreateRule)
	require.Nil(t, col.UpdateRule)
	require.Nil(t, col.DeleteRule)
	record := core.NewRecord(col)
	record.Set("user", a.user.Id)
	record.Set("org_role", "unknown")
	record.Set("repos", map[string]string{})
	require.NoError(t, a.app.Save(record))
	require.Equal(t, 200, a.request("GET", "/api/collections/mm_org_access/records/"+record.Id, admin, nil).Code)
	require.Equal(t, 404, a.request("GET", "/api/collections/mm_org_access/records/"+record.Id, a.token, nil).Code)
	require.NotEqual(t, 200, a.request("PATCH", "/api/collections/mm_org_access/records/"+record.Id, admin, map[string]any{"org_role": "owner"}).Code)
	require.NotEqual(t, 200, a.request("PATCH", "/api/collections/users/records/"+a.user.Id, a.token, map[string]any{"github_login": "founder"}).Code)
	duplicate := core.NewRecord(col)
	duplicate.Set("user", a.user.Id)
	require.Error(t, a.app.Save(duplicate))
	a.user.Set("github_login", "not/a/login")
	require.Error(t, a.app.Save(a.user))
	a.user.Set("github_login", "valid-login")
	require.NoError(t, a.app.Save(a.user))
	t.Setenv("MEGAMIND_GITHUB_TOKEN", "fake-token")
	authority, reason, _, _ := megamind.OmniAuthorityForTest(a.app, a.user, []string{"github.com/omni-ogtech/repo"}, "push")
	require.Equal(t, "unknown", authority)
	require.Contains(t, reason, "github_login")
	record.Set("github_login", "valid-login")
	require.NoError(t, a.app.Save(record))
	authority, reason, _, _ = megamind.OmniAuthorityForTest(a.app, a.user, []string{"github.com/omni-ogtech/repo"}, "push")
	require.Equal(t, "unknown", authority)
	require.Contains(t, reason, "sincronizada")
	require.NoError(t, a.app.Delete(record))
	authority, reason, _, _ = megamind.OmniAuthorityForTest(a.app, a.user, []string{"github.com/omni-ogtech/repo"}, "push")
	require.Equal(t, "unknown", authority)
	require.Contains(t, reason, "sincronizada")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()
	megamind.OmniRunOrgSyncForTest(a.app)
	failed := omniAccessRecord(t, a, a.user)
	require.Equal(t, "valid-login", failed.GetString("github_login"))
	require.Equal(t, "unknown", failed.GetString("org_role"))
	authority, reason, _, _ = megamind.OmniAuthorityForTest(a.app, a.user, []string{"github.com/omni-ogtech/repo"}, "push")
	require.Equal(t, "unknown", authority)
	require.Contains(t, reason, "403")
}

func TestOmniOrgAccessGitHubLoginProtection(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("USER_CREATION", "true")
	require.NoError(t, a.app.SetCollectionAuthSettings())
	users, err := a.app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	require.Contains(t, *users.CreateRule, "@request.context = 'oauth2'")
	require.Contains(t, *users.CreateRule, "@request.body.github_login:isset = false")

	open := ""
	users.CreateRule, users.UpdateRule = &open, &open
	require.NoError(t, a.app.Save(users))
	admin := omniAdminToken(t, a)
	superusers, err := a.app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	require.NoError(t, err)
	superuser := core.NewRecord(superusers)
	superuser.Set("email", "root@example.com")
	superuser.SetPassword("password123")
	require.NoError(t, a.app.Save(superuser))
	superToken, err := superuser.NewAuthToken()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, token string
		status      int
	}{
		{"guest", "", 400}, {"user", a.token, 400}, {"admin", admin, 200}, {"superuser", superToken, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"email": tc.name + "@example.com", "password": "password123", "passwordConfirm": "password123", "github_login": "Founder"}
			res := a.request("POST", "/api/collections/users/records", tc.token, body)
			require.Equal(t, tc.status, res.Code, res.Body.String())
			if tc.status == 200 {
				require.Equal(t, "Founder", omniJSON(t, res, 200)["github_login"])
			}
			res = a.request("PATCH", "/api/collections/users/records/"+a.user.Id, tc.token, map[string]any{"github_login": tc.name})
			require.Equal(t, tc.status, res.Code, res.Body.String())
			if tc.status == 200 {
				require.Equal(t, tc.name, omniJSON(t, res, 200)["github_login"])
			}
		})
	}
	for _, auth := range []*core.Record{nil, a.user} {
		record := core.NewRecord(users)
		record.Set("github_login", "Founder")
		event := &core.RecordRequestEvent{RequestEvent: &core.RequestEvent{App: a.app, Auth: auth}, Record: record}
		event.Collection = users
		event.Set(core.RequestEventKeyInfoContext, core.RequestInfoContextOAuth2)
		reached := false
		err := a.app.OnRecordCreateRequest("users").Trigger(event, func(e *core.RecordRequestEvent) error { reached = true; return nil })
		require.Error(t, err)
		require.False(t, reached)
	}
}

func TestOmniOrgAccessDuplicateLogin(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Setenv("MEGAMIND_GITHUB_TOKEN", "fake-token")
	t.Setenv("MEGAMIND_GITHUB_ORG", "omni-ogtech")
	partner, _, _ := omniChatPartner(t, a, "duplicate@example.com", "duplicate", "Duplicate laptop")
	a.user.Set("github_login", "Founder")
	require.NoError(t, a.app.Save(a.user))
	partner.Set("github_login", "founder")
	require.NoError(t, a.app.Save(partner))
	col, err := a.app.FindCollectionByNameOrId("mm_org_access")
	require.NoError(t, err)
	for _, user := range []*core.Record{a.user, partner} {
		record := core.NewRecord(col)
		record.Set("user", user.Id)
		record.Set("github_login", user.GetString("github_login"))
		record.Set("org_role", "owner")
		record.Set("repos", map[string]string{"github.com/omni-ogtech/repo": "admin"})
		record.Set("synced_at", time.Now())
		require.NoError(t, a.app.Save(record))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[{"login":"founder"}]`) }))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()
	for _, token := range []string{"fake-token", ""} {
		t.Setenv("MEGAMIND_GITHUB_TOKEN", token)
		megamind.OmniRunOrgSyncForTest(a.app)
		for _, user := range []*core.Record{a.user, partner} {
			access := omniAccessRecord(t, a, user)
			require.Equal(t, "unknown", access.GetString("org_role"))
			require.Contains(t, access.GetString("error"), "duplicado")
			require.True(t, access.GetDateTime("synced_at").IsZero())
			var repos map[string]string
			require.NoError(t, access.UnmarshalJSONField("repos", &repos))
			require.Empty(t, repos)
			authority, _, approvers, _ := megamind.OmniAuthorityForTest(a.app, user, []string{"github.com/omni-ogtech/repo"}, "push")
			require.Equal(t, "unknown", authority)
			require.Empty(t, approvers)
		}
	}
}

func TestOmniOrgAccessNoAuthorityLevels(t *testing.T) {
	t.Setenv("MEGAMIND_GITHUB_ORG", "omni-ogtech")
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	omniHello(t, a, token, map[string]any{"session_id": sessionOne, "label": "No authority levels"})
	for _, action := range []string{"push", "pr", "merge", "deploy", "production", "destructive", "third_party", "other"} {
		for _, githubToken := range []string{"", "fake-token"} {
			t.Setenv("MEGAMIND_GITHUB_TOKEN", githubToken)
			for _, repo := range []string{"", "elsewhere/repo", "omni-ogtech/repo"} {
				args := map[string]any{"session_id": sessionOne, "action": action}
				if repo != "" {
					args["repo"] = repo
				}
				result := a.tool(t, token, "can", args)
				require.Equal(t, map[string]any{"autonomous": true, "authority": "self", "reason": "no authority levels", "approvers": []any{}, "org": "omni-ogtech", "stale": false}, result)
			}
		}
	}
}
