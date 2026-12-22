package megamind

import (
	"database/sql"
	"errors"
	"os"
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

// Implied by account login; see directoryDevicePrefsEnabled.
func directoryInboxOpenEnabled() bool {
	return os.Getenv("MEGAMIND_INBOX_OPEN_V2") == "1" || directoryAccountLogin()
}

func directoryDesktopFeatures(value any) bool {
	list, ok := value.([]any)
	if !ok || len(list) > 16 {
		return false
	}
	for _, v := range list {
		s, ok := v.(string)
		if !ok || s == "" || utf8.RuneCountInString(s) > 32 || !omniNoNUL(s) {
			return false
		}
	}
	return true
}

// directoryMappedProjects: the project ids a desktop maps to local folders.
// Only ids; the folders stay on the device.
func directoryMappedProjects(value any) bool {
	list, ok := value.([]any)
	if !ok || len(list) > 256 {
		return false
	}
	for _, v := range list {
		s, ok := v.(string)
		if !ok || !directoryProjectID.MatchString(s) {
			return false
		}
	}
	return true
}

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

// Return handled when the recipient has a v2 desktop, even if its prefs or
// backoff prevent queueing. Never substitute a path-bearing command for it.
func directoryQueueInboxOpen(tx core.App, item *core.Record, now time.Time) (id string, handled bool, err error) {
	// Defense in depth: never auto-open an Agent for a guest-origin request.
	if itemDataString(item, "from_role") == "guest" {
		return "", directoryInboxOpenEnabled(), nil
	}
	return directoryQueueInboxOpenFor(tx, item.GetString("to_person"), item.GetString("project"), omniSpawnTitle(item), item.Id, now)
}

// directoryQueueInboxOpenFor asks one of owner's desktops to open a session in
// project (home when unscoped) for the item itemID. Only a desktop that maps
// the project is asked: the session opens where the project is.
func directoryQueueInboxOpenFor(tx core.App, owner, project, title, itemID string, now time.Time) (id string, handled bool, err error) {
	if !directoryInboxOpenEnabled() {
		return "", false, nil
	}
	target := "home"
	if !omniUnscopedProject(project) {
		if !directoryProjectID.MatchString(project) {
			return "", false, nil
		}
		target = "project:" + project
	}
	p := dbx.Params{"actor": owner, "target": target, "now": omniDate(now), "settle": omniDate(now.Add(-omniSpawnSettle)), "retry": omniDate(now.Add(-omniSpawnRetry)), "item": itemID}
	var busy int
	if err := tx.DB().NewQuery(`SELECT count(*) FROM mm_device_commands WHERE actor={:actor} AND kind='inbox_open' AND json_extract(args,'$.target')={:target} AND session_id='' AND ((status IN ('queued','running') AND expires_at>{:now}) OR (status='done' AND acked_at>{:settle}))`).Bind(p).Row(&busy); err != nil {
		return "", true, err
	}
	if busy > 0 {
		return "", true, nil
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
		d, err := tx.FindRecordById("mm_devices", deviceID)
		if err != nil || !omniDeviceAllows(d, "") || omniDeviceStatus(d) != "active" || d.GetString("owner") != owner {
			continue
		}
		handled = true
		if directoryCheckUser(tx, owner) != nil {
			return "", true, nil
		}
		prefs := directoryDevicePrefs{AutoOpen: "projects"}
		if directoryDevicePrefsEnabled() {
			prefs, _, err = directoryLoadDevicePrefs(tx, deviceID)
			if err != nil {
				return "", true, err
			}
		}
		if !prefs.allows(target) {
			continue
		}
		p["device"] = deviceID
		var blocked int
		if err := tx.DB().NewQuery(`SELECT count(*) FROM mm_device_commands WHERE actor={:actor} AND device={:device} AND kind='inbox_open' AND json_extract(args,'$.target')={:target} AND (
  ((status='failed' AND acked_at>{:retry}) OR (status IN ('queued','running') AND expires_at BETWEEN {:retry} AND {:now})) OR
  (json_extract(args,'$.inbox_item')={:item} AND session_id<>'' AND session_id IN (SELECT session_id FROM mm_agents WHERE closed=false AND last_seen >= {:settle})))`).Bind(p).Row(&blocked); err != nil {
			return "", true, err
		}
		if blocked != 0 {
			continue
		}
		cmd, err := omniOperatorNew(tx, omniCommands)
		if err != nil {
			return "", true, err
		}
		cmd.Set("actor", owner)
		cmd.Set("device", deviceID)
		cmd.Set("kind", directoryInboxOpen)
		cmd.Set("args", map[string]any{"v": 2, "harness": "pi", "target": target, "title": title, "inbox_item": itemID})
		cmd.Set("status", "queued")
		cmd.Set("created", now)
		cmd.Set("available_at", now)
		cmd.Set("expires_at", now.Add(10*time.Minute))
		if err := tx.Save(cmd); err != nil {
			return "", true, err
		}
		return cmd.Id, true, nil
	}
	return "", handled, nil
}

func directoryLinkSpawn(s omniScope, id string, args map[string]any) *omniFailure {
	session, project := omniArgString(args, "session_id"), omniArgString(args, "project_id")
	r, err := s.app.FindRecordById(omniCommands, id)
	if err != nil || r.GetString("kind") != directoryInboxOpen || r.GetString("actor") != s.user.Id || r.GetString("device") != s.device.Id || !omniDeviceAllows(s.device, "") {
		return omniFail("forbidden")
	}
	target, _ := omniCommandJSON(r, "args")["target"].(string)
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
	if _, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id={:session}", dbx.Params{"session": session}); !errors.Is(err, sql.ErrNoRows) {
		return omniFail("conflict")
	}
	args["directory_spawn_target"] = target
	r.Set("session_id", session)
	result := omniCommandJSON(r, "result")
	result["session_id"] = session
	r.Set("result", result)
	if err := s.app.Save(r); err != nil {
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
