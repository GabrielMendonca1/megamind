//go:build testing

package megamind

import (
	"context"
	"encoding/json"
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
	author := omniChatAuthor{user: user, kind: "human", stamp: &itemStamp{room: room, suppressWake: true}}
	out, f := omniChatPostTx(app, author, Tenant(app), Tenant(app), body, "", "", "", nil)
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
func EventLogSweepForTest(app core.App) { omniSessionSweep(app) }

// OmniCatalogTool reports whether name is a catalog tool of the hub.
func OmniCatalogTool(name string) bool { return omniMCPDefByName(name) != nil }

// OmniRehomeForTest runs the per-minute rehome sweep once.
func OmniRehomeForTest(app core.App) { omniRehome(app, "", time.Now()) }

// LegacyRecordForTest is an item seen with the fields of the table it
// replaced (mm_requests, mm_messages, mm_chat_messages, mm_handoffs), so the
// tests that inspected those tables keep their assertions on the new model.
// The read state comes from the recipient's receipt.
func LegacyRecordForTest(app core.App, table, id string) (*core.Record, error) {
	r, err := itemFind(app, id)
	if err != nil {
		return nil, err
	}
	out := core.NewRecord(core.NewBaseCollection(table))
	out.Id = r.Id
	set := func(kv ...any) {
		for i := 0; i+1 < len(kv); i += 2 {
			out.Set(kv[i].(string), kv[i+1])
		}
	}
	data := itemData(r)
	str := func(k string) string { v, _ := data[k].(string); return v }
	kind, value := itemAddress(r)
	rc, _ := receiptOf(app, r.Id, r.GetString("to_person"))
	set("created", r.GetString("created"), "expires_at", r.GetString("expires_at"), "project", r.GetString("project"), "body", r.GetString("body"),
		"attachments", r.Get("attachments"), "attachments_meta", r.Get("attachments_meta"), "parts", r.GetString("parts"),
		"thread_id", r.GetString("thread"), "reply_to", r.GetString("reply_to"), "room_id", str("room_id"), "private_session", str("private_session"))
	switch table {
	case "mm_requests", "mm_messages":
		if r.GetString("place") != "" {
			return nil, errItemNotFound
		}
		set("from_session", r.GetString("from_session"), "from_device", r.GetString("from_device"), "from_owner", r.GetString("from_person"),
			"from_owner_name", str("from_name"), "from_label", str("from_label"), "from_via", r.GetString("via"),
			"to_kind", kind, "to_value", value, "to_owner", r.GetString("to_person"), "request_id", itemRequestID(r),
			"delivered_at", rc.Delivered, "acked_at", rc.Read, "handled_at", rc.Read, "steer_mode", str("steer_mode"), "steer_sender_device", str("steer_sender_device"))
		if table == "mm_requests" {
			if r.GetString("kind") != itemAsk {
				return nil, errItemNotFound
			}
			set("status", itemWireState(itemAsk, r.GetString("state")), "title", r.GetString("title"), "result", r.GetString("result"),
				"updated_at", r.GetString("updated"), "handled_by_session", r.GetString("assignee"), "handled_by", str("handled_by"),
				"handled_by_name", str("handled_by_name"), "reply_via", str("reply_via"), "reply_from_owner_id", str("reply_from_owner_id"),
				"reply_from_via", str("reply_from_via"), "result_owner_id", str("result_owner_id"), "result_via", str("result_via"),
				"result_session_id", str("result_session_id"), "inbox_handled_by_session", firstNonEmpty(str("inbox_handled_by_session"), map[bool]string{true: rc.Session}[rc.Read != ""]),
				"space_id", str("space_id"), "from_role", str("from_role"), "browser_origin", itemDataBool(r, "browser_origin"), "board_state", "")
			var notified string
			_ = app.DB().NewQuery(`SELECT COALESCE(json_extract(m.data, '$.update'), '') FROM items m JOIN receipts rc ON rc.item = m.id
 WHERE m.reply_to = {:id} AND json_extract(m.data, '$.update') IS NOT NULL AND rc.read_at != '' ORDER BY m.created DESC LIMIT 1`).Bind(map[string]any{"id": r.Id}).Row(&notified)
			set("notified_status", itemWireState(itemAsk, notified))
		} else {
			if r.GetString("kind") != itemMessage {
				return nil, errItemNotFound
			}
			handled := ""
			if rc.Read != "" {
				handled = rc.Session
			}
			set("handled_by_session", handled)
		}
	case "mm_chat_messages":
		if r.GetString("place") == "" {
			return nil, errItemNotFound
		}
		a, b, _ := omniChatMembers(r.GetString("place"))
		if owner, ok := omniPrivateRoomOwner(r.GetString("place")); ok {
			a, b = owner, owner
		}
		set("channel", r.GetString("place"), "author", r.GetString("from_person"), "author_kind", str("author_kind"), "author_name", str("author_name"),
			"author_session", r.GetString("from_session"), "author_label", str("author_label"), "mentions", jsonText(data["mentions"]), "request_id", r.GetString("client_id"),
			"member_a", a, "member_b", b, "from_via", r.GetString("via"), "from_owner_id", r.GetString("from_person"),
			"space", strings.TrimPrefix(r.GetString("place"), "space:"), "room_routed", itemDataBool(r, "room_routed"))
	case "mm_handoffs":
		if r.GetString("kind") != itemHandoff {
			return nil, errItemNotFound
		}
		set("session", r.GetString("from_session"), "device", r.GetString("from_device"), "owner", r.GetString("from_person"), "owner_name", str("from_name"),
			"branch", str("branch"), "paths", data["paths"], "summary", r.GetString("body"), "created_at", r.GetString("created"), "from_via", r.GetString("via"))
	}
	return out, nil
}

// SeedLegacyForTest stores an item from the fields of the table it replaced
// (mm_requests, mm_messages, mm_handoffs), for tests that seeded those
// tables directly.
func SeedLegacyForTest(app core.App, table string, f map[string]any) (*core.Record, error) {
	str := func(k string) string { v, _ := f[k].(string); return v }
	kind := map[string]string{"mm_requests": itemAsk, "mm_messages": itemMessage, "mm_handoffs": itemHandoff, "mm_chat_messages": itemMessage}[table]
	r, err := itemNew(app, kind)
	if err != nil {
		return nil, err
	}
	switch table {
	case "mm_requests", "mm_messages":
		toKind, toValue := str("to_kind"), str("to_value")
		if toKind == "" {
			toKind = "session"
		}
		itemSetAddress(r, toKind, toValue, omniOwnerOfAddress(app, toKind, toValue))
		r.Set("from_session", str("from_session"))
		r.Set("from_person", str("from_owner"))
		r.Set("from_device", str("from_device"))
		r.Set("via", str("from_via"))
		r.Set("project", str("project"))
		r.Set("title", str("title"))
		r.Set("body", str("body"))
		r.Set("result", str("result"))
		r.Set("client_id", itemClient(str("from_session"), str("request_id")))
		if kind == itemAsk {
			status := str("status")
			if status == "" {
				status = "sent"
			}
			r.Set("state", itemStateFromWire(itemAsk, status))
		}
		itemSetData(r, "from_name", str("from_owner_name"), "from_label", str("from_label"))
	case "mm_chat_messages":
		r.Set("place", str("channel"))
		r.Set("from_person", str("author"))
		r.Set("from_session", str("author_session"))
		r.Set("project", str("project"))
		r.Set("body", str("body"))
		r.Set("reply_to", str("reply_to"))
		if owner, ok := omniPrivateRoomOwner(str("channel")); ok {
			r.Set("to_person", owner)
		}
		itemSetData(r, "author_kind", str("author_kind"), "author_name", str("author_name"), "author_label", str("author_label"), "room_id", str("room_id"))
	case "mm_handoffs":
		r.Set("from_session", str("session"))
		r.Set("from_person", str("owner"))
		r.Set("body", str("summary"))
		itemSetData(r, "branch", str("branch"))
	}
	for _, k := range []string{"expires_at", "updated_at"} {
		if v, ok := f[k]; ok {
			r.Set(strings.TrimSuffix(k, "_at"), v)
			if k == "expires_at" {
				r.Set("expires_at", v)
			}
		}
	}
	if err := app.Save(r); err != nil {
		return nil, err
	}
	for _, k := range []string{"created", "created_at"} {
		if v, ok := f[k]; ok {
			at := v
			if t, ok := v.(time.Time); ok {
				at = omniDate(t)
			}
			if _, err := app.DB().NewQuery("UPDATE items SET created = {:at} WHERE id = {:id}").Bind(dbx.Params{"at": at, "id": r.Id}).Execute(); err != nil {
				return nil, err
			}
		}
	}
	if person := r.GetString("to_person"); person != "" && kind != itemHandoff && table != "mm_chat_messages" {
		if err := receiptEnsure(app, r.Id, person, r.GetString("to_session")); err != nil {
			return nil, err
		}
		if acked := str("acked_at"); acked != "" || f["acked_at"] != nil && f["acked_at"] != "" {
			if err := receiptRead(app, r.Id, person, "", time.Now()); err != nil {
				return nil, err
			}
		}
	}
	return itemFind(app, r.Id)
}

func jsonText(v any) string {
	if v == nil {
		return ""
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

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

// SetLegacyFieldForTest writes one field of an item by the name of the table
// it replaced (expires_at, reply_via).
func SetLegacyFieldForTest(app core.App, id, field string, value any) error {
	r, err := itemFind(app, id)
	if err != nil {
		return err
	}
	switch field {
	case "expires_at":
		r.Set("expires_at", value)
	default:
		itemSetData(r, field, value)
	}
	return app.SaveNoValidate(r)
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
