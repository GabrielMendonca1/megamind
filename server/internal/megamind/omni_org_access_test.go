//go:build testing

package megamind_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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
	require.NoError(t, a.app.SetCollectionAuthSettings())
	users, err := a.app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	require.Nil(t, users.CreateRule, "no self sign-up: an admin creates users")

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
