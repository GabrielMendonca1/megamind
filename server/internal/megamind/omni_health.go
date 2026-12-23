package megamind

import (
	"net/http"

	"github.com/pocketbase/pocketbase/core"
)

// Set by the hub build using go build -ldflags -X.
var (
	buildCommit = "dev"
	builtAt     = "dev"
)

// omniHealth is GET /api/<slug>/health. The server's own is /api/health.
func omniHealth(e *core.RequestEvent) error {
	return e.JSON(http.StatusOK, map[string]any{
		"code": http.StatusOK, "message": "API is healthy.",
		"directory": map[string]any{"enforced": true, "features": serverFeatures(e.App)},
		// Calls by old MCP tool names: an alias with zero hits for 30 days
		// is deleted (omniMCPAliases).
		"mcp_aliases": omniAliasReport(e.App),
		"version":     buildCommit, "built_at": builtAt,
	})
}

// Version is the commit the binary was built from ("dev" without ldflags) and
// when.
func Version() (commit, built string) { return buildCommit, builtAt }
