package megamind

import (
	"net/http"
	"slices"

	"github.com/pocketbase/pocketbase/core"
)

// Set by the hub build using go build -ldflags -X.
var (
	buildCommit = "dev"
	builtAt     = "dev"
)

func omniBindHealth(se *core.ServeEvent) {
	// PocketBase already owns this route. Extend its response after the
	// standard router middleware without registering a conflicting pattern.
	se.Router.BindFunc(func(e *core.RequestEvent) error {
		if e.Request.URL.Path == "/api/health" && (e.Request.Method == http.MethodGet || e.Request.Method == http.MethodHead) {
			return omniHealth(e)
		}
		return e.Next()
	})
	if path := companyAPIPrefix() + "/health"; path != "/api/health" {
		se.Router.GET(path, omniHealth)
	}
}

func omniHealth(e *core.RequestEvent) error {
	// Preserve PocketBase's health payload, including its superuser-only data.
	data := map[string]any{}
	if e.HasSuperuserAuth() {
		data["canBackup"] = !e.App.Store().Has(core.StoreKeyActiveBackup)
		data["realIP"] = e.RealIP()
		proxyHeader := ""
		for _, header := range append(slices.Clone(e.App.Settings().TrustedProxy.Headers), "CF-Connecting-IP", "Fly-Client-IP", "X‑Forwarded-For") {
			if e.Request.Header.Get(header) != "" {
				proxyHeader = header
				break
			}
		}
		data["possibleProxyHeader"] = proxyHeader
	}
	directory := map[string]any{"enforced": directoryEnforced(e.App), "features": directoryFeatures(e.App)}
	if directoryAccountLogin() {
		directory["login_url"] = companyAPIPrefix() + "/auth/oidc/start"
	}
	return e.JSON(http.StatusOK, map[string]any{
		"code": http.StatusOK, "message": "API is healthy.", "data": data,
		"directory": directory,
		// Calls by old MCP tool names: an alias with zero hits for 7 days
		// is deleted (omniMCPAliases).
		"mcp_aliases": omniAliasReport(e.App),
		"version":     buildCommit, "built_at": builtAt,
	})
}
