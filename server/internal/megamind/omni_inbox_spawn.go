package megamind

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// A person request with no live recipient session can start a fresh Agent
// there: the hub queues an "open" device command to the person's desktop app,
// which spawns pi in the project's checkout. The new session says hello with
// open_command_id, becomes the item's session and takes it through v7 intake.

const (
	omniSpawnHarness = "pi"
	// A spawn in flight (or just finished, while its Agent starts) covers
	// every item of that person and project.
	omniSpawnSettle = 3 * time.Minute
	// A checkout the app refused is not offered again for a while.
	omniSpawnRetry = time.Hour
)

// An OAuth request or assigned Task to the sender's own account is not
// consent to open a new terminal. This also covers the periodic retry after
// a previously eligible session disappears.
func omniOAuthSelfItem(r *core.Record) bool {
	return r.GetString("from_via") == "oauth" && r.GetString("to_kind") == "actor" && r.GetString("from_owner") == r.GetString("to_value")
}

// Check inside the creation transaction, using the same election as read.
// A refusal rolls back the item, its thread and any pending events.
func omniCheckSelfDestination(app core.App, r *core.Record, now time.Time) *omniFailure {
	if !omniOAuthSelfItem(r) {
		return nil
	}
	target, err := omniFindPersonSession(app, r, r.GetString("to_value"), omniPersonRecordKind(r), r.Id, now)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if target == nil {
		return &omniFailure{Code: "no_active_session", Message: "No live session can take your own request. Choose session:<id> from who or explicitly open a session with session_open first."}
	}
	return nil
}

// omniSpawnWanted reports a person item that needs a session to do work:
// pending requests (sent, or accepted in the app) and open assigned tasks.
// Messages wait in the person's app inbox instead.
func omniSpawnWanted(r *core.Record) bool {
	if r.Collection().Name != "mm_requests" || r.GetString("to_kind") != "actor" || !r.GetDateTime("acked_at").IsZero() {
		return false
	}
	// Guest-origin requests are untrusted external data: inbox-only by default,
	// never auto-spawn or auto-wake a local Agent.
	if r.GetString("from_role") == "guest" || omniOAuthSelfItem(r) {
		return false
	}
	switch r.GetString("board_state") {
	case "":
		status := r.GetString("status")
		return status == "sent" || status == "accepted"
	case "open":
		return r.GetString("to_value") != "unassigned"
	}
	return false
}

// omniLegacySpawnTempCwd reports checkouts no item should start in: temporary
// directories and subagent worktrees.
func omniLegacySpawnTempCwd(cwd string) bool {
	for _, prefix := range []string{"/tmp/", "/private/", "/var/folders/"} {
		if strings.HasPrefix(cwd, prefix) {
			return true
		}
	}
	return strings.Contains(cwd, "/.agent/") || strings.Contains(cwd, "/.pi/")
}

// omniSpawnDesktop is the owner's live desktop app device.
func omniSpawnDesktop(app core.App, owner string, now time.Time) *core.Record {
	for _, agent := range omniRecentSessions(app, owner, now) {
		if !omniChatIsDesktop(agent) || agent.GetBool("closed") || now.Sub(agent.GetDateTime("last_seen").Time()) > omniActiveWindow || directoryInboxOpenEnabled() && directoryAdvertises(agent) {
			continue
		}
		device, err := app.FindRecordById("mm_devices", agent.GetString("device"))
		if err == nil && omniDeviceAllows(device, "") && omniDeviceStatus(device) == "active" && device.GetString("owner") == owner {
			return device
		}
	}
	return nil
}

// omniLegacySpawnCwds lists the checkouts of a project on a device, newest first.
func omniLegacySpawnCwds(app core.App, owner, device, project string, route omniInboxRoute) []string {
	if omniUnscopedProject(project) || project == route.homeProject {
		if route.home == "" {
			return nil
		}
		return []string{route.home}
	}
	var rows []struct {
		Cwd string `db:"cwd"`
	}
	err := app.DB().NewQuery(`SELECT cwd FROM mm_agents WHERE owner = {:o} AND device = {:d} AND project = {:p} AND cwd != ''
 AND harness IN ('pi', 'claude-code', 'codex') GROUP BY cwd ORDER BY max(last_seen) DESC LIMIT 20`).
		Bind(dbx.Params{"o": owner, "d": device, "p": project}).All(&rows)
	if err != nil {
		return nil
	}
	out := []string{}
	for _, row := range rows {
		if filepath.IsAbs(row.Cwd) && !omniLegacySpawnTempCwd(row.Cwd) {
			out = append(out, row.Cwd)
		}
	}
	return out
}

// omniEnsureInboxSession queues one fresh Agent for a person item that has
// no live session. It returns the queued command id, if any.
func omniEnsureInboxSession(app core.App, r *core.Record, now time.Time) (string, error) {
	if !omniSpawnWanted(r) {
		return "", nil
	}
	if mode, err := omniRouting(app); err != nil || mode != omniRoutingV7 {
		return "", err
	}
	owner, project := r.GetString("to_value"), r.GetString("project")
	var id string
	err := app.RunInTransaction(func(tx core.App) error {
		if hidden, err := omniTaskRoomHidden(tx, r.Id, owner); err != nil || hidden {
			return err
		}
		// Only when no live session of the person can take it in its
		// project (omniPersonProjectScope): a session in another project
		// never stands in.
		if omniStrictAddressing() {
			if taker, err := omniFindPersonSession(tx, r, owner, omniPersonRecordKind(r), r.Id, now); err != nil || taker != nil {
				return err
			}
		} else if online, err := omniPersonOnline(tx, owner, now); err != nil || online {
			return err
		}
		if command, handled, err := directoryQueueInboxOpen(tx, r, now); handled || err != nil {
			id = command
			return err
		}
		// Compatibility only: v1 needs the old opt-in and a hub-side checkout.
		if omniInboxHome(owner) == "" {
			return nil
		}
		desktop := omniSpawnDesktop(tx, owner, now)
		if desktop == nil {
			return nil
		}
		route := omniLoadInboxRoute(tx, owner)
		key := project
		if omniUnscopedProject(project) || project == route.homeProject {
			key = "home"
		}
		if directoryDevicePrefsEnabled() {
			prefs, found, err := directoryLoadDevicePrefs(tx, desktop.Id)
			if err != nil {
				return err
			}
			target := "home"
			if key != "home" {
				target = "project:" + key
			}
			// Old desktops without a record keep their previous routing until cutover.
			if found && !prefs.allows(target) {
				return nil
			}
		}
		p := dbx.Params{"a": owner, "d": desktop.Id, "k": key, "now": omniDate(now), "settle": omniDate(now.Add(-omniSpawnSettle)), "retry": omniDate(now.Add(-omniSpawnRetry))}
		var busy int
		if err := tx.DB().NewQuery(`SELECT count(*) FROM mm_device_commands WHERE actor = {:a} AND kind = 'open'
 AND json_extract(args, '$.inbox_project') = {:k}
 AND ((status IN ('queued', 'running') AND expires_at > {:now}) OR (status = 'done' AND created > {:settle}))`).Bind(p).Row(&busy); err != nil || busy > 0 {
			return err
		}
		var failed []struct {
			Cwd string `db:"cwd"`
		}
		if err := tx.DB().NewQuery(`SELECT DISTINCT json_extract(args, '$.cwd') AS cwd FROM mm_device_commands WHERE actor = {:a}
 AND device = {:d} AND kind = 'open' AND json_extract(args, '$.inbox_project') = {:k} AND created > {:retry}
 AND (status = 'failed' OR (status IN ('queued', 'running') AND expires_at <= {:now}))`).Bind(p).All(&failed); err != nil {
			return err
		}
		skip := map[string]bool{}
		for _, f := range failed {
			skip[f.Cwd] = true
		}
		cwd := ""
		for _, candidate := range omniLegacySpawnCwds(tx, owner, desktop.Id, project, route) {
			if !skip[candidate] {
				cwd = candidate
				break
			}
		}
		if cwd == "" {
			return nil
		}
		command, err := omniOperatorNew(tx, omniCommands)
		if err != nil {
			return err
		}
		title := omniSpawnTitle(r)
		command.Set("actor", owner)
		command.Set("device", desktop.Id)
		command.Set("kind", "open")
		command.Set("args", map[string]any{"harness": omniSpawnHarness, "cwd": cwd, "title": title, "inbox_project": key, "inbox_item": r.Id})
		command.Set("status", "queued")
		command.Set("created", now)
		command.Set("expires_at", now.Add(10*time.Minute))
		command.Set("available_at", now)
		if err := tx.Save(command); err != nil {
			return err
		}
		id = command.Id
		return nil
	})
	return id, err
}

func omniSpawnTitle(r *core.Record) string {
	title := strings.TrimSpace(r.GetString("title"))
	if title == "" {
		title = "Megamind"
	} else {
		title = "Megamind: " + title
	}
	if runes := []rune(title); len(runes) > 120 {
		title = string(runes[:120])
	}
	return title
}

// omniSpawnSweep retries items still waiting for a session: the app was
// offline, the spawn failed, or the session closed before taking the item.
func omniSpawnSweep(app core.App) {
	now := time.Now()
	if mode, err := omniRouting(app); err != nil || mode != omniRoutingV7 {
		return
	}
	rows, err := app.FindRecordsByFilter("mm_requests", `to_kind = 'actor' && acked_at = '' &&
 ((board_state = '' && (status = 'sent' || status = 'accepted')) || (board_state = 'open' && to_value != 'unassigned'))`,
		"created", 200, 0)
	if err != nil {
		app.Logger().Warn("megamind spawn sweep failed", "error", err)
		return
	}
	for _, r := range rows {
		if _, err := omniEnsureInboxSession(app, r, now); err != nil {
			app.Logger().Warn("megamind spawn failed", "item", r.Id, "error", err)
		}
	}
	wakes, err := app.FindRecordsByFilter("mm_chat_wakes", "recipient != '' && session = '' && acked_at = '' && digest = false", "created", 200, 0)
	if err != nil {
		app.Logger().Warn("megamind spawn sweep failed", "error", err)
		return
	}
	for _, w := range wakes {
		if err := omniEnsureWakeSession(app, w, now); err != nil {
			app.Logger().Warn("megamind spawn failed", "wake", w.Id, "error", err)
		}
	}
}

// omniEnsureWakeSession opens a session for a direct message or mention that
// no live session of its recipient can take in its project. A mention in the
// company channel without a project stays a notice in the app.
func omniEnsureWakeSession(app core.App, w *core.Record, now time.Time) error {
	recipient := w.GetString("recipient")
	if !omniStrictAddressing() || recipient == "" || w.GetString("session") != "" || !w.GetDateTime("acked_at").IsZero() || w.GetBool("digest") {
		return nil
	}
	if mode, err := omniRouting(app); err != nil || mode != omniRoutingV7 {
		return err
	}
	message, err := app.FindRecordById("mm_chat_messages", w.GetString("message"))
	if err != nil || message.GetString("author") == recipient {
		return nil
	}
	project := message.GetString("project")
	if message.GetString("channel") == omniChatChannel() && omniUnscopedProject(project) {
		return nil
	}
	return app.RunInTransaction(func(tx core.App) error {
		if taker, err := omniFindPersonSession(tx, message, recipient, "chat", w.Id, now); err != nil || taker != nil {
			return err
		}
		title := "Megamind"
		if name := message.GetString("author_name"); name != "" {
			title = "Megamind: " + name
		}
		_, _, err := directoryQueueInboxOpenFor(tx, recipient, project, title, w.Id, now)
		return err
	})
}

// omniSpawnBind starts the fresh Agent as soon as an item needs one: when it
// is created, accepted in the app, or (re)assigned as an open task.
func omniSpawnBind(app core.App) {
	ensure := func(e *core.RecordEvent) error {
		if omniSpawnWanted(e.Record) {
			if _, err := omniEnsureInboxSession(app, e.Record, time.Now()); err != nil {
				app.Logger().Warn("megamind spawn failed", "item", e.Record.Id, "error", err)
			}
		}
		return e.Next()
	}
	app.OnRecordAfterCreateSuccess("mm_requests").BindFunc(ensure)
	app.OnRecordAfterCreateSuccess("mm_chat_wakes").BindFunc(func(e *core.RecordEvent) error {
		if err := omniEnsureWakeSession(app, e.Record, time.Now()); err != nil {
			app.Logger().Warn("megamind spawn failed", "wake", e.Record.Id, "error", err)
		}
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess("mm_requests").BindFunc(func(e *core.RecordEvent) error {
		old := e.Record.Original()
		for _, field := range []string{"status", "board_state", "to_value"} {
			if old.GetString(field) != e.Record.GetString(field) {
				return ensure(e)
			}
		}
		return e.Next()
	})
	app.Cron().MustAdd("omni-inbox-spawn", "* * * * *", func() { omniSpawnSweep(app) })
}
