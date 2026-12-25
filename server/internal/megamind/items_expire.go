package megamind

import (
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The minute sweep and the five-minute expiry of items: one place for every
// kind (asks expire, ended sessions' items move to their heir, what nobody
// can receive is closed, old items are deleted with their files).

// omniChatExpireBatch is a variable only so a test can prove the sweep drains
// more than one page.
var omniChatExpireBatch = 200

// omniRehome moves the unread items of ended sessions to their heirs, and
// asks the person's desktop to open a session in the project when there is
// none. owner limits it to one person ("" = everyone, for the sweep). An
// answer to an ask is an item like the others; it moves only within
// omniUpdateRehomeWindow so a new session is not flooded with old answers,
// and an asker that pulls (an mcp presence) keeps its answers.
func omniRehome(app core.App, owner string, now time.Time) {
	p := dbx.Params{"now": omniDate(now), "cutoff": omniDate(now.Add(-omniEndedRerouteAfter)), "owner": owner, "recent": omniDate(now.Add(-omniUpdateRehomeWindow))}
	ownerFilter := ""
	if owner != "" {
		ownerFilter = " AND d.owner = {:owner}"
	}
	var rows []struct {
		ID      string `db:"id"`
		Session string `db:"session"`
		Title   string `db:"title"`
		Board   bool   `db:"board"`
	}
	err := app.DB().NewQuery(`SELECT m.id AS id, m.to_session AS session, m.title AS title,
 EXISTS (SELECT 1 FROM items post WHERE post.id = m.reply_to AND post.place = 'board') AS board FROM items m JOIN mm_agents d ON d.session_id = m.to_session
 WHERE m.kind IN ('message','ask') AND m.place = '' AND ` + itemUnreadSQL("m") + ` AND m.expires_at > {:now} AND json_extract(m.data, '$.steer_mode') IS NULL AND json_extract(m.data, '$.board') IS NULL
  AND (m.kind != 'ask' OR m.state IN ('open','accepted')) AND d.harness != 'desktop'
  AND (CASE WHEN json_extract(m.data, '$.update') IS NOT NULL THEN m.created > {:recent} AND d.last_seen < {:cutoff} AND d.harness != 'mcp'
   ELSE d.last_seen < {:cutoff} OR d.harness = 'mcp' END)` + ownerFilter + ` LIMIT 500`).Bind(p).All(&rows)
	if err != nil {
		app.Logger().Warn("megamind rehome failed", "error", err)
		return
	}
	heirs := map[string]string{}
	opened := map[string]bool{}
	for _, r := range rows {
		heir, seen := heirs[r.Session]
		if !seen {
			value, dead, err := omniSessionDestination(app, r.Session, now)
			if err != nil {
				app.Logger().Warn("megamind rehome failed", "session", r.Session, "error", err)
				continue
			}
			if dead {
				value = ""
			}
			heirs[r.Session], heir = value, value
		}
		if heir == r.Session {
			continue // not dead (resumed, or a client presence)
		}
		if heir != "" {
			if _, err := app.DB().NewQuery("UPDATE items SET to_session = {:heir} WHERE id = {:id} AND to_session = {:dead}").
				Bind(dbx.Params{"heir": heir, "id": r.ID, "dead": r.Session}).Execute(); err != nil {
				app.Logger().Warn("megamind rehome failed", "item", r.ID, "error", err)
			}
			_, _ = app.DB().NewQuery("UPDATE receipts SET session = {:heir}, lease_until = '' WHERE item = {:id} AND read_at = ''").
				Bind(dbx.Params{"heir": heir, "id": r.ID}).Execute()
			if moved, err := itemFind(app, r.ID); err == nil {
				eventAppend(app, itemEvent{Item: moved.Id, Audience: []string{"d:" + omniOwnerDevice(app, heir)}, Hint: "message"})
			}
			continue
		}
		if r.Board || opened[r.Session] {
			continue // what is on the board opens no session: it is read there
		}
		opened[r.Session] = true
		dead, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": r.Session})
		if err != nil || dead.GetBool("hidden") {
			// A personal session is never reopened by the hub.
			continue
		}
		title := r.Title
		if err := app.RunInTransaction(func(tx core.App) error {
			_, _, err := directoryQueueInboxOpenFor(tx, dead.GetString("owner"), dead.GetString("project"), omniSpawnTitleText(title), r.ID, now)
			return err
		}); err != nil {
			app.Logger().Warn("megamind rehome open failed", "item", r.ID, "error", err)
		}
	}
}

func omniOwnerDevice(app core.App, session string) string {
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
	if err != nil {
		return ""
	}
	return a.GetString("device")
}

// omniCloseUndeliverable closes what nobody can receive any more: unread
// direct messages past their expiry (a person's are held omniPersonMaxHold),
// and items whose recipient left the company. The sender sees
// handled_by_session "undeliverable".
func omniCloseUndeliverable(app core.App, now time.Time) {
	p := dbx.Params{"now": omniDate(now), "hold": omniDate(now.Add(-omniPersonMaxHold)), "ttl": "+" + strconv.Itoa(int(omniOAuthSessionTTL.Seconds())) + " seconds"}
	// Items for an OAuth client presence (a personal agent) live a day.
	if _, err := app.DB().NewQuery(`UPDATE items SET expires_at = strftime('%Y-%m-%d %H:%M:%fZ', created, {:ttl})
 WHERE kind = 'message' AND place = '' AND to_session != '' AND expires_at > strftime('%Y-%m-%d %H:%M:%fZ', created, {:ttl}) AND ` + itemUnreadSQL("items") + `
  AND to_session IN (SELECT a.session_id FROM mm_agents a JOIN mm_devices d ON d.id = a.device WHERE d.source = 'oauth')`).Bind(p).Execute(); err != nil {
		app.Logger().Warn("megamind oauth expiry failed", "error", err)
	}
	if _, err := app.DB().NewQuery(`UPDATE receipts SET read_at = {:now}, session = CASE WHEN session = '' OR lease_until = '' THEN 'undeliverable' ELSE session END
 WHERE read_at = '' AND item IN (SELECT m.id FROM items m WHERE m.kind = 'message' AND m.place = '' AND json_extract(m.data, '$.update') IS NULL AND (
  (NOT ` + itemPersonAddressed("m") + ` AND m.expires_at <= {:now}) OR (` + itemPersonAddressed("m") + ` AND m.created <= {:hold})
  OR NOT EXISTS (SELECT 1 FROM users u WHERE u.id = m.to_person)))`).Bind(p).Execute(); err != nil {
		app.Logger().Warn("megamind undeliverable sweep failed", "error", err)
	}
}

func omniDeliveryRulesBind(app core.App) {
	every(app, "omni-delivery-rehome", "* * * * *", func() {
		now := time.Now()
		omniRehome(app, "", now)
		omniCloseUndeliverable(app, now)
		sessionTaskSweep(app, now)
	})
}

// omniExpireRequests expires open asks past their deadline; a person's ask
// waits up to omniPersonMaxHold for a session, then expires too.
func omniExpireRequests(app core.App, now time.Time) {
	var ids []string
	// A board task expires only while nobody has it; its taker's silence opens
	// it again (boardSweep).
	err := app.DB().NewQuery(`SELECT id FROM items WHERE kind = 'ask' AND state IN ('open','accepted','in_progress') AND NOT (place = 'board' AND state != 'open') AND (
  (expires_at <= {:now} AND NOT (` + itemPersonAddressed("items") + ` AND state IN ('open','accepted') AND ` + itemUnreadSQL("items") + `))
  OR (created <= {:cutoff} AND ` + itemPersonAddressed("items") + ` AND state IN ('open','accepted') AND ` + itemUnreadSQL("items") + `))
 ORDER BY expires_at LIMIT 200`).Bind(dbx.Params{"now": omniDate(now), "cutoff": omniDate(now.Add(-omniPersonMaxHold))}).Column(&ids)
	if err != nil {
		app.Logger().Warn("omni expiry lookup failed", "collection", omniItems, "error", err)
		return
	}
	for _, id := range ids {
		// Recheck under the same write transaction boundary as a reply.
		if err := app.RunInTransaction(func(tx core.App) error {
			r, err := itemFindKind(tx, id, itemAsk)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			pending := omniPendingPersonRequest(r) && !itemRead(tx, r)
			aged := pending && omniPersonHoldElapsed(r, now)
			if boardTaken(r) && r.GetString("place") == boardPlace {
				return nil
			}
			if !aged && (pending || itemTerminal(r.GetString("state")) || r.GetDateTime("expires_at").Time().After(now)) {
				return nil
			}
			if ok, _ := itemMayTransition(itemAsk, r.GetString("state"), stateExpired, roleSweep, ""); !ok {
				return nil
			}
			r.Set("state", stateExpired)
			itemSetData(r, "ended_by", nil)
			if aged {
				r.Set("expires_at", now)
			}
			if r.GetString("place") == boardPlace {
				boardExpire(r)
				defer boardChanged(tx, r)
			}
			if f := itemAnsweredWith(tx, r, omniRequestHandler{keepPending: true}, nil); f != nil {
				return f
			}
			return nil
		}); err != nil {
			app.Logger().Warn("omni request expiry failed", "id", id, "error", err)
		}
	}
}

// omniExpire closes the deadlines of asks, closes stale presences and deletes
// what is past its life, the files with their item.
func omniExpire(app core.App) {
	now := time.Now()
	omniExpireRequests(app, now)
	// Close stale presence without deleting session identities or history. The
	// cutoff is part of the update so a concurrent heartbeat is not closed.
	const sessionTTL = 24 * time.Hour
	if _, err := app.DB().NewQuery("UPDATE mm_agents SET closed = TRUE, status_since = {:now}, work = NULL WHERE closed = FALSE AND last_seen <= {:cutoff}").
		Bind(dbx.Params{"now": omniDate(now), "cutoff": omniDate(now.Add(-sessionTTL))}).Execute(); err != nil {
		app.Logger().Warn("omni session expiry failed", "error", err)
	}
	p := dbx.Params{"now": omniDate(now), "cutoff": omniDate(now.Add(-omniPersonMaxHold)), "stale": omniDate(now.Add(-30 * 24 * time.Hour)), "channel": Tenant(app)}
	// A person's unread post gives up at the hold cutoff; the post itself keeps its TTL.
	if _, err := app.DB().NewQuery(`DELETE FROM receipts WHERE read_at = '' AND item IN (SELECT id FROM items WHERE kind = 'message' AND place != '' AND place != {:channel} AND created <= {:cutoff})`).Bind(p).Execute(); err != nil {
		app.Logger().Warn("omni expiry delete failed", "collection", "receipts", "error", err)
	}
	// What is over: messages past their expiry (a person's unread one is
	// kept until the hold cutoff, a post while someone has it unread),
	// handoffs after 30 days.
	over := `((kind = 'message' AND ((expires_at <= {:now} AND NOT (` + itemPersonAddressed("items") + ` AND EXISTS (SELECT 1 FROM receipts rc WHERE rc.item = items.id AND rc.read_at = '')))
   OR (created <= {:cutoff} AND place = '' AND ` + itemPersonAddressed("items") + `)))
  OR (kind = 'handoff' AND created <= {:stale}))`
	for {
		var withFiles []*core.Record
		if err := app.RecordQuery(omniItems).Where(dbx.NewExp("json_array_length(attachments) > 0 AND "+over, p)).OrderBy("expires_at").Limit(int64(omniChatExpireBatch)).All(&withFiles); err != nil || len(withFiles) == 0 {
			break
		}
		deleted := 0
		for _, r := range withFiles {
			if err := app.Delete(r); err != nil {
				app.Logger().Warn("omni attachment expiry failed", "id", r.Id, "error", err)
				continue
			}
			deleted++
		}
		if deleted == 0 || len(withFiles) < omniChatExpireBatch {
			break
		}
	}
	if _, err := app.DB().NewQuery(`DELETE FROM items WHERE ` + over + ` AND (attachments IS NULL OR attachments = '' OR attachments = '[]')`).Bind(p).Execute(); err != nil {
		app.Logger().Warn("omni expiry delete failed", "collection", omniItems, "error", err)
	}
	// An ask keeps its history and state; its files go with its deadline. Those
	// of the board, of a post or of its thread, stay while the task does, or
	// while the thread moves.
	var asks []*core.Record
	if err := app.RecordQuery(omniItems).Where(dbx.NewExp(`kind IN ('ask','note') AND json_array_length(attachments) > 0 AND CASE WHEN place = 'board' THEN NOT EXISTS (
   SELECT 1 FROM items post WHERE post.id = COALESCE(NULLIF(items.thread, ''), items.id) AND (post.state IN ('open','accepted','in_progress') OR post.updated > {:cutoff}))
  ELSE kind = 'ask' AND ((expires_at <= {:now} AND state NOT IN ('open','accepted')) OR created <= {:cutoff}) END`, p)).Limit(int64(omniChatExpireBatch)).All(&asks); err == nil {
		for _, r := range asks {
			r.Set("attachments", nil)
			r.Set("attachments_meta", nil)
			if err := app.Save(r); err != nil {
				app.Logger().Warn("omni attachment expiry failed", "id", r.Id, "error", err)
			}
		}
	}
	if _, err := app.DB().NewQuery(`DELETE FROM receipts WHERE NOT EXISTS (SELECT 1 FROM items m WHERE m.id = receipts.item)`).Execute(); err != nil {
		app.Logger().Warn("omni expiry delete failed", "collection", "receipts", "error", err)
	}
}
