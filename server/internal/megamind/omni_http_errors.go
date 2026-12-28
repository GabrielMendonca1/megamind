package megamind

import (
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/pocketbase/pocketbase/tools/router"
)

var omniHTTPCodes = map[int]string{
	http.StatusUnauthorized:          "unauthenticated",
	http.StatusForbidden:             "forbidden",
	http.StatusNotFound:              "not_found",
	http.StatusConflict:              "conflict",
	http.StatusRequestEntityTooLarge: "payload_too_large",
	http.StatusTooManyRequests:       "rate_limited",
}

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
			code := omniHTTPCodes[apiErr.Status]
			if apiErr.Status >= 500 {
				code = "upstream_unavailable"
			} else if code == "" {
				code = "invalid_request"
			}
			return httpError(e, apiErr.Status, code, apiErr.Message)
		},
	})
}
