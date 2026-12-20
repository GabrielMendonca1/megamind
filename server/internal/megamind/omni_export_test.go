//go:build testing

package megamind

import (
	"context"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// OmniTouchDeviceForTest exposes the presence write so tests can hand it a
// record loaded before a concurrent revoke. Test-only build tag.
func OmniTouchDeviceForTest(app core.App, device *core.Record) { omniTouchDevice(app, device) }

// OmniExpireForTest runs the approval/request expiry sweep normally driven by
// cron, so tests do not have to wait 24 h. Test-only build tag.
func OmniExpireForTest(app core.App) { omniExpire(app) }

// OmniSetChatExpireBatchForTest shrinks the attachment expiry page so a test
// can cover more than one batch, and returns the restore function. Test-only
// build tag.
func OmniSetChatExpireBatchForTest(size int) func() {
	previous := omniChatExpireBatch
	omniChatExpireBatch = size
	return func() { omniChatExpireBatch = previous }
}

// OmniSetGitHubAPIForTest points the project-context client at a local httptest
// server and returns the restore function. Test-only build tag.
func OmniSetGitHubAPIForTest(base string) func() {
	previous := omniGitHubAPI
	omniGitHubAPI = base
	return func() { omniGitHubAPI = previous }
}

// OmniSetContextPassSyncForTest runs the context pass triggered by an import
// inline, so a test can assert on the collection right after the sync answers
// and no goroutine outlives the test app. Test-only build tag.
func OmniSetContextPassSyncForTest(sync bool) func() {
	previous := omniContextPassSync
	omniContextPassSync = sync
	return func() { omniContextPassSync = previous }
}

// OmniContextPassRunningForTest reports whether a background context pass is
// still in flight. Test-only build tag.
func OmniContextPassRunningForTest() bool { return omniContextPassRunning.Load() }

// OmniRunContextPassForTest runs one STATUS.md/AGENTS.md pass inline, without
// the projects.json import that normally triggers it. Test-only build tag.
func OmniRunContextPassForTest(app core.App) { omniSyncProjectsContext(context.Background(), app) }

// OmniContextFailureForTest reads one project's context and returns only the
// failure reason, so a test can assert it without a collection. Test-only.
func OmniContextFailureForTest(ctx context.Context, repos []string, token string) string {
	return omniFetchProjectContext(ctx, repos, token).Failure
}

func OmniSetOrgSyncSyncForTest(sync bool) func() {
	previous := omniOrgSyncSync
	omniOrgSyncSync = sync
	return func() { omniOrgSyncSync = previous }
}

func OmniRunOrgSyncForTest(app core.App) { omniStartOrgSync(app) }

func OmniAuthorityForTest(app core.App, user *core.Record, repos []string, action string) (string, string, []string, bool) {
	return omniAuthority(app, user, repos, action)
}

// OmniUserRequestTransitionForTest exercises authorization with stale auth records.
func OmniUserRequestTransitionForTest(tx core.App, r, user, device *core.Record) string {
	if f := omniUserRequestTransition(tx, r, "accepted", "", user, device); f != nil {
		return f.Code
	}
	return ""
}

// OmniInboxItemForTest converts one legacy inbox entry without the read
// pipeline, so tests can feed entries whose request row is gone.
func OmniInboxItemForTest(app core.App, entry map[string]any, self string) map[string]any {
	return omniInboxItem(app, entry, self)
}

// OmniSSHKeyRateWindowForTest reports which ssh-key limiter bucket holds a
// window for key. Test-only build tag.
func OmniSSHKeyRateWindowForTest(key string) (public, authenticated bool) {
	omniSSHKeyWrites.public.mu.Lock()
	_, public = omniSSHKeyWrites.public.windows[key]
	omniSSHKeyWrites.public.mu.Unlock()
	omniSSHKeyWrites.authenticated.mu.Lock()
	_, authenticated = omniSSHKeyWrites.authenticated.windows[key]
	omniSSHKeyWrites.authenticated.mu.Unlock()
	return public, authenticated
}

// OmniSpawnSweepForTest runs the minute sweep that starts Agents for waiting
// person items. Test-only build tag.
func OmniSpawnSweepForTest(app core.App) { omniSpawnSweep(app) }

func DirectoryBackfillHandlesForTest(app core.App) { directoryBackfillHandles(app) }

func SmokeOAuthTokenForTest(app core.App, email string) (string, error) {
	return omniSmokeOAuthToken(app, email)
}
func SmokeOAuthRevokeForTest(app core.App) error { return omniSmokeOAuthRevoke(app) }

// EnsurePrivateRoomForTest creates a private room with any valid key.
func EnsurePrivateRoomForTest(app core.App, key, email string) error {
	return omniEnsurePrivateRoom(app, key, email)
}

// OmniChatPostToRoomForTest posts body by user on the group channel with room
// as its room and returns the stored channel, or the failure code.
func OmniChatPostToRoomForTest(app core.App, user *core.Record, room, body string) (string, string) {
	author := omniChatAuthor{user: user, kind: "human", v7: &omniV7Metadata{room: room, suppressWake: true}}
	out, f := omniChatPostTx(app, author, omniChatChannel(), omniChatChannel(), body, "", "", "", nil)
	if f != nil {
		return "", f.Code
	}
	return out["channel"].(string), ""
}

// OmniAwaitCommandForTest is one await probe of a command for a caller whose
// user and device records were loaded before the probe.
func OmniAwaitCommandForTest(app core.App, user, device *core.Record, id string) (map[string]any, bool) {
	return omniV8AwaitState(omniScope{app: app, user: user, device: device}, omniAwaitTarget{id, "command"})
}

// PersonalSessionIDForTest is the personal identity mm derives per device.
func PersonalSessionIDForTest(device string) string { return omniPersonalSessionID(device) }

// EventLogSweepForTest runs the stalled/lost sweep of the event log now.
func EventLogSweepForTest(app core.App) { eventLog.sweep(app) }

// OmniCatalogTool reports whether name is a catalog tool of the hub.
func OmniCatalogTool(name string) bool { return omniMCPDefByName(name) != nil }

// OmniRehomeForTest runs the per-minute rehome sweep once.
func OmniRehomeForTest(app core.App) { omniRehome(app, "", time.Now()) }
