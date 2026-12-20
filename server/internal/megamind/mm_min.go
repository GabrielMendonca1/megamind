package megamind

import (
	"regexp"

	"github.com/pocketbase/pocketbase/core"
)

var mmMinVersion = regexp.MustCompile(`^v?[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-[A-Za-z0-9][A-Za-z0-9.-]{0,31})?$`)

// bindMMMinVersion answers every request with MEGAMIND_MM_MIN_VERSION as
// Megamind-Min-Mm (the site does the same): mm 0.4+ below it updates itself
// at once. mm names its own version in Megamind-Mm-Version; an mm that sends
// none predates self-update.
func bindMMMinVersion(se *core.ServeEvent) {
	se.Router.BindFunc(func(e *core.RequestEvent) error {
		if min := env("MM_MIN_VERSION"); mmMinVersion.MatchString(min) {
			e.Response.Header().Set("Megamind-Min-Mm", min)
		}
		return e.Next()
	})
}
