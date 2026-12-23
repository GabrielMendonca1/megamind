package megamind

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The one routing function (docs/design/items.md §2.6). Every kind of item
// lands by the same rules, at send (the sender's delivery receipt), at read
// (which items a session owns), in the minute sweep (rehome, open a session)
// and for push hints:
//
//  1. to_session: that session; once it ended (omniDeadAgentSession), its heir
//     (omniSessionHeir); without an heir the item waits and the person's
//     desktop is asked to open a session in the project.
//  2. to_device: the device's live session for the item's project.
//  3. a person (to_person only, or a receipt of a channel mention): the live
//     lease holder; else the thread's origin session; else the person's live
//     sessions in the item's project, pinned first, latest input, last seen.
//  4. no address: the place itself (a channel, a Space, a board).

// itemOriginSQL is the session that opened the thread of row, when owner
// opened it (a reply in that thread goes back there).
func itemOriginSQL(row, owner string) string {
	return "COALESCE((SELECT COALESCE(NULLIF(json_extract(root.data, '$.private_session'), ''), root.from_session) FROM items root WHERE root.from_person = " + owner +
		" AND root.id = COALESCE(NULLIF(" + row + ".thread, ''), " + row + ".reply_to)), '')"
}

// itemScopeSQL keeps an item for a person in its project: an item of project
// X is only taken by the person's sessions in X; one without a project by
// their sessions without one. A personal (hidden) session takes only its
// owner's own items.
func itemScopeSQL(row, session, owner string) string {
	return "((CASE WHEN " + row + ".project IN ('', 'unscoped') THEN " + session + ".project IN ('', 'unscoped') ELSE " + session + ".project = " + row + ".project END)" +
		" AND (" + session + ".hidden = 0 OR " + row + ".from_person = " + owner + "))"
}

// itemWinnerSQL is the session of owner that takes row (an item for that
// person), or NULL: rule 3. rc is the person's receipt.
func itemWinnerSQL(row, owner string) string {
	live := " FROM mm_agents a WHERE a.owner = " + owner + " AND " + omniPersonLive +
		" AND a.session_id != " + row + ".from_session"
	// Stamped messages aren't runnable on a session without the v7 wire.
	live += " AND (NOT (" + omniStampedPartsSQL(row+".parts") + ") OR (a.agent_protocol = 'v7' AND a.harness IN ('pi','claude-code','codex')))"
	receipt := "SELECT rc.session FROM receipts rc WHERE rc.item = " + row + ".id AND rc.person = " + owner + " AND rc.session != ''"
	scope := itemScopeSQL(row, "a", owner)
	others := itemScopeSQL(row, "b", owner)
	eligible := row + ".created > {:person_hold_cutoff}"
	// A mention in the company channel without a project is a notice in the App.
	eligible += " AND NOT (" + row + ".place = {:person_channel} AND " + row + ".project IN ('', 'unscoped') AND " + row + ".to_person = '')"
	// A reply in a direct thread is not elected: it goes to its origin.
	eligible += " AND NOT (" + row + ".kind = 'message' AND " + row + ".place = '' AND (" + row + ".reply_to != '' OR " + row + ".thread != ''))"
	return "CASE WHEN " + eligible + " THEN COALESCE((" + receipt +
		" AND rc.lease_until > {:person_now} AND EXISTS (SELECT 1" + live + " AND a.session_id = rc.session)), " +
		"(SELECT a.session_id" + live + " AND a.session_id = " + itemOriginSQL(row, owner) + "), (SELECT a.session_id" + live + " AND " + scope + " AND " + omniPersonMayTake(owner, others) + ` ORDER BY
  a.inbox_pin DESC, CASE WHEN a.inbox_pin THEN a.inbox_pinned_at ELSE '' END DESC,
  CASE WHEN a.last_input_at <= {:person_future} THEN a.last_input_at ELSE '' END DESC, a.last_seen DESC, a.id ASC LIMIT 1), (` +
		receipt + " AND rc.lease_until = '' AND EXISTS (SELECT 1" + live + " AND " + scope + " AND a.session_id = rc.session AND " + omniPersonMayTake(owner, others) + "))) END"
}

// itemPersonSession is rule 3 for one item and person.
func itemPersonSession(app core.App, item *core.Record, owner string, now time.Time) (*core.Record, error) {
	p := dbx.Params{"id": item.Id, "person_owner": owner}
	omniPersonPresenceParams(app, p, now)
	var session string
	err := app.DB().NewQuery("SELECT COALESCE(" + itemWinnerSQL("m", "{:person_owner}") + ", '') FROM items m WHERE m.id = {:id}").Bind(p).Row(&session)
	if err != nil || session == "" {
		return nil, err
	}
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s} && owner = {:o}", dbx.Params{"s": session, "o": owner})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// itemRoute is where an item lands now: the session (nil when it waits) and
// whether it waits for a session (held). person names the recipient for an
// item without a person address (a channel mention); "" means its to_person.
func itemRoute(app core.App, item *core.Record, person string, now time.Time) (*core.Record, bool, error) {
	switch kind, value := itemAddress(item); kind {
	case "session":
		a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		if !omniDeadAgentSession(app, a, now) {
			return a, false, nil
		}
		heir, err := omniSessionHeir(app, a, now)
		return heir, heir == nil, err
	case "device":
		a := omniDeviceSession(app, value, item.GetString("project"), now, true, omniStampedParts(item))
		return a, a == nil, nil
	case "actor":
		if person == "" {
			person = value
		}
	}
	if person == "" {
		return nil, false, nil
	}
	a, err := itemPersonSession(app, item, person, now)
	return a, a == nil, err
}

// itemDelivery is the sender's receipt of where an item is: live, queued or
// held (with why it waits).
func itemDelivery(app core.App, item *core.Record, now time.Time) map[string]any {
	a, held, err := itemRoute(app, item, "", now)
	if err != nil {
		return map[string]any{"state": "held"}
	}
	kind, value := itemAddress(item)
	var delivery map[string]any
	if kind == "actor" {
		delivery = omniPersonDelivery(a, now)
		return omniWithHeldReason(app, delivery, value, item.GetString("project"))
	}
	if kind == "session" && held {
		// Waiting for an heir in that project.
		if dead, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value}); err == nil {
			delivery = omniDelivery(dead, now)
			if delivery["state"] != "held" {
				delivery = map[string]any{"state": "held"}
			}
			return omniWithHeldReason(app, delivery, dead.GetString("owner"), dead.GetString("project"))
		}
	}
	delivery = omniDelivery(a, now)
	if a != nil && a.GetBool("hidden") {
		delete(delivery, "session_id")
		delete(delivery, "session_label")
	}
	return delivery
}

// field comes from a fixed server-side column name, never from the wire.
func omniIntakeMemberFilter(field string) string {
	return "(" + field + " = '' OR " + field + " IN (SELECT id FROM users WHERE role IN ('user','admin','readonly')))"
}

// Device rows in a session's feed can specify only its project or no project.
// Compute the four possible winners from one snapshot before bounding the feed.
func omniDeviceIntakeBranch(s omniScope, agent *core.Record, now time.Time, intake bool) (string, error) {
	if intake && !omniEligibleInboxSession(agent, now) {
		return "1 = 0", nil
	}
	candidates, err := omniDeviceCandidates(s.app, s.device.Id, now)
	if err != nil {
		return "", err
	}
	var branches []string
	for _, stamped := range []bool{false, true} {
		if stamped && !intake {
			continue
		}
		predicate := omniStampedPartsSQL("parts")
		if !stamped {
			predicate = "NOT (" + predicate + ")"
		}
		for _, scope := range []struct{ project, filter string }{{"", "project = ''"}, {agent.GetString("project"), "project = {:project}"}} {
			winner := omniPickDeviceSession(candidates, scope.project, now, stamped, stamped)
			if winner != nil && winner.Id == agent.Id {
				branches = append(branches, "("+predicate+" AND "+scope.filter+")")
			}
		}
	}
	if len(branches) == 0 {
		return "1 = 0", nil
	}
	return "(" + strings.Join(branches, " OR ") + ")", nil
}

// itemPersonPick is the session of owner that would take an item of project
// sent by the owner themself (an operator's "to myself"); without a project,
// any of their sessions.
func itemPersonPick(app core.App, owner, project string, now time.Time) *core.Record {
	p := dbx.Params{"person_owner": owner, "project": project}
	omniPersonPresenceParams(app, p, now)
	scope := "1 = 1"
	if project != "" {
		scope = omniSameProjectSQL("a", "project")
	}
	var session string
	err := app.DB().NewQuery(`SELECT a.session_id FROM mm_agents a WHERE a.owner = {:person_owner} AND ` + omniPersonLive + ` AND a.hidden = 0
  AND ` + scope + ` AND ` + omniPersonMayTake("{:person_owner}", strings.NewReplacer("a.", "b.").Replace(scope)) + `
 ORDER BY a.inbox_pin DESC, CASE WHEN a.inbox_pin THEN a.inbox_pinned_at ELSE '' END DESC,
  CASE WHEN a.last_input_at <= {:person_future} THEN a.last_input_at ELSE '' END DESC, a.last_seen DESC, a.id ASC LIMIT 1`).Bind(p).Row(&session)
	if err != nil {
		return nil
	}
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
	if err != nil {
		return nil
	}
	return a
}
