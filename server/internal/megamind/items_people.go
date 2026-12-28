package megamind

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Person presence: which of a person's sessions are live and may take an item
// addressed to the person (rule 3 of the routing function, items_route.go).

// Person presence is independent of project, protocol and directory visibility.
const omniPersonLive = `a.closed = 0 AND a.last_seen >= {:person_since}
 AND a.harness NOT IN ('desktop','mcp') AND NOT (a.harness = 'pi' AND a.note = {:person_desktop_note}) AND a.directory_spawn_target NOT LIKE 'team:%'`

func omniPersonPresenceParams(app core.App, p dbx.Params, now time.Time) {
	p["person_now"] = omniDate(now)
	p["person_hold_cutoff"] = omniDate(now.Add(-omniPersonMaxHold))
	p["person_active"] = omniDate(now.Add(-omniActiveWindow))
	p["person_since"] = omniDate(now.Add(-omniIdleWindow))
	p["person_desktop_note"] = omniChatDesktopNote
	p["person_future"] = omniDate(now.Add(5 * time.Minute))
	p["person_channel"] = Tenant(app)
}

// Only real user input counts: a pin does not make a session that never had
// input win a person's item. Among sessions that may take the item, an
// explicit pin ("receive here") still ranks first.
const omniPersonHasInput = `(a.last_input_at != '' AND a.last_input_at <= {:person_future})`

// omniPersonFirst is the order of preference among sessions (a) that may take
// an item: pinned, then the latest human input, then the last seen.
const omniPersonFirst = `a.inbox_pin DESC, CASE WHEN a.inbox_pin THEN a.inbox_pinned_at ELSE '' END DESC,
  CASE WHEN a.last_input_at <= {:person_future} THEN a.last_input_at ELSE '' END DESC, a.last_seen DESC, a.id ASC LIMIT 1`

// omniPersonMayTake: a session with input always qualifies; a session without
// input yet qualifies only while none of the owner's other live sessions (in
// scope) has input, and only while it is active.
func omniPersonMayTake(owner, scope string) string {
	other := strings.ReplaceAll(omniPersonLive+" AND "+omniPersonHasInput, "a.", "b.") + " AND " + scope
	return "(" + omniPersonHasInput + " OR (a.last_seen >= {:person_active} AND NOT EXISTS (SELECT 1 FROM mm_agents b WHERE b.owner = " + owner + " AND " + other + ")))"
}

// Load the winning session directly, with the same ordering as itemWinnerSQL.
func omniFirstPersonSession(app core.App, owner string, now time.Time, filter string, p dbx.Params) (*core.Record, error) {
	p["owner"] = owner
	omniPersonPresenceParams(app, p, now)
	var a core.Record
	err := app.RecordQuery("mm_agents").Where(dbx.NewExp(
		"id = (SELECT a.id FROM mm_agents a WHERE a.owner = {:owner} AND "+omniPersonLive+" AND "+filter+" ORDER BY "+omniPersonFirst+")", p)).One(&a)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func omniOwnerKnowsProjectSQL(row, owner string) string {
	return "EXISTS (SELECT 1 FROM mm_agents k WHERE k.owner = " + owner + " AND (k.project = " + row + ".project OR (json_valid(k.desktop_projects) AND EXISTS (SELECT 1 FROM json_each(k.desktop_projects) j WHERE j.value = " + row + ".project))))"
}

func omniPersonOnline(app core.App, owner string, now time.Time) (bool, error) {
	p := dbx.Params{"person_owner": owner}
	omniPersonPresenceParams(app, p, now)
	var online bool
	err := app.DB().NewQuery("SELECT EXISTS (SELECT 1 FROM mm_agents a WHERE a.owner = {:person_owner} AND " + omniPersonLive + ")").Bind(p).Row(&online)
	return online, err
}

// omniSavePersonPresence saves a hello. A hello that ends an offline interval
// gets first refusal of the person's backlog: the unread items for the person
// are bound to it, unoffered (a later session can still take one this session
// never read; once offered, only it can).
func omniSavePersonPresence(app core.App, agent *core.Record, now time.Time) error {
	if omniChatIsDesktop(agent) || agent.GetString("harness") == "mcp" {
		return app.Save(agent)
	}
	online, err := omniPersonOnline(app, agent.GetString("owner"), now)
	if err != nil {
		return err
	}
	if err := app.Save(agent); err != nil || online {
		return err
	}
	_, err = app.DB().NewQuery(`UPDATE receipts SET session = {:session} WHERE person = {:owner} AND read_at = '' AND lease_until = ''
 AND item IN (SELECT m.id FROM items m WHERE m.to_session = '' AND m.to_device = '' AND m.to_person = {:owner} AND (m.place = '' OR m.place != {:channel})
  AND (m.kind = 'message' OR (m.kind = 'ask' AND m.state IN ('open','accepted'))) AND NOT (m.kind = 'message' AND m.place = '' AND (m.reply_to != '' OR m.thread != '')))`).
		Bind(dbx.Params{"session": agent.GetString("session_id"), "owner": agent.GetString("owner"), "channel": Tenant(app)}).Execute()
	return err
}

func omniPersonDelivery(agent *core.Record, now time.Time) map[string]any {
	if agent == nil || agent.GetBool("closed") || agent.GetDateTime("last_seen").Time().Before(now.Add(-omniIdleWindow)) {
		return map[string]any{"state": "held"}
	}
	state := "queued"
	if agent.GetBool("idle") {
		state = "live"
	}
	delivery := map[string]any{"state": state}
	if !agent.GetBool("hidden") {
		delivery["session_id"], delivery["session_label"] = agent.GetString("session_id"), agent.GetString("label")
	}
	return delivery
}

func omniVisibleRequestSession(app core.App, session, viewer string) string {
	if session == "" {
		return ""
	}
	r, err := sessionFind(app, session)
	if err != nil && !errors.Is(err, sql.ErrNoRows) || err == nil && r.GetBool("hidden") && r.GetString("owner") != viewer {
		return ""
	}
	return session
}

const (
	omniPersonItemCap = 100
	omniPersonByteCap = 64 << 20
)

var omniCommsFeatures = []string{"held_delivery", "desktop_ack_notifies", "session_attachments", "filename_runes", "channel_kind", "inbox_presence", "operator_grants", "device_commands", "operator_attachments", "agent_client"}

func omniArgInputAt(v any) bool {
	text, ok := v.(string)
	if !ok || len(text) > 40 {
		return false
	}
	_, err := time.Parse(time.RFC3339, text)
	return err == nil
}

func inputAtOrNow(at, now time.Time) time.Time {
	if at.After(now) {
		return now
	}
	return at
}

// omniGuardHeader marks a request from a non-Pi v7 runtime; see omniScope.guard.
const omniGuardHeader = "Megamind-Runtime-Guard"

// omniAgentHarness reports the harnesses that can hold a v7 declaration. Only
// omniGuardedRuntime decides whether a hello may make that declaration.
func omniAgentHarness(harness string) bool {
	return slices.Contains([]string{"pi", "claude-code", "codex", "gemini", "antigravity"}, harness)
}

// A Pi declares v7 itself (Agent runtime). Other v7 harnesses reach the hub
// through a proxy that must attest the local guard with omniGuardHeader; an
// OAuth client never qualifies.
func omniGuardedRuntime(s omniScope, harness string) bool {
	if harness == "pi" {
		return true
	}
	return omniAgentHarness(harness) && s.guard && (s.device == nil || s.device.GetString("source") != "oauth")
}

func omniEligibleInboxSession(a *core.Record, now time.Time) bool {
	return a.GetString("agent_protocol") == "v7" && !a.GetBool("hidden") && omniAgentHarness(a.GetString("harness")) && omniSessionStatus(a, now) != "closed"
}

// omniUnscopedProject reports an item project that means "no project".
func omniUnscopedProject(project string) bool {
	return project == "" || project == "unscoped"
}

func omniDelivery(agent *core.Record, now time.Time) map[string]any {
	if agent == nil || omniSessionStatus(agent, now) == "closed" {
		return map[string]any{"state": "held"}
	}
	state := "queued"
	if agent.GetBool("idle") || omniChatIsDesktop(agent) {
		state = "live"
	}
	return map[string]any{"state": state, "session_id": agent.GetString("session_id"), "session_label": agent.GetString("label")}
}
