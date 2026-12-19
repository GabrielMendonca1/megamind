package megamind

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
)

// Mount binds the Megamind record hooks on the users collection.
// The hub calls it from setCollectionAuthSettings.
func Mount(app core.App) {
	app.OnRecordCreateRequest("users").Bind(&hook.Handler[*core.RecordRequestEvent]{Id: "omni-github-login", Func: omniProtectGitHubLogin})
	app.OnRecordUpdateRequest("users").Bind(&hook.Handler[*core.RecordRequestEvent]{Id: "omni-github-login", Func: omniProtectGitHubLogin})
}

// OnServe repairs private room channels and registers the Megamind HTTP
// routes. The hub calls it before the router is built. A failed repair stops
// the start: the hub does not serve while private rows sit on the group
// channel.
func OnServe(se *core.ServeEvent) error {
	if err := RepairPrivateRoomChannels(se.App); err != nil {
		return fmt.Errorf("megamind private room channel repair: %w", err)
	}
	bindMMMinVersion(se)
	omniBindHealth(se)
	RegisterRoutes(se)
	directoryBackfillHandles(se.App)
	return nil
}

// ApplyCollectionAlias wraps the built server handler with the omni_*/arca_*
// collection alias. The hub calls it after se.Next(), once the handler exists.
func ApplyCollectionAlias(se *core.ServeEvent) {
	if se.Server != nil && se.Server.Handler != nil {
		se.Server.Handler = megamindCollectionAlias(se.Server.Handler)
	}
}

// DirectoryLoginURL is the "Entrar com Megamind" path when the hub delegates
// sign-in to its directory, or "" when it does not (same value as
// /api/health directory.login_url).
func DirectoryLoginURL() string { return directoryLoginURL() }

// Version is the commit the binary was built from ("dev" without ldflags).
func Version() string { return buildCommit }
