package megamind

import (
	_ "embed"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

// The owner grant has no expiry any more: connecting the Duet (approving the
// Megamind broker on the hub's OAuth page) is the consent, and it lasts until
// the person disconnects. The old renewal page stays at its address only to
// say so to links and clients that still open it (mm up to 0.3).
const omniOwnerConsentPagePath = "/static/owner-consent"

//go:embed omni_owner_consent.html
var omniOwnerConsentHTML string

func registerOmniOwnerConsent(se *core.ServeEvent) {
	se.Router.GET(omniOwnerConsentPagePath, func(e *core.RequestEvent) error {
		h := e.Response.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		return e.HTML(http.StatusOK, omniOwnerConsentHTML)
	}).Unbind(apis.DefaultActivityLoggerMiddlewareId)
}
