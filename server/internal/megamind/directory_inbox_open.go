package megamind

import (
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const directoryInboxOpen = "inbox_open"
const directoryInboxOpenFeature = "inbox_open_v2"

var directoryProjectID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var directoryDesktopFeatures = omniList(0, 16, omniStringIs(func(s string) bool {
	return s != "" && utf8.RuneCountInString(s) <= 32 && omniNoNUL(s)
}))

// directoryMappedProjects: the project ids a desktop maps to local folders.
// Only ids; the folders stay on the device.
var directoryMappedProjects = omniList(0, 256, omniMatch(directoryProjectID))

func directoryDesktopPresence(agent *core.Record, now time.Time) bool {
	return omniChatIsDesktop(agent) && !agent.GetBool("closed") && now.Sub(agent.GetDateTime("last_seen").Time()) <= omniActiveWindow
}

func directoryAdvertises(agent *core.Record) bool {
	return slices.Contains(omniStringList(agent, "desktop_features"), directoryInboxOpenFeature)
}

func directoryLatestDesktop(app core.App, owner, device string, now time.Time) *core.Record {
	agents, err := app.FindRecordsByFilter("mm_agents", "owner={:owner} && device={:device} && closed=false && last_seen >= {:since}", "-last_seen,-id", 0, 0, dbx.Params{"owner": owner, "device": device, "since": omniDate(now.Add(-omniActiveWindow))})
	if err != nil {
		return nil
	}
	for _, agent := range agents {
		if directoryDesktopPresence(agent, now) {
			return agent
		}
	}
	return nil
}

// directoryQueueInboxOpen asks one of owner's desktops to open a session in
// project (home when unscoped) for the item itemID. Only a desktop that maps
// the project is asked: the session opens where the project is.
func directoryQueueInboxOpen(tx core.App, owner, project, title, itemID string, now time.Time) error {
	target := "home"
	if !omniUnscopedProject(project) {
		if !directoryProjectID.MatchString(project) {
			return nil
		}
		target = "project:" + project
	}
	p := dbx.Params{"actor": owner, "target": target, "now": omniDate(now), "settle": omniDate(now.Add(-omniSpawnSettle)), "retry": omniDate(now.Add(-omniSpawnRetry)), "item": itemID}
	var busy bool
	if err := tx.DB().NewQuery(`SELECT EXISTS(SELECT 1 FROM mm_device_commands WHERE actor={:actor} AND kind='inbox_open' AND json_extract(args,'$.target')={:target} AND session_id='' AND ((status IN ('queued','running') AND expires_at>{:now}) OR (status='done' AND acked_at>{:settle})))`).Bind(p).Row(&busy); err != nil || busy {
		return err
	}
	seen := map[string]bool{}
	for _, a := range omniRecentSessions(tx, owner, now) {
		if !directoryDesktopPresence(a, now) {
			continue
		}
		deviceID := a.GetString("device")
		if seen[deviceID] {
			continue
		}
		seen[deviceID] = true
		if !directoryAdvertises(a) || !omniDesktopMapsProject(a, target) {
			continue
		}
		if activeDesktopDevice(tx, owner, deviceID) == nil {
			continue
		}
		if memberCheck(tx, owner) != nil {
			return nil
		}
		prefs, err := directoryLoadDevicePrefs(tx, deviceID)
		if err != nil {
			return err
		}
		if !prefs.allows(target) {
			continue
		}
		p["device"] = deviceID
		var blocked bool
		if err := tx.DB().NewQuery(`SELECT EXISTS(SELECT 1 FROM mm_device_commands WHERE actor={:actor} AND device={:device} AND kind='inbox_open' AND json_extract(args,'$.target')={:target} AND (
  ((status='failed' AND acked_at>{:retry}) OR (status IN ('queued','running') AND expires_at BETWEEN {:retry} AND {:now})) OR
  (json_extract(args,'$.inbox_item')={:item} AND session_id<>'' AND session_id IN (SELECT session_id FROM mm_agents WHERE closed=false AND last_seen >= {:settle}))))`).Bind(p).Row(&blocked); err != nil {
			return err
		}
		if blocked {
			continue
		}
		args := map[string]any{"v": 2, "harness": "pi", "target": target, "title": title, "inbox_item": itemID}
		cmd, err := queuedCommand(tx, owner, directoryInboxOpen, deviceID, args, now, now)
		if err != nil {
			return err
		}
		return tx.Save(cmd)
	}
	return nil
}

func directoryLinkSpawn(s omniScope, id string, args map[string]any) *omniFailure {
	session, project := omniArgString(args, "session_id"), omniArgString(args, "project_id")
	r, err := s.app.FindRecordById(omniCommands, id)
	if err != nil || r.GetString("kind") != directoryInboxOpen || !omniCommandFor(s, r) || !omniDeviceAllows(s.device, "") {
		return omniFail("forbidden")
	}
	target := omniArgString(omniCommandJSON(r, "args"), "target")
	if (target == "home" && !omniUnscopedProject(project)) || (target != "home" && target != "project:"+project) {
		return omniFail("conflict")
	}
	if r.GetString("session_id") == session {
		return nil
	}
	state := r.GetString("status")
	if r.GetString("session_id") != "" || omniExpired(r, "expires_at") || (state != "running" && state != "done") {
		return omniFail("conflict")
	}
	if _, err := sessionFind(s.app, session); !errors.Is(err, sql.ErrNoRows) {
		return omniFail("conflict")
	}
	args["directory_spawn_target"] = target
	if linkCommandSession(s.app, r, session) != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

func directoryHomeNotSet(tx core.App, command *core.Record, result map[string]any) error {
	if command.GetString("kind") != directoryInboxOpen || result["ok"] != false || result["error_code"] != "home_not_set" || omniArgString(omniCommandJSON(command, "args"), "target") != "home" {
		return nil
	}
	_, err := tx.DB().NewQuery(`UPDATE mm_device_prefs SET home_set=false,updated={:now} WHERE device={:id}`).Bind(dbx.Params{"id": command.GetString("device"), "now": omniDate(time.Now())}).Execute()
	return err
}
