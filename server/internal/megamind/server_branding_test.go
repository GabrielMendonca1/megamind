//go:build testing

package megamind_test

import (
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/site"
	"github.com/stretchr/testify/require"
)

func requirePageHeaders(t *testing.T, h http.Header) {
	t.Helper()
	require.Equal(t, site.CSP, h.Get("Content-Security-Policy"))
	require.Contains(t, site.CSP, "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self';")
	require.Contains(t, site.CSP, "form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	require.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
}

func TestServerTenantBranding(t *testing.T) {
	for _, tc := range []struct{ tenant, brand, name string }{
		{"", "omni", "Omni"},
		{"omni", "omni", "Omni"},
		{"arca", "arca", "ARCA"},
	} {
		t.Run(tc.brand+tc.tenant, func(t *testing.T) {
			t.Setenv("MEGAMIND_TENANT", tc.tenant)
			t.Setenv("MEGAMIND_EMAIL_CODE_LOGIN", "true")
			t.Setenv("MEGAMIND_NAME", "")
			a := newOmniTestAPI(t)
			page := a.request("GET", "/", "", nil)
			require.Equal(t, http.StatusOK, page.Code)
			requirePageHeaders(t, page.Header())
			body := page.Body.String()
			require.Contains(t, body, "<title>"+tc.name+"</title>")
			require.Contains(t, body, `data-api="/api/`+tc.brand+`"`)
			require.Contains(t, body, `id="code-request"`, "e-mail code sign-in")
			require.Contains(t, body, `id="password-form"`, "password sign-in")
			require.NotContains(t, body, "OMNI_EMAIL_CODE_LOGIN")
			for _, file := range []string{"manifest.json", "icon.svg", "icon.png"} {
				response := a.request("GET", "/static/"+file+"?v=tenant-v1", "", nil)
				require.Equal(t, http.StatusOK, response.Code)
				expected, err := fs.ReadFile(site.StaticFS, "brand/"+tc.brand+"/"+file)
				require.NoError(t, err)
				require.Equal(t, expected, response.Body.Bytes())
				require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
				require.Equal(t, "nosniff", response.Header().Get("X-Content-Type-Options"))
				if file == "manifest.json" {
					require.Contains(t, response.Body.String(), tc.name)
				}
			}
		})
	}
}

func TestSitePages(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "")
	t.Setenv("MEGAMIND_NAME", "")
	t.Setenv("MEGAMIND_EMAIL_CODE_LOGIN", "")
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "")
	a := newOmniTestAPI(t)
	for _, tc := range []struct{ path, page, title string }{
		{"/", "signin", "Omni"},
		{"/forgot-password", "forgot", "Omni"},
		{"/reset-password/tok3n.part-2", "reset", "Redefinir senha | Omni"},
		{"/devices", "devices", "Dispositivos | Omni"},
		{"/devices/approve", "approve", "Autorizar dispositivo | Omni"},
		{"/devices/approve?code=ABCD-EFGH-JKMN", "approve", "Autorizar dispositivo | Omni"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := a.request("GET", tc.path, "", nil)
			require.Equal(t, http.StatusOK, r.Code)
			require.Contains(t, r.Header().Get("Content-Type"), "text/html")
			require.Equal(t, "no-store", r.Header().Get("Cache-Control"))
			requirePageHeaders(t, r.Header())
			body := r.Body.String()
			require.Contains(t, body, "<title>"+tc.title+"</title>")
			require.Contains(t, body, `data-page="`+tc.page+`"`)
			require.Contains(t, body, `<script src="/static/app.js?v=`)
			require.Contains(t, body, `<link rel="stylesheet" href="/static/app.css?v=`)
			// The CSP forbids inline code: one external script, no inline styles or handlers.
			require.Equal(t, 1, strings.Count(body, "<script"))
			require.NotContains(t, body, " style=")
			require.NotContains(t, body, " onclick=")
			require.NotContains(t, body, "ABCD", "the code is read by the script, never echoed")
		})
	}
	signin := a.request("GET", "/", "", nil).Body.String()
	require.Contains(t, signin, `id="password-form"`)
	require.Contains(t, signin, `href="/forgot-password"`)
	require.NotContains(t, signin, `id="code-request"`, "e-mail code is opt-in")
	require.NotContains(t, signin, "Entrar com Megamind", "no directory sign-in without MEGAMIND_ACCOUNT_LOGIN")

	for file, contentType := range map[string]string{"app.js": "text/javascript", "app.css": "text/css"} {
		r := a.request("GET", "/static/"+file+"?v=dev", "", nil)
		require.Equal(t, http.StatusOK, r.Code)
		require.Contains(t, r.Header().Get("Content-Type"), contentType)
		require.Equal(t, "nosniff", r.Header().Get("X-Content-Type-Options"))
		expected, err := fs.ReadFile(site.StaticFS, file)
		require.NoError(t, err)
		require.Equal(t, expected, r.Body.Bytes())
	}
	js := a.request("GET", "/static/app.js", "", nil).Body.String()
	for _, endpoint := range []string{
		"pocketbase_auth", "/api/collections/users/auth-with-password", "/api/collections/users/request-otp",
		"/api/collections/users/auth-with-otp", "/api/collections/users/request-password-reset",
		"/api/collections/users/confirm-password-reset", "/api/collections/mm_agents/records",
		"/devices/enrollments/inspect", "/devices/enrollments/approve", "/devices/enrollments/deny", "/revoke",
	} {
		require.Contains(t, js, endpoint)
	}

	// Unknown pages are PocketBase 404s; API routes are never shadowed by a page.
	for _, path := range []string{"/containers", "/system/abc", "/settings/general", "/static/missing.js", "/devices/other"} {
		require.Equal(t, http.StatusNotFound, a.request("GET", path, "", nil).Code, path)
	}
	require.Equal(t, http.StatusOK, a.request("GET", "/api/health", "", nil).Code)
	devices := a.request("GET", "/api/omni/devices", "", nil)
	require.Equal(t, http.StatusUnauthorized, devices.Code)
	require.NotContains(t, devices.Header().Get("Content-Type"), "text/html")
	require.Equal(t, http.StatusOK, a.request("GET", "/api/omni/devices", a.token, nil).Code)
	require.NotContains(t, a.request("GET", "/api/beszel/first-run", "", nil).Header().Get("Content-Type"), "text/html")
	require.Equal(t, http.StatusNotFound, a.request("GET", "/api/beszel/first-run", "", nil).Code)
	owner := a.request("GET", "/static/owner-consent", "", nil)
	require.NotEqual(t, http.StatusNotFound, owner.Code, "the Megamind owner consent page stays reachable")
}

func TestSiteDirectoryLoginAndPasswordOff(t *testing.T) {
	t.Setenv("MEGAMIND_TENANT", "")
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "1")
	t.Setenv("MEGAMIND_EMAIL_CODE_LOGIN", "")
	t.Setenv("DISABLE_PASSWORD_AUTH", "true")
	a := newOmniTestAPI(t)
	body := a.request("GET", "/", "", nil).Body.String()
	require.Contains(t, body, `<a class="button outline" id="megamind-login" href="/api/omni/auth/oidc/start">Entrar com Megamind</a>`)
	require.NotContains(t, body, `id="password-form"`)
	require.NotContains(t, body, `href="/forgot-password"`)
	require.NotContains(t, a.request("GET", "/forgot-password", "", nil).Body.String(), `id="forgot-form"`)
}

func TestPasswordResetLinkHasAPage(t *testing.T) {
	a := newOmniTestAPI(t)
	users, err := a.app.FindCollectionByNameOrId("users")
	require.NoError(t, err)
	require.Contains(t, users.ResetPasswordTemplate.Body, "/reset-password/{TOKEN}")
	require.Equal(t, http.StatusOK, a.request("GET", "/reset-password/abc.def", "", nil).Code)
}
