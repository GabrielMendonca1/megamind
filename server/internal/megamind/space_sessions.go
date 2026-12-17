package megamind

import (
	"database/sql"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Space sessions v1: a session is linked to one Space only when the client
// says so (hello space_id). The hub validates every link; nothing is inferred
// from project or branch. Behind MEGAMIND_SPACE_SESSIONS[_<TENANT>]=1.

const spaceSessionsFeature = "space_sessions_v1"

const (
	spaceWorkGoalRunes = 280
	spaceWorkTaskRunes = 120
	spaceWorkMaxTasks  = 10
)

// spaceSessionsEnabled reads MEGAMIND_SPACE_SESSIONS[_<TENANT>]=1.
func spaceSessionsEnabled() bool {
	v := os.Getenv("MEGAMIND_SPACE_SESSIONS_" + strings.ToUpper(Tenant()))
	if v == "" {
		v = os.Getenv("MEGAMIND_SPACE_SESSIONS")
	}
	return v == "1"
}

// A Space id is a PocketBase record id, optionally prefixed by the company.
var spaceSessionID = regexp.MustCompile(`^(?:[a-z0-9-]{1,40}:)?[a-z0-9]{15}$`)

func omniArgSpaceID(v any) bool {
	s, ok := v.(string)
	return ok && spaceSessionID.MatchString(s)
}

func spaceWorkText(max int) func(any) bool {
	return omniStringIs(func(s string) bool {
		return utf8.ValidString(s) && utf8.RuneCountInString(strings.TrimSpace(s)) <= max &&
			strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) < 0
	})
}

var spaceTaskStates = []string{"working", "blocked", "done"}

// spaceWorkTasks accepts up to 10 {title, state} objects and nothing else.
func spaceWorkTasks(v any) bool {
	list, ok := v.([]any)
	if !ok || len(list) > spaceWorkMaxTasks {
		return false
	}
	check := spaceWorkText(spaceWorkTaskRunes)
	for _, item := range list {
		task, ok := item.(map[string]any)
		if !ok || len(task) != 2 {
			return false
		}
		title, ok := task["title"].(string)
		if !ok || strings.TrimSpace(title) == "" || !check(title) {
			return false
		}
		state, _ := task["state"].(string)
		if !slices.Contains(spaceTaskStates, state) {
			return false
		}
	}
	return true
}

func spaceFailure(code, reason string) *omniFailure {
	f := omniFail(code)
	if reason != "" {
		f.Detail = map[string]any{"reason": reason}
	}
	return f
}

// spaceSessionTarget strips the optional "<company>:" prefix; another
// company's Space never resolves in this tenant's database.
func spaceSessionTarget(raw string) (string, *omniFailure) {
	if company, id, ok := strings.Cut(raw, ":"); ok {
		if company != Tenant() {
			return "", spaceFailure("space_forbidden", "not_member")
		}
		return id, nil
	}
	return raw, nil
}

// spaceMember reports whether user is the owner or a member of space.
func spaceMember(space *core.Record, user string) bool {
	return user != "" && (space.GetString("owner") == user || slices.Contains(space.GetStringSlice("members"), user))
}

// spaceForSession loads a visible Space the caller belongs to. A missing,
// hidden or foreign Space and a non-member all answer not_member, so the
// reason does not reveal which Spaces exist.
func spaceForSession(s omniScope, id string) (*core.Record, *omniFailure) {
	if s.guestPass != nil || s.user == nil {
		return nil, spaceFailure("space_forbidden", "guest")
	}
	space, f := spaceRecord(s.app, id)
	if f != nil {
		if f.Code == "not_found" {
			return nil, spaceFailure("space_forbidden", "not_member")
		}
		return nil, f
	}
	if !spaceMember(space, s.user.Id) {
		return nil, spaceFailure("space_forbidden", "not_member")
	}
	return space, nil
}

func spaceProjectKey(app core.App, space *core.Record) (string, *omniFailure) {
	project, err := app.FindRecordById("mm_projects", space.GetString("project"))
	if errors.Is(err, sql.ErrNoRows) {
		return "", spaceFailure("space_forbidden", "not_member")
	}
	if err != nil {
		return "", omniFail("upstream_unavailable")
	}
	return project.GetString("key"), nil
}

// spaceLinkHello validates hello/register_agent space_id before anything is
// written. agent is nil for a new session. It returns the Space id to store
// ("" when the hello carries none) and an optional warning.
func spaceLinkHello(s omniScope, agent *core.Record, args map[string]any) (string, string, *omniFailure) {
	raw, set := args["space_id"]
	if !set {
		return "", "", nil
	}
	if !spaceSessionsEnabled() {
		f := omniFail("invalid_request")
		f.Field, f.Hint = "space_id", "Remove space_id; Space sessions are not enabled on this hub."
		return "", "", f
	}
	id, f := spaceSessionTarget(raw.(string))
	if f != nil {
		return "", "", f
	}
	if s.guestPass != nil {
		return "", "", spaceFailure("space_forbidden", "guest")
	}
	if agent != nil {
		if agent.GetBool("space_detached") {
			return "", "", spaceFailure("space_forbidden", "detached")
		}
		if current := agent.GetString("space"); current != "" && current != id {
			return "", "", spaceFailure("space_locked", "space_locked")
		}
	}
	space, f := spaceForSession(s, id)
	if f != nil {
		if agent != nil && agent.GetString("space") == id && spaceHasWork(agent) {
			// Revoked: the refused hello still withdraws the published work.
			_, _ = s.app.DB().NewQuery("UPDATE mm_agents SET work = NULL WHERE id = {:id}").Bind(dbx.Params{"id": agent.Id}).Execute()
		}
		return "", "", f
	}
	key, f := spaceProjectKey(s.app, space)
	if f != nil {
		return "", "", f
	}
	if key != omniArgString(args, "project_id") {
		f := spaceFailure("space_forbidden", "project_mismatch")
		f.Message = "The session and Space must belong to the same project."
		return "", "", f
	}
	warning := ""
	branch := strings.TrimSpace(omniArgString(args, "branch"))
	if _, ok := args["branch"]; !ok && agent != nil {
		branch = agent.GetString("branch")
	}
	if spaceBranch := space.GetString("branch"); branch != "" && spaceBranch != "" && branch != spaceBranch {
		warning = "branch_mismatch"
	}
	return id, warning, nil
}

// spaceWorkTTL: the published work disappears when the session's heartbeats
// stop (about three heartbeat intervals), before the session itself ages out.
const spaceWorkTTL = 2 * time.Minute

type spaceTask struct {
	Title string `json:"title"`
	State string `json:"state"`
}

type spaceWork struct {
	Goal      string      `json:"goal"`
	Tasks     []spaceTask `json:"tasks"`
	UpdatedAt string      `json:"updated_at,omitempty"`
}

func spaceWorkOf(agent *core.Record, now time.Time) spaceWork {
	var w spaceWork
	if now.IsZero() || now.Sub(agent.GetDateTime("last_seen").Time()) <= spaceWorkTTL {
		_ = agent.UnmarshalJSONField("work", &w)
	}
	if w.Tasks == nil {
		w.Tasks = []spaceTask{}
	}
	return w
}

func spaceHasWork(agent *core.Record) bool {
	w := spaceWorkOf(agent, time.Time{})
	return w.Goal != "" || len(w.Tasks) > 0
}

// spaceRevalidate runs on every hello of a linked session: a caller who is no
// longer a member (or a Space that is gone) loses the published work. The
// link itself stays fixed; it simply stops being visible.
func spaceRevalidate(s omniScope, agent *core.Record) bool {
	id := agent.GetString("space")
	if id == "" {
		return true
	}
	if _, f := spaceForSession(s, id); f != nil {
		if spaceHasWork(agent) {
			agent.Set("work", nil)
		}
		return false
	}
	return true
}

func spaceSessionNeeded() *omniFailure {
	return &omniFailure{Code: "invalid_request", Message: "Choose a live agent session of yours from who (session_id), not the connector or a personal session."}
}

// An owner grant lets the connector select a real session on another device.
// Never refresh the target's presence on the connector's behalf.
func spaceOperatorTarget(s omniScope, sid string) (*core.Record, *omniFailure) {
	if f := omniCan(s, omniOwnerScope, nil); f != nil {
		return nil, f
	}
	a := omniOperatorSession(s, sid)
	if a == nil {
		return nil, omniFail("forbidden")
	}
	if a.GetBool("hidden") || omniImplicit(a) || omniChatIsDesktop(a) || omniSessionStatus(a, time.Now()) == "closed" {
		return nil, spaceSessionNeeded()
	}
	return a, nil
}

func spaceWorkAgent(s omniScope, sid string) (*core.Record, *omniFailure) {
	if s.device.GetString("source") == "oauth" {
		return spaceOperatorTarget(s, sid)
	}
	return omniSession(s, sid)
}

// omniToolSpaceWork replaces the whole goal/task snapshot of the caller's
// own session. {goal:"", tasks:[]} (or neither) clears it.
func omniToolSpaceWork(s omniScope, args map[string]any) (any, *omniFailure) {
	if !spaceSessionsEnabled() {
		return nil, omniFail("unknown_tool")
	}
	if f := omniV7Scan(args, nil); f != nil {
		return nil, f
	}
	var out any
	var space *core.Record
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		var f *omniFailure
		out, space, f = spaceSaveWork(s, args)
		if f != nil {
			return f
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	spaceWorkChanged(s.app, space)
	return out, nil
}

func spaceSaveWork(s omniScope, args map[string]any) (any, *core.Record, *omniFailure) {
	agent, f := spaceWorkAgent(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, nil, f
	}
	id := agent.GetString("space")
	if id == "" || agent.GetBool("closed") {
		return nil, nil, &omniFailure{Code: "space_required", Message: "This session is not linked to a Space. Use space_join with its session_id and the space_id first."}
	}
	space, f := spaceForSession(s, id)
	if f != nil {
		return nil, nil, f
	}
	work := spaceWork{Goal: strings.TrimSpace(omniArgString(args, "goal")), Tasks: []spaceTask{}}
	if list, ok := args["tasks"].([]any); ok {
		for _, item := range list {
			task := item.(map[string]any)
			work.Tasks = append(work.Tasks, spaceTask{Title: strings.TrimSpace(task["title"].(string)), State: task["state"].(string)})
		}
	}
	if work.Goal == "" && len(work.Tasks) == 0 {
		agent.Set("work", nil)
	} else {
		work.UpdatedAt = omniStamp(time.Now())
		agent.Set("work", work)
	}
	if err := s.app.Save(agent); err != nil {
		return nil, nil, omniFail("upstream_unavailable")
	}

	return map[string]any{"session_id": agent.GetString("session_id"), "space_id": id, "goal": work.Goal, "tasks": work.Tasks}, space, nil
}

// omniToolSpaceWorkList lists the live sessions linked to a Space; owner and
// members only. Without space_id it reads the caller session's own Space.
func omniToolSpaceWorkList(s omniScope, args map[string]any) (any, *omniFailure) {
	if !spaceSessionsEnabled() {
		return nil, omniFail("unknown_tool")
	}
	var id string
	raw := omniArgString(args, "space_id")
	if raw != "" && s.device.GetString("source") == "oauth" {
		// A connector reading a named Space needs no agent presence.
		if f := omniCan(s, omniOwnerScope, nil); f != nil {
			return nil, f
		}
	} else {
		agent, f := spaceWorkAgent(s, omniArgString(args, "session_id"))
		if f != nil {
			return nil, f
		}
		id = agent.GetString("space")
	}
	if raw != "" {
		var f *omniFailure
		if id, f = spaceSessionTarget(raw); f != nil {
			return nil, f
		}
	}
	if id == "" {
		return nil, spaceFailure("space_required", "")
	}
	space, f := spaceForSession(s, id)
	if f != nil {
		return nil, f
	}
	sessions, err := spaceSessionItems(s.app, space, time.Now())
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return map[string]any{"space_id": space.Id, "sessions": sessions}, nil
}

// spaceSessionItems are the live, visible agent sessions linked to space
// exactly, of people who are still members. No transcript, no paths. Goal and
// tasks are another agent's text: clients treat them as untrusted data.
func spaceSessionItems(app core.App, space *core.Record, now time.Time) ([]map[string]any, error) {
	rows, err := spaceLinkedAgents(app, space.Id, now)
	if err != nil {
		return nil, err
	}
	items := []map[string]any{}
	for _, a := range rows {
		if !spaceMember(space, a.GetString("owner")) {
			continue
		}
		w := spaceWorkOf(a, now)
		items = append(items, map[string]any{
			"session_id": a.GetString("session_id"), "label": a.GetString("label"), "harness": a.GetString("harness"),
			"owner_name": a.GetString("owner_name"), "last_seen": omniStamp(a.GetDateTime("last_seen").Time()),
			"goal": w.Goal, "tasks": w.Tasks,
		})
	}
	return items, nil
}

func spaceLinkedAgents(app core.App, space string, now time.Time) ([]*core.Record, error) {
	rows, err := app.FindRecordsByFilter("mm_agents", "space = {:space} && closed = false && hidden = false && harness != 'mcp' && last_seen >= {:since}", "-last_seen,id", 0, 0,
		dbx.Params{"space": space, "since": omniDate(now.Add(-omniIdleWindow))})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(a *core.Record) bool {
		return omniChatIsDesktop(a) || omniSessionStatus(a, now) == "closed"
	}), nil
}

// spaceWorkChanged hints the members' person streams (Desktop) to re-read
// the Space; the event carries only the Space id.
func spaceWorkChanged(app core.App, space *core.Record) {
	if omniEventsBus == nil {
		return
	}
	members := space.GetStringSlice("members")
	if owner := space.GetString("owner"); owner != "" && !slices.Contains(members, owner) {
		members = append(members, owner)
	}
	omniEventsBus.publishPerson(members, omniEvent{"space_work_updated", space.Id})
}
