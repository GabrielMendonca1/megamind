//go:build testing

package megamind

import (
	"context"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/security"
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
	previous := GitHubAPI
	GitHubAPI = base
	return func() { GitHubAPI = previous }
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
func OmniContextPassRunningForTest(app core.App) bool { return stateOf(app).contextPass.Load() }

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

// OmniUserRequestTransitionForTest exercises authorization with stale auth records.
func OmniUserRequestTransitionForTest(tx core.App, r, user, device *core.Record) string {
	if f := omniUserRequestTransition(tx, r, "accepted", "", user, device); f != nil {
		return f.Code
	}
	return ""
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

// OmniAwaitCommandForTest is one await probe of a command for a caller whose
// user and device records were loaded before the probe.
func OmniAwaitCommandForTest(app core.App, user, device *core.Record, id string) (map[string]any, bool) {
	return omniV8AwaitState(omniScope{app: app, user: user, device: device}, omniAwaitTarget{id, "command"})
}

// PersonalSessionIDForTest is the personal identity mm derives per device.
func PersonalSessionIDForTest(device string) string { return omniPersonalSessionID(device) }

// EventLogSweepForTest runs the stalled/lost sweep of the event log now.
func EventLogSweepForTest(app core.App) { omniSessionSweep(app) }

// OmniCatalogTool reports whether name is a catalog tool of the hub.
func OmniCatalogTool(name string) bool { return omniMCPDefByName(name) != nil }

// OmniRehomeForTest runs the per-minute rehome sweep once.
func OmniRehomeForTest(app core.App) { omniRehome(app, "", time.Now()) }

// ReceiptSeedForTest binds an item to a person (and session) the way a wake
// did; ReceiptReadForTest is when that person read it ("" while unread).
func ReceiptSeedForTest(app core.App, item, person, session string) error {
	_, err := app.DB().NewQuery(`INSERT INTO receipts (item, person, session) VALUES ({:i}, {:p}, {:s})
 ON CONFLICT (item, person) DO UPDATE SET session = excluded.session, lease_until = ''`).Bind(dbx.Params{"i": item, "p": person, "s": session}).Execute()
	return err
}

func ReceiptReadForTest(app core.App, item, person string) string {
	rc, _ := receiptOf(app, item, person)
	return rc.Read
}

// ReceiptsForTest lists the (delivered_at, read_at) of every receipt of an item.
func ReceiptsForTest(app core.App, item string) [][2]string {
	out := [][2]string{}
	for _, rc := range receiptsOf(app, item) {
		out = append(out, [2]string{rc.Delivered, rc.Read})
	}
	return out
}

// AppForTest is the company's PocketBase app.
func AppForTest(c *Company) core.App { return c.app }

// MemberForTest adds an active member and returns its user.
func MemberForTest(app core.App, email, role string) (*core.Record, error) {
	id := "acc_" + strings.ToLower(security.RandomStringWithAlphabet(20, "abcdefghijklmnopqrstuvwxyz234567"))
	if _, err := memberSet(app, Member{Account: id, Email: strings.ToLower(email), Role: role, Active: true}); err != nil {
		return nil, err
	}
	return app.FindAuthRecordByEmail("users", strings.ToLower(email))
}

// AccountForTest is the account behind a user.
func AccountForTest(app core.App, user string) string {
	member, err := memberFind(app, "user", user)
	if err != nil {
		return ""
	}
	return member.GetString("account")
}

// StateForTest gives a bare app the state of a company.
func StateForTest(app core.App, slug string) core.App {
	app.Store().Set(companyKey, newState(Settings{Slug: slug, Name: slug, URL: "https://mainframe.example"}))
	return app
}

// OmniStartContextPassForTest is what the context cron runs.
func OmniStartContextPassForTest(app core.App) { omniStartContextPass(app) }

// EventFeedForTest reads the event log as the holder of a device credential.
func EventFeedForTest(app core.App, credential string, q EventQuery) (EventPage, error) {
	device, err := app.FindFirstRecordByFilter("mm_devices", "credential_hash = {:hash}", dbx.Params{"hash": omniHash(credential)})
	if err != nil {
		return EventPage{}, err
	}
	user, err := app.FindRecordById("users", device.GetString("owner"))
	if err != nil {
		return EventPage{}, err
	}
	page, f := omniEventFeed(omniScope{app: app, user: user, device: device}, q)
	if f != nil {
		return page, f
	}
	return page, nil
}

// QueryForTest reads one row of the company's database.
func (c *Company) QueryForTest(q string, out ...any) {
	if err := c.app.DB().NewQuery(q).Row(out...); err != nil {
		panic(err)
	}
}

// SessionTaskSweepForTest runs the minute sweep of the tasks given with start_session.
func SessionTaskSweepForTest(app core.App) { sessionTaskSweep(app, time.Now()) }

// SessionTaskSweepSQL is what that sweep reads.
const SessionTaskSweepSQL = sessionTaskSweepSQL

// BoardSweepForTest runs the minute sweep of the company board once.
func BoardSweepForTest(app core.App) { boardSweep(app) }

// BoardHotSQL is what the board reads every minute or every turn.
var BoardHotSQL = map[string]string{"counts": boardCountsSQL, "taken": boardSweepSQL + boardTakenSQL, "due": boardSweepSQL + boardOfferDueSQL, "at work": boardAtWorkSQL}

// TeamsSweepForTest is the minute of the teams at now: schedules, approvals and
// the runs that are missing.
func TeamsSweepForTest(app core.App, now time.Time) error { return teamsMinute(app, now) }

// OmniCloseUndeliverableForTest and OmniExpireRequestsForTest run one sweep now.
func OmniCloseUndeliverableForTest(app core.App) { omniCloseUndeliverable(app, time.Now()) }
func OmniExpireRequestsForTest(app core.App)     { omniExpireRequests(app, time.Now()) }

// HiveArgsForTest are the tools of the hive with the names of their arguments.
func HiveArgsForTest() map[string][]string {
	out := map[string][]string{}
	for tool, args := range hiveArgs {
		for _, arg := range args {
			out[tool] = append(out[tool], arg.name)
		}
	}
	return out
}
