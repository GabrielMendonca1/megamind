package megamind

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const omniCommands = "mm_device_commands"

var omniOperatorTools = map[string]string{"attachment_upload": "attach", "session_open": "open", "session_close": "close", "session_transcript": "read", "operator_command_status": ""}
var omniCommandScope = map[string]string{"open": "open", "close": "close", "transcript": "read"}

func omniOperatorSession(s omniScope, id string) *core.Record {
	r, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:id} && owner = {:actor}", dbx.Params{"id": id, "actor": s.user.Id})
	if err != nil {
		return nil
	}
	return r
}

// omniOpenProjectFeature: the desktop resolves an `open` with project_id
// through its own project map. Paths never reach the hub.
const omniOpenProjectFeature = "operator_open_project"
const omniOpenWorktreeFeature = "operator_open_worktree"
const omniOpenOriginFeature = "operator_open_origin"

const omniOpenWorktreeHint = "Update mm on your mapped desktop to open a worktree, or retry without worktree."

// omniOperatorDesktop picks the caller's live desktop. With a project it takes
// only a desktop that opens by project and reports that project as mapped.
func omniOperatorDesktop(s omniScope, id, project string, worktree bool, now time.Time) *core.Record {
	for _, agent := range omniRecentSessions(s.app, s.user.Id, now) {
		if !omniChatIsDesktop(agent) || (agent.GetBool("closed") || now.Sub(agent.GetDateTime("last_seen").Time()) > omniActiveWindow) {
			continue
		}
		device := agent.GetString("device")
		if id != "" && id != device {
			continue
		}
		if project != "" && (!slices.Contains(omniStringList(agent, "desktop_features"), omniOpenProjectFeature) ||
			!slices.Contains(omniStringList(agent, "desktop_projects"), project)) {
			continue
		}
		if worktree && !slices.Contains(omniStringList(agent, "desktop_features"), omniOpenWorktreeFeature) {
			continue
		}
		r, err := s.app.FindRecordById("mm_devices", device)
		if err == nil && r.GetString("source") != "oauth" && omniDeviceAllows(r, "") && omniDeviceStatus(r) == "active" && r.GetString("owner") == s.user.Id {
			return r
		}
	}
	return nil
}

func omniOperatorCommand(s omniScope, name string, args map[string]any) (any, *omniFailure) {
	if f := omniCan(s, omniOperatorTools[name], nil); f != nil {
		return nil, f
	}
	if name == "operator_command_status" {
		return omniOperatorStatus(s, omniArgString(args, "command_id"))
	}
	now := time.Now()
	session, device := omniArgString(args, "session_id"), omniArgString(args, "device")
	kind := ""
	commandArgs := map[string]any{}
	for k, v := range args {
		if k != "device" && k != "origin_session_id" && k != "request_id" && k != "previous_request_id" {
			commandArgs[k] = v
		}
	}
	var id string
	alreadyClosed := false
	requestID := omniArgString(args, "request_id")
	previousID := omniArgString(args, "previous_request_id")
	err := s.app.RunInTransaction(func(tx core.App) error {
		scoped := s
		scoped.app = tx
		if f := omniCan(scoped, omniOperatorTools[name], nil); f != nil {
			return f
		}
		var agent *core.Record
		available := now
		switch name {
		case "session_open":
			kind = "open"
			if requestID != "" {
				r, err := tx.FindFirstRecordByFilter(omniCommands,
					"actor = {:a} && requester_device = {:d} && request_id != '' && (request_id = {:r} || (request_id = {:p} && created > {:since}))",
					dbx.Params{"a": s.user.Id, "d": s.device.Id, "r": requestID, "p": previousID, "since": omniDate(now.Add(-time.Minute))})
				if err == nil {
					id = r.Id
					return nil
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			// Exactly one target: an absolute cwd (every desktop) or a project the
			// desktop maps to a local folder itself.
			cwd, project := omniArgString(args, "cwd"), omniArgString(args, "project_id")
			if (cwd == "") == (project == "") || cwd != "" && !filepath.IsAbs(cwd) {
				return omniFail("invalid_request")
			}
			worktree := args["worktree"] != nil
			desktop := omniOperatorDesktop(scoped, device, project, worktree, now)
			if desktop == nil {
				if worktree && omniOperatorDesktop(scoped, device, project, false, now) != nil {
					return omniFailHint("unsupported_feature", omniOpenWorktreeHint)
				}
				if project != "" && omniOperatorDesktop(scoped, device, "", false, now) != nil {
					return omniFailReason("project_not_mapped")
				}
				return omniFailHint("no_desktop_online", "Open the Megamind app (or run mm) on one of your computers, then retry.")
			}
			device = desktop.Id
		case "session_close", "session_transcript":
			agent = omniOperatorSession(scoped, session)
			if agent == nil {
				if other, err := tx.FindFirstRecordByFilter("mm_agents", "session_id = {:id}", dbx.Params{"id": session}); err == nil && !other.GetBool("hidden") {
					return omniCan(scoped, omniOperatorTools[name], other)
				}
				return omniFailHint("unknown_session", "No session of yours has this id. Call list_sessions to see your sessions.")
			}
			device = agent.GetString("device")
			if name == "session_close" {
				kind = "close"
				// A close in flight answers a repeated close: no race with the
				// session's heartbeat, whatever status_since says.
				if pending, err := omniPendingClose(tx, session, now); err != nil {
					return err
				} else if pending != nil {
					id = pending.Id
					return nil
				}
				if agent.GetBool("closed") && now.Sub(agent.GetDateTime("last_seen").Time()) > omniActiveWindow {
					// Already closed and silent: nothing runs to close.
					id, alreadyClosed = "", true
					return nil
				}
				available = now.Add(20 * time.Second)
				if pid, birth := agent.GetInt("pid"), agent.GetDateTime("pid_birth"); pid > 0 && !birth.IsZero() {
					commandArgs["pid"] = pid
					commandArgs["pid_birth"] = birth.Time().Format(time.RFC3339Nano)
				}
				// Close presence now, but queue this close after cancelling older controls.
				if err := omniMarkSessionClosed(tx, agent, now); err != nil {
					return err
				}
			} else {
				kind = "transcript"
				if agent.GetString("harness") != "pi" {
					return omniFailHint("harness_unsupported", "Transcripts exist for pi sessions only. Use read_session with view history.")
				}
				commandArgs["limit"] = omniArgInt(args, "limit", 200)
			}
		}
		r, err := omniOperatorNew(tx, omniCommands)
		if err != nil {
			return err
		}
		r.Set("actor", s.user.Id)
		r.Set("oauth_client_id", omniOperatorClient(s))
		r.Set("device", device)
		r.Set("session_id", session)
		r.Set("kind", kind)
		if kind == "open" {
			r.Set("origin_session_id", omniArgString(args, "origin_session_id"))
			if requestID != "" {
				r.Set("request_id", requestID)
				r.Set("requester_device", s.device.Id)
			}
		}
		r.Set("args", commandArgs)
		r.Set("status", "queued")
		r.Set("created", now)
		r.Set("expires_at", now.Add(10*time.Minute))
		r.Set("available_at", available)
		if err := tx.Save(r); err != nil {
			return err
		}
		id = r.Id
		if kind == "open" {
			return sessionTaskCreate(scoped, r, commandArgs, now)
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	if alreadyClosed {
		return map[string]any{"command_id": "", "closed": true, "already": true}, nil
	}
	return map[string]any{"command_id": id}, nil
}

// omniPendingClose is the close still in flight for session, if any.
func omniPendingClose(tx core.App, session string, now time.Time) (*core.Record, error) {
	r, err := tx.FindFirstRecordByFilter(omniCommands, "session_id = {:s} && kind = 'close' && (status = 'queued' || status = 'running') && expires_at > {:now}",
		dbx.Params{"s": session, "now": omniDate(now)})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// omniClosedResult is a close whose session ended, by this close or not.
func omniClosedResult() map[string]any {
	return map[string]any{"ok": true, "closed": true}
}

func omniCommandError(err error) *omniFailure {
	if f, ok := err.(*omniFailure); ok {
		return f
	}
	return omniFail("upstream_unavailable")
}

func omniCommandJSON(r *core.Record, field string) map[string]any {
	out := map[string]any{}
	_ = r.UnmarshalJSONField(field, &out)
	if out == nil {
		return map[string]any{}
	}
	return out
}

// omniOpenedByOwner attests that a session was opened by its owner speaking
// through their own signed-in agent, so its first prompt reads as the owner's.
// It is worked out here from who made the command, never from anything the
// caller wrote: the requester is a live agent connection of user holding the
// owner grant, and it asked for itself, not for another session.
func omniOpenedByOwner(app core.App, r *core.Record, user *core.Record) bool {
	client := r.GetString("oauth_client_id")
	device, err := app.FindRecordById("mm_devices", r.GetString("requester_device"))
	if err != nil || client == "" || r.GetString("actor") != user.Id || device.GetString("owner") != user.Id || device.GetString("source") != "oauth" || omniDeviceStatus(device) != "active" {
		return false
	}
	s := omniScope{app: app, user: user, device: device}
	if id, err := omniOperatorClientID(s); err != nil || id != client {
		return false
	}
	grant, err := omniOperatorGrant(app, user.Id, client)
	if err != nil || !omniOperatorLive(grant) || !slices.Contains(omniStringList(grant, "scopes"), omniOwnerScope) {
		return false
	}
	origin := r.GetString("origin_session_id")
	if origin == "" {
		return true
	}
	agent, err := app.FindFirstRecordByData("mm_agents", "session_id", origin)
	return err == nil && agent.GetString("device") == device.Id
}

func omniSessionClosedResult() map[string]any {
	return map[string]any{"ok": false, "error_code": "session_closed"}
}

// omniMarkSessionClosed runs in the caller's transaction. Persist cancellation
// so a later hello cannot revive commands queued for the previous session run.
func omniMarkSessionClosed(tx core.App, agent *core.Record, now time.Time) error {
	// A closed session no longer publishes its Space work.
	hadWork := spaceHasWork(agent)
	if !agent.GetBool("closed") || hadWork {
		if !agent.GetBool("closed") {
			agent.Set("status_since", now)
		}
		agent.Set("closed", true)
		agent.Set("work", nil)
		if err := tx.Save(agent); err != nil {
			return err
		}
		if space, f := spaceRecord(tx, agent.GetString("space")); hadWork && f == nil {
			spaceWorkChanged(tx, space)
		}
	}
	return omniFailSessionControls(tx, agent.GetString("session_id"), now)
}

func omniFailSessionControls(tx core.App, session string, now time.Time) error {
	var rows []*core.Record
	err := tx.RecordQuery(omniCommands).Where(dbx.NewExp(
		"session_id = {:s} AND kind IN ('close', 'transcript') AND status IN ('queued', 'running') AND expires_at > {:now}",
		dbx.Params{"s": session, "now": omniDate(now)})).All(&rows)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.GetString("kind") == "close" {
			// The session ended: that is what the close asked for.
			r.Set("status", "done")
			r.Set("result", omniClosedResult())
		} else {
			r.Set("status", "failed")
			r.Set("result", omniSessionClosedResult())
		}
		if err := tx.Save(r); err != nil {
			return err
		}
	}
	return nil
}

func omniCommandState(app core.App, r *core.Record) (string, map[string]any) {
	status, result := r.GetString("status"), omniCommandJSON(r, "result")
	if status != "queued" && status != "running" {
		return status, result
	}
	if omniExpired(r, "expires_at") {
		return "failed", map[string]any{"ok": false, "error_code": "expired"}
	}
	kind := r.GetString("kind")
	if kind == "close" || kind == "transcript" {
		agent, err := app.FindFirstRecordByData("mm_agents", "session_id", r.GetString("session_id"))
		if errors.Is(err, sql.ErrNoRows) {
			if kind == "close" {
				return "done", omniClosedResult()
			}
			return "failed", omniSessionClosedResult()
		}
		if err == nil {
			now := time.Now()
			// A close marks its session closed when queued; only a session that
			// stopped reporting has ended. A heartbeat never cancels a close.
			gone := omniAgentStatus(agent, now) == "recent"
			if kind == "close" && gone {
				return "done", omniClosedResult()
			}
			if kind == "transcript" && (gone || agent.GetBool("closed")) {
				return "failed", omniSessionClosedResult()
			}
		}
	}
	return status, result
}

// omniCommandView is a command as its caller may read it now.
type omniCommandView struct {
	user, device *core.Record // the caller as re-read with the command
	record       *core.Record
	status       string
	result       map[string]any
}

// omniReadCommand reads command id for the caller in one transaction: it
// re-reads the caller's user and device, rechecks that the caller owns the
// command and holds its scope, and commits the transcript retention stamp
// (first read) or purge (after transcript_purge_at) before returning. A
// missing command is sql.ErrNoRows; a command the caller may not read is the
// failure "forbidden", with kind set when the command exists. Any other error
// (a failed read or write) leaves the command unread.
func omniReadCommand(s omniScope, id string) (view omniCommandView, kind string, err error) {
	err = s.app.RunInTransaction(func(tx core.App) error {
		scoped := s
		scoped.app = tx
		if s.user == nil {
			return omniFail("forbidden")
		}
		// A failed read is not a denial: only a missing or refused principal
		// is "forbidden".
		user, err := tx.FindRecordById("users", s.user.Id)
		if errors.Is(err, sql.ErrNoRows) {
			return omniFail("forbidden")
		}
		if err != nil {
			return err
		}
		if f := memberCheck(tx, user.Id); f != nil {
			if f.Code == "upstream_unavailable" {
				return f
			}
			return omniFail("forbidden")
		}
		if role := user.GetString("role"); role != "admin" && role != "user" && role != "readonly" {
			return omniFail("forbidden")
		}
		scoped.user = user
		if s.device != nil {
			device, err := tx.FindRecordById("mm_devices", s.device.Id)
			if errors.Is(err, sql.ErrNoRows) {
				return omniFail("forbidden")
			}
			if err != nil {
				return err
			}
			if device.GetString("owner") != user.Id || omniDeviceStatus(device) != "active" {
				return omniFail("forbidden")
			}
			scoped.device = device
		}
		r, err := tx.FindRecordById(omniCommands, id)
		if err != nil {
			return err
		}
		kind = r.GetString("kind")
		// The OAuth client and grant are read with failures kept as errors.
		client, err := omniOperatorClientID(scoped)
		if err != nil {
			return err
		}
		denied, err := omniCanForClient(scoped, omniCommandScope[kind], nil, func(omniScope) (string, error) { return client, nil })
		if err != nil {
			return err
		}
		if r.GetString("actor") != user.Id || r.GetString("oauth_client_id") != client || denied != nil {
			return omniFail("forbidden")
		}
		status, result := omniCommandState(tx, r)
		if _, ok := result["transcript"]; ok {
			purge := r.GetDateTime("transcript_purge_at")
			if purge.IsZero() {
				r.Set("transcript_purge_at", time.Now().Add(24*time.Hour))
				if err := tx.Save(r); err != nil {
					return err
				}
			} else if omniExpired(r, "transcript_purge_at") {
				delete(result, "transcript")
				r.Set("result", result)
				if err := tx.Save(r); err != nil {
					return err
				}
			}
		}
		view = omniCommandView{user: scoped.user, device: scoped.device, record: r, status: status, result: result}
		return nil
	})
	return view, kind, err
}

func omniOperatorStatus(s omniScope, id string) (any, *omniFailure) {
	view, _, err := omniReadCommand(s, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, omniFail("forbidden")
	}
	if err != nil {
		return nil, omniCommandError(err)
	}
	out := map[string]any{"status": view.status}
	if len(view.result) > 0 {
		out["result"] = view.result
	}
	return out, nil
}

func omniDeviceCommands(e *core.RequestEvent) error {
	user, device, f := omniDeviceUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	items := []map[string]any{}
	// Fast-path read: avoid opening a SQLite write transaction on idle polls
	// when this device has no queued commands ready to run.
	var hasQueued int
	if err := e.App.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM ` + omniCommands + ` WHERE actor = {:a} AND device = {:d} AND status = 'queued' AND available_at <= {:now} AND expires_at > {:now})`).
		Bind(dbx.Params{"a": user.Id, "d": device.Id, "now": omniDate(time.Now())}).Row(&hasQueued); err == nil && hasQueued == 0 {
		if f := checkDeviceWrite(e.App, user, device); f != nil {
			return omniWriteError(e, f)
		}
		return e.JSON(http.StatusOK, map[string]any{"items": items})
	}
	err := e.App.RunInTransaction(func(tx core.App) error {
		if f := checkDeviceWrite(tx, user, device); f != nil {
			return f
		}
		at := time.Now()
		now := omniDate(at)
		kinds := "(kind = 'open' || kind = 'close')"
		var features []string
		desktop := directoryLatestDesktop(tx, user.Id, device.Id, at)
		if desktop != nil {
			features = omniStringList(desktop, "desktop_features")
		}
		if desktop != nil && directoryAdvertises(desktop) {
			kinds = "(kind = 'open' || kind = 'close' || kind = 'inbox_open')"
		}
		rs, err := tx.FindRecordsByFilter(omniCommands, "actor = {:a} && device = {:d} && status = 'queued' && "+kinds+" && available_at <= {:now} && expires_at > {:now}", "created", 50, 0, dbx.Params{"a": user.Id, "d": device.Id, "now": now})
		if err != nil {
			return err
		}
		for _, r := range rs {
			args := omniCommandJSON(r, "args")
			if r.GetString("kind") == "open" {
				// Keep even already queued commands safe if the desktop downgraded.
				if args["worktree"] != nil && !slices.Contains(features, omniOpenWorktreeFeature) ||
					(args["team_run"] != nil || args["team_act"] != nil) && !slices.Contains(features, teamsFeature) {
					r.Set("status", "failed")
					r.Set("result", map[string]any{"ok": false, "error_code": "unsupported_feature"})
					if err := tx.Save(r); err != nil {
						return err
					}
					if task, err := sessionTaskOf(tx, r); err != nil {
						return err
					} else if err := sessionTaskNeverStarted(tx, task, "unsupported_feature"); err != nil {
						return err
					}
					continue
				}
				origin := r.GetString("origin_session_id")
				if origin == "" {
					origin = omniArgString(args, "origin_session_id")
				}
				if origin == "" {
					origin = omniArgString(args, "origin_session")
				}
				delete(args, "origin_session_id")
				delete(args, "origin_session")
				// mm closes a session when the one that opened it is gone from its
				// computer. A personal agent, or a session of another computer, was
				// never there.
				opener, err := tx.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": origin})
				local := err == nil && opener.GetString("device") == device.Id && !omniImplicit(opener)
				if local && slices.Contains(features, omniOpenOriginFeature) {
					args["origin_session_id"] = origin
				}
			}
			r.Set("status", "running")
			if err := tx.Save(r); err != nil {
				return err
			}
			item := map[string]any{"id": r.Id, "kind": r.GetString("kind"), "args": args, "status": "running", "expires_at": r.GetString("expires_at")}
			if item["kind"] == "open" && omniOpenedByOwner(tx, r, user) {
				item["owner_input"] = map[string]any{"account": memberAccount(tx, user.Id), "name": omniChatHandleOf(tx, user)}
			}
			if item["kind"] == "open" {
				// Beside args, which the frozen App reads.
				if task, err := sessionTaskOf(tx, r); err != nil {
					return err
				} else if task != nil {
					item["task_id"] = task.Id
				}
			}
			if item["kind"] == "close" {
				for k, v := range item["args"].(map[string]any) {
					item[k] = v
				}
			}
			items = append(items, item)
		}
		return nil
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items})
}

func omniDeviceCommandResult(e *core.RequestEvent) error {
	user, device, f := omniDeviceUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	var input struct {
		OK       *bool  `json:"ok"`
		Terminal string `json:"terminal_handle"`
		Code     string `json:"error_code"`
	}
	if omniDecode(e, &input) != nil || input.OK == nil || len(input.Terminal) > 200 || len(input.Code) > 100 || !omniNoNUL(input.Terminal+input.Code) {
		return omniError(e, "invalid_request")
	}
	result := map[string]any{"ok": *input.OK}
	if input.Terminal != "" {
		result["terminal_handle"] = input.Terminal
	}
	if input.Code != "" {
		result["error_code"] = input.Code
	}
	_, f = omniSaveCommandResult(omniScope{app: e.App, user: user, device: device}, e.Request.PathValue("id"), "", result)
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.NoContent(http.StatusNoContent)
}

func omniSaveCommandResult(s omniScope, id, session string, result map[string]any) (any, *omniFailure) {
	err := s.app.RunInTransaction(func(tx core.App) error {
		if f := checkDeviceWrite(tx, s.user, s.device); f != nil {
			return f
		}
		r, err := tx.FindRecordById(omniCommands, id)
		if err != nil || r.GetString("actor") != s.user.Id || r.GetString("device") != s.device.Id {
			return omniFail("not_found")
		}
		kind, status := r.GetString("kind"), r.GetString("status")
		if session == "" {
			if kind == "transcript" {
				return omniFail("forbidden")
			}
		} else if kind == "open" || kind == directoryInboxOpen || r.GetString("session_id") != session {
			return omniFail("forbidden")
		}
		if result["transcript"] != nil && kind != "transcript" {
			return omniFail("invalid_request")
		}
		if kind == "transcript" && result["ok"] == true && result["transcript"] == nil {
			return omniFail("invalid_request")
		}
		if status == "done" || status == "failed" || omniExpired(r, "expires_at") {
			return omniFail("conflict")
		}
		if session == "" && status != "running" {
			return omniFail("conflict")
		}
		if kind == "close" && session != "" && result["ok"] != true && result["error_code"] == "unsupported" {
			// An older mm refuses closes it did not start: the close stays
			// queued for the device, which ends the session itself.
			r.Set("available_at", time.Now())
			return tx.Save(r)
		}
		if (kind == "open" || kind == directoryInboxOpen) && r.GetString("session_id") != "" {
			result["session_id"] = r.GetString("session_id")
		}
		if result["ok"] == true {
			r.Set("status", "done")
		} else {
			r.Set("status", "failed")
		}
		if transcript, ok := result["transcript"]; ok {
			result["transcript"] = omniRedactTranscript(transcript)
			if omniSecretValue(result["transcript"]) {
				return omniFail("secret_detected")
			}
		}
		r.Set("result", result)
		if kind == directoryInboxOpen {
			r.Set("acked_at", time.Now())
			if err := directoryHomeNotSet(tx, r, result); err != nil {
				return err
			}
		}
		if err := tx.Save(r); err != nil {
			return err
		}
		if kind == "open" && result["ok"] != true {
			task, err := sessionTaskOf(tx, r)
			if err != nil {
				return err
			}
			return sessionTaskNeverStarted(tx, task, omniArgString(result, "error_code"))
		}
		if kind == "close" && result["ok"] != true {
			// The session still runs: show it again.
			agent, err := tx.FindFirstRecordByData("mm_agents", "session_id", r.GetString("session_id"))
			if err == nil && agent.GetBool("closed") && omniAgentStatus(agent, time.Now()) != "recent" {
				agent.Set("closed", false)
				if err := tx.Save(agent); err != nil {
					return err
				}
			}
			return nil
		}
		if kind == "close" && result["ok"] == true {
			// Complete this command first, then fail any remaining controls.
			sessionID := r.GetString("session_id")
			agent, err := tx.FindFirstRecordByData("mm_agents", "session_id", sessionID)
			if errors.Is(err, sql.ErrNoRows) {
				return omniFailSessionControls(tx, sessionID, time.Now())
			}
			if err != nil {
				return err
			}
			return omniMarkSessionClosed(tx, agent, time.Now())
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return map[string]any{"command_id": id}, nil
}

func omniToolCommandResult(s omniScope, args map[string]any) (any, *omniFailure) {
	if !omniDeviceAllows(s.device, "") {
		return nil, omniFail("forbidden")
	}
	id := omniArgString(args, "command_id")
	session := omniArgString(args, "session_id")
	if session == "" {
		command, err := s.app.FindRecordById(omniCommands, id)
		if err != nil || command.GetString("actor") != s.user.Id || command.GetString("device") != s.device.Id {
			return nil, omniFail("not_found")
		}
		session = command.GetString("session_id")
		if session == "" || command.GetString("kind") == "open" {
			return nil, omniFail("forbidden")
		}
	}
	if _, f := omniSession(s, session); f != nil {
		return nil, f
	}
	result := map[string]any{"ok": args["ok"]}
	for _, key := range []string{"error_code", "transcript"} {
		if val, ok := args[key]; ok {
			result[key] = val
		}
	}
	return omniSaveCommandResult(s, id, session, result)
}

func omniValidTranscript(v any) bool {
	rows, ok := v.([]any)
	if !ok || len(rows) > 200 {
		return false
	}
	raw, err := json.Marshal(rows)
	if err != nil || len(raw) > 64<<10 {
		return false
	}
	for _, row := range rows {
		r, ok := row.(map[string]any)
		if !ok || len(r) != 3 || !omniText(1, 40)(r["role"]) || !omniArgInputAt(r["at"]) || !omniText(0, 64<<10)(r["text"]) {
			return false
		}
	}
	return true
}

func omniLinkOpen(s omniScope, id, session string) *omniFailure {
	err := s.app.RunInTransaction(func(tx core.App) error {
		r, err := tx.FindRecordById(omniCommands, id)
		if err != nil || r.GetString("kind") != "open" || r.GetString("actor") != s.user.Id || r.GetString("device") != s.device.Id {
			return omniFail("forbidden")
		}
		if linked := r.GetString("session_id"); linked == session {
			return nil
		} else if linked != "" || omniExpired(r, "expires_at") || r.GetString("status") == "queued" || r.GetString("status") == "failed" {
			return omniFail("conflict")
		}
		r.Set("session_id", session)
		result := omniCommandJSON(r, "result")
		result["session_id"] = session
		r.Set("result", result)
		if err := tx.Save(r); err != nil {
			return err
		}
		return sessionTaskBind(tx, r, session)
	})
	if err != nil {
		return omniCommandError(err)
	}
	return nil
}

// The linked open command is the durable origin record for the session.
// Look it up by the existing session_id index; later hellos need no launch env.
func omniOpenOrigin(app core.App, owner, session string) string {
	var origin string
	_ = app.DB().NewQuery(`SELECT COALESCE(NULLIF(origin_session_id, ''), json_extract(args, '$.origin_session_id'), json_extract(args, '$.origin_session')) AS origin
		FROM mm_device_commands WHERE session_id = {:s} AND kind = 'open' AND actor = {:a} AND origin != ''
		ORDER BY created, id LIMIT 1`).Bind(dbx.Params{"s": session, "a": owner}).Row(&origin)
	return origin
}

func omniControlCommands(s omniScope, session string, now time.Time, limit int) ([]*core.Record, error) {
	p := dbx.Params{"a": s.user.Id, "d": s.device.Id, "s": session, "now": omniDate(now)}
	filter := "actor = {:a} AND device = {:d} AND session_id = {:s} AND kind IN ('close','transcript') AND status IN ('queued','running') AND expires_at > {:now} AND acked_at = ''"
	var rows []*core.Record
	err := s.app.RecordQuery(omniCommands).Where(dbx.NewExp(filter, p)).OrderBy("created", "id").Limit(int64(limit)).All(&rows)
	return rows, err
}

func omniControlAck(s omniScope, id, session string, now time.Time) (bool, error) {
	r, err := s.app.FindRecordById(omniCommands, id)
	if err != nil || r.GetString("actor") != s.user.Id || r.GetString("device") != s.device.Id || r.GetString("session_id") != session || r.GetString("kind") == "open" {
		return false, nil
	}
	if !r.GetDateTime("acked_at").IsZero() {
		return true, nil
	}
	r.Set("acked_at", now)
	if r.GetString("kind") == "transcript" && r.GetString("status") == "queued" {
		r.Set("status", "running")
	}
	return true, s.app.Save(r)
}

func omniPurgeTranscripts(app core.App) {
	now := time.Now()
	if _, err := app.DB().NewQuery(`UPDATE mm_device_commands SET result = json_remove(result, '$.transcript') WHERE kind = 'transcript' AND json_valid(result) AND json_type(result, '$.transcript') IS NOT NULL AND ((transcript_purge_at != '' AND transcript_purge_at <= {:now}) OR (transcript_purge_at = '' AND expires_at <= {:unread}))`).Bind(dbx.Params{"now": omniDate(now), "unread": omniDate(now.Add(-24 * time.Hour))}).Execute(); err != nil {
		app.Logger().Warn("operator transcript cleanup failed", "error", err)
	}
}
