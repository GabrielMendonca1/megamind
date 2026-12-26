package megamind

import (
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Addressing rules (one destination, resolved when sent):
//
//   - A session address reaches exactly that session. When it is an agent
//     session that ended more than omniEndedRerouteAfter ago, the item goes to
//     its heir: a live session of the same person, in the same project and of
//     the same kind (personal or not). Without an heir the item keeps its
//     address and the person's desktop opens one in that project; when it says
//     hello the item moves to it. Never to another project or person.
//   - The desktop and OAuth client presences (a personal agent) keep their own
//     address: the client awaits its answers there.
//   - Items for a person stay in one project (omniPersonProjectScope).

// omniUpdateRehomeWindow bounds which unread answers of an ended asking
// session move to its heir: older ones stay in get_status (no flood of old
// answers when a session opens).
const omniUpdateRehomeWindow = 7 * 24 * time.Hour

// omniEndedRerouteAfter is how long an ended session keeps its items held for
// a resume before they go to its heir.
const omniEndedRerouteAfter = time.Hour

// omniOAuthSessionTTL bounds unread items for an OAuth client presence (the
// personal agent): what it does not read in a day expires instead of piling up.
const omniOAuthSessionTTL = 24 * time.Hour

// omniHomeProject is the explicit project_id of an item for the person's home
// in the company: work that belongs to a machine, not to a project.
const omniHomeProject = "home"

func omniOAuthPresence(app core.App, a *core.Record) bool {
	device, err := app.FindRecordById("mm_devices", a.GetString("device"))
	return err == nil && device.GetString("source") == "oauth"
}

// omniDeadAgentSession reports an agent session that ended (closed or no
// longer seen) at least omniEndedRerouteAfter ago. Desktop and OAuth client
// presences never count: they keep their address.
func omniDeadAgentSession(app core.App, a *core.Record, now time.Time) bool {
	if omniPersonalSessionRow(a) {
		// A personal session identity keeps the replies to what it sent until
		// it says bye; then the ended session rule applies. A week of
		// silence (a crash without bye) also ends it.
		age := now.Sub(a.GetDateTime("last_seen").Time())
		return a.GetBool("closed") && age >= omniEndedRerouteAfter || age >= 7*24*time.Hour
	}
	if a != nil && a.GetString("harness") == "mcp" {
		// The implicit v8 session and the device's personal MCP identity
		// never receive items: an address to one is no session at all.
		return true
	}
	if a == nil || omniChatIsDesktop(a) || omniSessionStatus(a, now) != "closed" ||
		now.Sub(a.GetDateTime("last_seen").Time()) < omniEndedRerouteAfter {
		return false
	}
	return !omniOAuthPresence(app, a)
}

// omniSameProjectSQL matches a session (alias a) to a project, where "" and
// "unscoped" are the same: no project, the person's home.
func omniSameProjectSQL(alias, param string) string {
	return "(CASE WHEN {:" + param + "} IN ('', 'unscoped') THEN " + alias + ".project IN ('', 'unscoped') ELSE " + alias + ".project = {:" + param + "} END)"
}

// omniSessionHeir is the live session that inherits the items of a dead
// session: same owner, same project, same kind (personal or not); pinned
// first, then the latest human input, then the most recently seen.
func omniSessionHeir(app core.App, dead *core.Record, now time.Time) (*core.Record, error) {
	if isTeamSession(dead) {
		return nil, nil // its next session reads the thread
	}
	p := dbx.Params{"owner": dead.GetString("owner"), "dead": dead.GetString("session_id"), "project": dead.GetString("project"), "hidden": dead.GetBool("hidden")}
	omniPersonPresenceParams(app, p, now)
	var session string
	err := app.DB().NewQuery(`SELECT a.session_id FROM mm_agents a WHERE a.owner = {:owner} AND ` + omniPersonLive + `
  AND a.harness IN ('pi','claude-code','codex') AND a.session_id != {:dead} AND a.hidden = {:hidden} AND ` + omniSameProjectSQL("a", "project") + `
  AND NOT EXISTS (SELECT 1 FROM mm_devices d WHERE d.id = a.device AND d.source = 'oauth')
 ORDER BY a.inbox_pin DESC, CASE WHEN a.inbox_pin THEN a.inbox_pinned_at ELSE '' END DESC,
  CASE WHEN a.last_input_at <= {:person_future} THEN a.last_input_at ELSE '' END DESC, a.last_seen DESC, a.id ASC LIMIT 1`).Bind(p).Row(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
}

// omniSessionDestination applies the dead-session rule to a session address.
// It returns the session to store, and dead=true when the addressed session
// has ended with no heir yet (the item keeps the address and waits).
func omniSessionDestination(app core.App, session string, now time.Time) (string, bool, error) {
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
	if errors.Is(err, sql.ErrNoRows) {
		return session, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !omniDeadAgentSession(app, a, now) {
		return session, false, nil
	}
	heir, err := omniSessionHeir(app, a, now)
	if err != nil {
		return "", false, err
	}
	if heir == nil {
		return session, true, nil
	}
	return heir.GetString("session_id"), false, nil
}

// omniPersonProjectCandidates lists the projects an item for a person can
// name: those of the person's live sessions and of the folders their desktops
// map, plus the explicit home.
func omniPersonProjectCandidates(app core.App, owner string, now time.Time) []string {
	set := map[string]bool{}
	for _, a := range omniRecentSessions(app, owner, now) {
		if a.GetBool("hidden") {
			continue
		}
		if omniChatIsDesktop(a) {
			for _, project := range omniStringList(a, "desktop_projects") {
				set[project] = true
			}
			continue
		}
		if project := a.GetString("project"); !omniUnscopedProject(project) {
			set[project] = true
		}
	}
	out := make([]string, 0, len(set)+1)
	for project := range set {
		out = append(out, project)
	}
	sort.Strings(out)
	return append(out, omniHomeProject)
}

// omniProjectRequired is the failure of an item for a person without a
// project: the sender names one of candidates (or "home").
func omniProjectRequired(app core.App, owner string, now time.Time) *omniFailure {
	f := omniFailHint("invalid_request", `A message or task for a person needs a project: pass project (one of candidates), or project "home" for work on the person's machine outside any project.`)
	f.Message = "project_required"
	f.Field, f.Expected = "project", "a project of the recipient, or home"
	f.Candidates = omniPersonProjectCandidates(app, owner, now)
	f.Detail = map[string]any{"error": "project_required", "candidates": f.Candidates}
	return f
}

// omniItemProject resolves the project of an item for a person: the explicit
// project_id (home means none), else the sender's. explicitHome reports
// project_id "home".
func omniItemProject(explicit, sender string) (project string, explicitHome bool) {
	switch {
	case explicit == omniHomeProject:
		return "", true
	case explicit != "":
		return explicit, false
	}
	if omniUnscopedProject(sender) {
		return "", false
	}
	return sender, false
}

func omniSpawnTitleText(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return "Megamind"
	}
	title = "Megamind: " + title
	if runes := []rune(title); len(runes) > 120 {
		title = string(runes[:120])
	}
	return title
}

// omniDesktopMapsProject reports whether a desktop presence can open a
// session in project: home always; a project when the desktop maps it (a
// desktop that reports no mapped projects is not asked for one).
func omniDesktopMapsProject(agent *core.Record, target string) bool {
	if target == "home" {
		return true
	}
	return slices.Contains(omniStringList(agent, "desktop_projects"), strings.TrimPrefix(target, "project:"))
}

// omniDesktopNoticeRunes bounds what the person's app shows of an item an
// agent session already has: the text itself stays with the agent.
const omniDesktopNoticeRunes = 140

// omniDesktopNotice turns an item for the person's app into a short notice
// with a shortcut to the session that has it ("handling_session_id").
func omniDesktopNotice(app core.App, item map[string]any, session string) {
	if session == "" {
		return
	}
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
	if err != nil || omniChatIsDesktop(a) {
		return
	}
	who, _ := item["from_owner_name"].(string)
	if from, ok := item["from"].(map[string]any); ok && who == "" {
		who, _ = from["handle"].(string)
	}
	if who == "" {
		who = "Alguém"
	}
	about, _ := item["title"].(string)
	if about == "" {
		about, _ = item["body"].(string)
	}
	about = strings.Join(strings.Fields(about), " ")
	if runes := []rune(about); len(runes) > 60 {
		about = string(runes[:60]) + "…"
	}
	label := a.GetString("label")
	if label == "" || a.GetBool("hidden") {
		label = "uma sessão sua"
	}
	item["notice"] = who + " sobre \"" + about + "\": " + label + " está cuidando."
	item["handling_session_id"] = session
	if a.GetBool("hidden") {
		delete(item, "handling_session_id")
	}
	if body, ok := item["body"].(string); ok {
		if runes := []rune(body); len(runes) > omniDesktopNoticeRunes {
			item["body"] = string(runes[:omniDesktopNoticeRunes]) + "…"
			item["body_truncated"] = true
		}
	}
}

// omniHeldReason says once, in the sender's receipt, why an item for owner in
// project waits: "opening" (their desktop is opening a session there),
// "not_mapped" (their app is online but does not map the project) or
// "no_device" (no app of theirs that can open sessions is online).
func omniHeldReason(app core.App, owner, project string, now time.Time) string {
	target := "home"
	if !omniUnscopedProject(project) {
		target = "project:" + project
	}
	online := false
	for _, a := range omniRecentSessions(app, owner, now) {
		if !directoryDesktopPresence(a, now) || !directoryAdvertises(a) {
			continue
		}
		online = true
		if omniDesktopMapsProject(a, target) {
			return "opening"
		}
	}
	if online {
		return "not_mapped"
	}
	return "no_device"
}

// omniWithHeldReason adds the reason to a held delivery (strict addressing).
func omniWithHeldReason(app core.App, delivery map[string]any, owner, project string) map[string]any {
	if delivery["state"] == "held" && owner != "" {
		delivery["reason"] = omniHeldReason(app, owner, project, time.Now())
	}
	return delivery
}
