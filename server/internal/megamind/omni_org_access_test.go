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
