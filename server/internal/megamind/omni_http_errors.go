package megamind

import (
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/pocketbase/pocketbase/tools/router"
)

// Cover returned errors, including PocketBase rate and body limits, without
// rewriting successful responses, protocol-specific JSON, redirects or SSE.
func bindOmniHTTPErrorEnvelope(g *router.RouterGroup[*core.RequestEvent]) {
	g.Bind(&hook.Handler[*core.RequestEvent]{
		Priority: apis.DefaultPanicRecoverMiddlewarePriority - 1,
		Func: func(e *core.RequestEvent) error {
			err := e.Next()
			if err == nil || e.Written() {
				return err
			}
			apiErr := router.ToApiError(err)
			code := "invalid_request"
			switch apiErr.Status {
			case http.StatusUnauthorized:
				code = "unauthenticated"
			case http.StatusForbidden:
				code = "forbidden"
			case http.StatusNotFound:
				code = "not_found"
			case http.StatusConflict:
				code = "conflict"
			case http.StatusRequestEntityTooLarge:
				code = "payload_too_large"
			case http.StatusTooManyRequests:
				code = "rate_limited"
			default:
				if apiErr.Status >= 500 {
					code = "upstream_unavailable"
				}
			}
			return directoryError(apiErr.Status, code, apiErr.Message).write(e)
		},
	})
}
