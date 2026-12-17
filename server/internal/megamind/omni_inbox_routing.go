package megamind

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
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

func omniLiveInboxCandidates(app core.App, owner string, now time.Time) ([]*core.Record, error) {
	return app.FindRecordsByFilter("mm_agents", `owner = {:o} && closed = false && last_seen >= {:since} && harness != 'mcp'`, "-last_seen,id", 0, 0,
		dbx.Params{"o": owner, "since": omniDate(now.Add(-omniIdleWindow))})
}

// omniV7GuardHeader marks a request from a non-Pi v7 runtime; see omniScope.guard.
const omniV7GuardHeader = "Megamind-Runtime-Guard"

// omniV7Harness reports the harnesses that can hold a v7 declaration. Only
// omniV7Runtime decides whether a hello may make that declaration.
func omniV7Harness(harness string) bool {
	return harness == "pi" || harness == "claude-code" || harness == "codex" || harness == "gemini" || harness == "antigravity"
}

// A Pi declares v7 itself (Agent runtime). Other v7 harnesses reach the hub
// through a proxy that must attest the local guard with omniV7GuardHeader; an
// OAuth client never qualifies.
func omniV7Runtime(s omniScope, harness string) bool {
	if harness == "pi" {
		return true
	}
	return omniV7Harness(harness) && s.guard && (s.device == nil || s.device.GetString("source") != "oauth")
}

func omniEligibleInboxSession(a *core.Record, now time.Time) bool {
	return a.GetString("agent_protocol") == "v7" && !a.GetBool("hidden") && omniV7Harness(a.GetString("harness")) && omniSessionStatus(a, now) != "closed"
}

func omniInboxSession(app core.App, owner, project string, now time.Time) *core.Record {
	a, _ := omniFindInboxSession(app, owner, project, now)
	return a
}

func omniFindInboxSession(app core.App, owner, project string, now time.Time) (*core.Record, error) {
	mode, err := omniRouting(app)
	if err != nil || mode == omniRoutingPaused {
		return nil, err
	}
	agents, err := omniLiveInboxCandidates(app, owner, now)
	if err != nil {
		return nil, err
	}
	if mode == omniRoutingV7 {
		return omniChooseInboxSession(agents, project, now, omniLoadInboxRoute(app, owner)), nil
	}
	return omniChooseLegacyInboxSession(agents, now), nil
}

func omniChooseLegacyInboxSession(agents []*core.Record, now time.Time) *core.Record {
	var best *core.Record
	var bestRank int
	var bestAt time.Time
	for _, a := range agents {
		if a.GetBool("hidden") || omniChatIsDesktop(a) || omniImplicit(a) || omniSessionStatus(a, now) == "closed" {
			continue
		}
		rank := 0
		at := a.GetDateTime("last_input_at").Time()
		if at.After(now.Add(5 * time.Minute)) {
			at = time.Time{}
		}
		if !at.IsZero() {
			rank = 1
		}
		if a.GetString("harness") == "pi" && a.GetBool("inbox_pin") {
			rank, at = 2, a.GetDateTime("inbox_pinned_at").Time()
		}
		if at.IsZero() {
			at = a.GetDateTime("last_seen").Time()
		}
		if best == nil || rank > bestRank || rank == bestRank && at.After(bestAt) {
			best, bestRank, bestAt = a, rank, at
		}
	}
	return best
}

// omniInboxRoute is what a person's items need to find their session: the
// person's home workspace, where items without a project are worked on.
type omniInboxRoute struct{ home, homeProject string }

// omniInboxHome reads MEGAMIND_INBOX_HOME, a JSON object of user id to the
// absolute cwd where that person's items without a project start an Agent.
func omniInboxHome(owner string) string {
	raw := os.Getenv("MEGAMIND_INBOX_HOME_" + strings.ToUpper(Tenant()))
	if raw == "" {
		raw = os.Getenv("MEGAMIND_INBOX_HOME")
	}
	homes := map[string]string{}
	if raw == "" || json.Unmarshal([]byte(raw), &homes) != nil {
		return ""
	}
	if home := homes[owner]; filepath.IsAbs(home) {
		return filepath.Clean(home)
	}
	return ""
}

func omniLoadInboxRoute(app core.App, owner string) omniInboxRoute {
	route := omniInboxRoute{home: omniInboxHome(owner)}
	if route.home == "" {
		return route
	}
	rows, err := app.FindRecordsByFilter("mm_agents", "owner = {:o} && cwd = {:c} && project != '' && project != 'unscoped'", "-last_seen", 1, 0, dbx.Params{"o": owner, "c": route.home})
	if err == nil && len(rows) == 1 {
		route.homeProject = rows[0].GetString("project")
	}
	return route
}

// omniUnscopedProject reports an item project that means "no project".
func omniUnscopedProject(project string) bool {
	return project == "" || project == "unscoped"
}

// inProject reports whether a session works in the project an item belongs
// to. Items without a project belong to the person's home workspace; without
// a configured home, to sessions that have no project either.
func (r omniInboxRoute) inProject(a *core.Record, project string) bool {
	cwd, own := a.GetString("cwd"), a.GetString("project")
	if directoryInboxOpenEnabled() && a.GetString("directory_spawn_target") != "" {
		if omniUnscopedProject(project) {
			return a.GetString("directory_spawn_target") == "home" && omniUnscopedProject(own)
		}
		return own == project
	}
	if !omniUnscopedProject(project) && project != r.homeProject {
		return own == project
	}
	if r.home == "" {
		return omniUnscopedProject(own)
	}
	return cwd == r.home || r.homeProject != "" && own == r.homeProject
}

// Keep the project-scoped election for channel wakes and other legacy
// presence consumers. Person items use omniPersonWinnerSQL instead.
func omniChooseInboxSession(agents []*core.Record, project string, now time.Time, route omniInboxRoute) *core.Record {
	var best *core.Record
	var bestAt time.Time
	var bestRank int
	for _, a := range agents {
		if a.GetBool("hidden") || omniChatIsDesktop(a) || omniImplicit(a) || omniSessionStatus(a, now) == "closed" || !route.inProject(a, project) {
			continue
		}
		rank := 0
		if omniEligibleInboxSession(a, now) {
			rank = 4
		}
		at := a.GetDateTime("last_input_at").Time()
		if at.After(now.Add(5 * time.Minute)) {
			at = time.Time{}
		}
		if !at.IsZero() {
			rank++
		}
		if a.GetBool("inbox_pin") {
			rank, at = rank|2, a.GetDateTime("inbox_pinned_at").Time()
		}
		if at.IsZero() {
			at = a.GetDateTime("last_seen").Time()
		}
		if best == nil || rank > bestRank || rank == bestRank && (at.After(bestAt) || at.Equal(bestAt) && a.Id < best.Id) {
			best, bestAt, bestRank = a, at, rank
		}
	}
	return best
}

// omniLegacyFallback is the old project-scoped fallback for channel wakes.
func omniLegacyFallback(app core.App, agent *core.Record, project string, now time.Time) bool {
	return !omniEligibleInboxSession(agent, now) && !omniChatIsDesktop(agent) && !agent.GetBool("hidden") && omniIsElected(app, agent, project)
}

// A project can only change the default winner if it belongs to a live
// candidate. Build the filter before the inbox limits are applied.
func omniInboxProjectFilter(app core.App, agent *core.Record, now time.Time, mode omniRoutingMode) (func(string, dbx.Params) string, error) {
	agents, err := omniLiveInboxCandidates(app, agent.GetString("owner"), now)
	if err != nil {
		return nil, err
	}
	if mode == omniRoutingLegacy {
		if winner := omniChooseLegacyInboxSession(agents, now); winner != nil && winner.Id == agent.Id {
			return func(string, dbx.Params) string { return "1 = 1" }, nil
		}
		return nil, nil
	}
	// Only projects of live candidates can have a winner; every other project
	// (and an unscoped item without a home session) has none and waits.
	route := omniLoadInboxRoute(app, agent.GetString("owner"))
	wins := func(project string) bool {
		winner := omniChooseInboxSession(agents, project, now, route)
		return winner != nil && winner.Id == agent.Id
	}
	won := []string{}
	if wins("") {
		won = append(won, "", "unscoped")
	}
	seen := map[string]bool{"": true, "unscoped": true}
	for _, candidate := range agents {
		project := candidate.GetString("project")
		if !seen[project] && wins(project) {
			won = append(won, project)
		}
		seen[project] = true
	}
	return func(field string, params dbx.Params) string {
		if len(won) == 0 {
			return "1 = 0"
		}
		parts := make([]string, 0, len(won))
		for i, project := range won {
			name := "electProject" + strconv.Itoa(i)
			params[name] = project
			parts = append(parts, field+" = {:"+name+"}")
		}
		return "(" + strings.Join(parts, " || ") + ")"
	}, nil
}

func omniInboxDestination(item map[string]any, kind, to, project string, elected bool) map[string]any {
	routed := "direct"
	if elected {
		routed = "elected"
	}
	// Raw requests and their status updates already expose the original
	// address. Routing metadata must not rewrite that legacy address.
	if _, ok := item["to"]; !ok {
		item["to"], item["to_kind"] = to, kind
	}
	item["project"], item["routed"] = project, routed
	return item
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

// Request/direct replies must not enter person election, even when an old
// record was stored with an actor address. Chat has its own thread routing.
func omniUnthreadedDirectSQL(row string) string {
	return "COALESCE(" + row + ".reply_to, '') = '' AND COALESCE(" + row + ".thread_id, '') = ''"
}

func omniThreadedDirect(r *core.Record) bool {
	return r.Collection().Name == "mm_messages" && (r.GetString("reply_to") != "" || r.GetString("thread_id") != "")
}

func omniAddressDelivery(app core.App, r *core.Record) map[string]any {
	now := time.Now()
	var a *core.Record
	switch value := r.GetString("to_value"); r.GetString("to_kind") {
	case "actor":
		a, _ = omniFindPersonSession(app, r, value, omniPersonRecordKind(r), r.Id, now)
		return omniWithHeldReason(app, omniPersonDelivery(a, now), value, r.GetString("project"))
	case "device":
		a = omniDeviceSession(app, value, r.GetString("project"), now, true, omniStampedParts(r))
	case "session":
		a, _ = app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value})
	}
	delivery := omniDelivery(a, now)
	if a != nil && r.GetString("to_kind") == "session" && omniDeadAgentSession(app, a, now) {
		// Waiting for an heir in that project.
		omniWithHeldReason(app, delivery, a.GetString("owner"), a.GetString("project"))
	}
	if a != nil && a.GetBool("hidden") {
		delete(delivery, "session_id")
		delete(delivery, "session_label")
	}
	return delivery
}

func omniAckInboxRecord(r, agent *core.Record, now time.Time) bool {

	changed := false
	if r.GetDateTime("acked_at").IsZero() {
		r.Set("acked_at", now)
		if r.GetDateTime("delivered_at").IsZero() {
			r.Set("delivered_at", now)
		}
		changed = true
	}
	if !omniChatIsDesktop(agent) {
		changed = omniRecordInboxHandling(r, agent.GetString("session_id"), now) || changed
	}
	return changed
}

// Preserve the first handling actor when a transition and an ack race.
func omniRecordInboxHandling(r *core.Record, session string, now time.Time) bool {
	changed := false
	if r.GetDateTime("handled_at").IsZero() {
		r.Set("handled_at", now)
		changed = true
	}
	field := omniInboxHandlerField(r)
	if r.GetString(field) == "" {
		r.Set(field, session)
		changed = true
	}
	return changed
}

func omniInboxHandlerField(r *core.Record) string {
	// Request transitions already use handled_by_session to attribute replies.
	if r.Collection().Name == "mm_requests" {
		return "inbox_handled_by_session"
	}
	return "handled_by_session"
}

func omniInboxHandling(item map[string]any, r *core.Record) map[string]any {
	for _, field := range []string{"notified_at", "handled_at"} {
		if at := r.GetDateTime(field).Time(); !at.IsZero() {
			item[field] = omniStamp(at)
		}
	}
	if by := r.GetString(omniInboxHandlerField(r)); by != "" {
		item["handled_by_session"] = by
	}
	return item
}

func omniCopyInboxMetadata(out, entry map[string]any) map[string]any {
	for _, field := range []string{"notified_at", "handled_at", "handled_by_session", "handled", "explicit", "chat_kind", "attachments", "expires_at", "body_placeholder", "from_self", "wake"} {
		if value, ok := entry[field]; ok && !(field == "handled_by_session" && value == "") {
			out[field] = value
		}
	}
	for _, field := range []string{"reply_ref", "message", "repo", "parts", "steer"} {
		if v, ok := entry[field]; ok {
			out[field] = v
		}
	}
	return out
}

// Desktop state is per session. The item's notified_at records only the first
// notification, while pending and handled listings consult the per-session row.
func omniDesktopStatePredicate(table string, handled bool) string {
	sub := fmt.Sprintf(`EXISTS (SELECT 1 FROM mm_inbox_notified n WHERE n.desktop_session = {:desktop} AND n.collection = '%s' AND n.item = %s.id AND n.notified_at != ''`, table, table)
	if handled {
		return sub + " AND n.cleared_at = '')"
	}
	return "NOT " + sub + ")"
}

func omniAckInboxItem(app core.App, r, agent *core.Record, now time.Time, receipt string) error {
	session := agent.GetString("session_id")
	direct := r.GetString("to_kind") == "session" && r.GetString("to_value") == session
	if r.Collection().Name == "mm_chat_wakes" {
		direct = r.GetString("recipient") == "" && r.GetBool("explicit") && r.GetString("session") == session
		if r.GetBool("digest") && !r.GetDateTime("acked_at").IsZero() {
			return nil
		}
	}
	if !omniChatIsDesktop(agent) && receipt != "intake" && !r.GetBool("digest") {
		// Neither a legacy receipt nor an ID-only ack may consume a pending intake.
		var exists int
		p := dbx.Params{"owner": agent.GetString("owner"), "id": r.Id}
		filter := `state != 'committed'`
		if r.GetString("to_kind") == "actor" || r.Collection().Name == "mm_chat_wakes" && r.GetString("recipient") != "" {
			// An expired v7 lease cannot prevent a newly offered legacy fallback
			// from committing. A live lease is still protected by the election.
			filter = `state = 'reserved' AND expires_at > {:now} AND EXISTS (
    SELECT 1 FROM mm_agents a WHERE a.session_id = mm_inbox_intake.session AND a.device = mm_inbox_intake.device AND ` + omniPersonLive + `)`
			p["now"] = omniDate(now)
			omniPersonPresenceParams(p, now)
		}
		if err := app.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM mm_inbox_intake WHERE recipient = {:owner} AND item = {:id} AND ` + filter + `)`).Bind(p).Row(&exists); err != nil {
			return err
		}
		if exists != 0 {
			return omniFail("conflict")
		}
	}
	if !omniChatIsDesktop(agent) || direct {
		if omniAckInboxRecord(r, agent, now) {
			return app.Save(r)
		}
		return nil
	}
	params := dbx.Params{"desktop": agent.GetString("session_id"), "table": r.Collection().Name, "id": r.Id, "now": omniDate(now)}
	if receipt == "legacy" && agent.GetBool("desktop_ack_notifies") && omniV7Env("inbox_eligible_only") {
		var offer struct {
			Version string `db:"pending_version"`
			Handled bool   `db:"handled_offered"`
		}
		err := app.DB().NewQuery(`SELECT pending_version, handled_offered FROM mm_inbox_notified
 WHERE desktop_session = {:desktop} AND collection = {:table} AND item = {:id}`).Bind(params).One(&offer)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if offer.Handled {
			receipt = "handled"
		} else {
			receipt = "pending"
			if r.GetBool("digest") && strings.HasPrefix(offer.Version, "p:") && offer.Version != "p:"+r.GetString("message") {
				_, err := app.DB().NewQuery(`DELETE FROM mm_inbox_notified WHERE desktop_session = {:desktop}
 AND collection = {:table} AND item = {:id} AND notified_at = ''`).Bind(params).Execute()
				return err
			}
		}
	}
	if !r.GetDateTime("handled_at").IsZero() && receipt != "pending" {
		condition := ""
		if receipt == "legacy" {
			condition = " AND handled_offered = 1"
		}
		if _, err := app.DB().NewQuery(`UPDATE mm_inbox_notified SET cleared_at = {:now} WHERE
   desktop_session = {:desktop} AND collection = {:table} AND item = {:id} AND cleared_at = ''` + condition).Bind(params).Execute(); err != nil {
			return err
		}
		if receipt == "handled" {
			return nil
		}
	}
	if _, err := app.DB().NewQuery(`INSERT INTO mm_inbox_notified (desktop_session, collection, item, notified_at)
  VALUES ({:desktop}, {:table}, {:id}, {:now}) ON CONFLICT (desktop_session, collection, item)
  DO UPDATE SET notified_at = excluded.notified_at WHERE mm_inbox_notified.notified_at = ''`).Bind(params).Execute(); err != nil {
		return err
	}
	if !r.GetDateTime("notified_at").IsZero() {
		return nil
	}
	r.Set("notified_at", now)
	return app.Save(r)
}

func omniDesktopInboxRecords(app core.App, table, filter string, params dbx.Params, limit int, handled bool) ([]*core.Record, error) {
	var records []*core.Record
	order := "created ASC"
	if handled {
		order = "handled_at DESC"
	}
	err := app.RecordQuery(table).Where(dbx.NewExp(filter+" AND "+omniDesktopStatePredicate(table, handled), params)).OrderBy(order, "id ASC").Limit(int64(limit)).All(&records)

	return records, err
}

func omniPruneDesktopNotifications(app core.App, now time.Time) {
	for _, table := range []string{"mm_messages", "mm_requests", "mm_chat_wakes"} {
		expiration := " AND expires_at > {:now}"
		if table == "mm_chat_wakes" {
			expiration = ""
		} // The chat sweep removes expired wakes first.
		if _, err := app.DB().NewQuery("DELETE FROM mm_inbox_notified WHERE collection = {:table} AND NOT EXISTS (SELECT 1 FROM " + table + " WHERE id = mm_inbox_notified.item" + expiration + ")").Bind(dbx.Params{"table": table, "now": omniDate(now)}).Execute(); err != nil {
			app.Logger().Warn("omni desktop notification expiry failed", "collection", table, "error", err)
		}
	}
}

// inbox is the HTTP equivalent of the MCP inbox tool. It uses the same
// audience, device rate budget, session ownership checks, and receipt format.
func (d *omniDevices) inbox(e *core.RequestEvent) error {
	urls, _ := omniOAuthEndpoints()
	user, device, f := omniDeviceUserForAudience(e, urls.resource)
	if f != nil {
		if f.Code == "unauthenticated" {
			omniOAuthChallenge(e)
		}
		return omniWriteError(e, f)
	}
	if !d.rate(e, []string{"mcp:" + device.Id}, []int{omniMCPRequestsPerMin}) {
		return omniError(e, "rate_limited")
	}
	q := e.Request.URL.Query()
	args := map[string]any{"session_id": q.Get("session_id")}
	if q.Has("desktop_ack_notifies") {
		switch q.Get("desktop_ack_notifies") {
		case "true":
			args["desktop_ack_notifies"] = true
		case "false":
			args["desktop_ack_notifies"] = false
		default:
			return omniError(e, "invalid_request")
		}
	}
	if q.Has("limit") {
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil {
			return omniError(e, "invalid_request")
		}
		args["limit"] = float64(limit)
	}
	if !omniValidateArgs("inbox", args) {
		return omniError(e, "invalid_request")
	}
	omniTouchDevice(e.App, device)
	out, f := directoryDeviceWork(omniScope{app: e.App, user: user, device: device}, func(work omniScope) (any, *omniFailure) { return omniToolInbox(work, args) })
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(http.StatusOK, out)
}

func omniIsElected(app core.App, agent *core.Record, project string) bool {
	winner := omniInboxSession(app, agent.GetString("owner"), project, time.Now())
	return winner != nil && winner.Id == agent.Id
}
