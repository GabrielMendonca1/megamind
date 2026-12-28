package megamind

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/henrygd/beszel/internal/redact"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// v8 tools: thin compositions over the existing handlers (omni_core.go,
// omni_store.go, omni_operator_commands.go, omni_session_history.go).

func omniRef(session string) string {
	return strings.ReplaceAll(session, "-", "")[:8]
}

func omniV8Trunc(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > n {
		return omniTruncateRunes(s, n-1) + "…"
	}
	return s
}

func omniV8Ago(t time.Time, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// omniV8SessionItem is the concise projection of a session; detailed adds
// the ids, device and paths.
func omniV8SessionItem(s omniScope, r *core.Record, now time.Time, detailed bool) map[string]any {
	mine := r.GetString("owner") == s.user.Id
	item := map[string]any{"ref": omniRef(r.GetString("session_id")), "label": r.GetString("label"), "project": r.GetString("project"),
		"state": omniSessionStatus(r, now), "since": omniV8Ago(r.GetDateTime("status_since").Time(), now)}
	if mine {
		if origin := omniOpenOrigin(s.app, s.user.Id, r.GetString("session_id")); origin != "" {
			item["origin_session_id"] = origin
		}
		if p := redact.Text(r.GetString("last_prompt")); p != "" {
			item["last_prompt"] = omniV8Trunc(p, 120)
		}
	}
	if task := r.GetString("active_task"); task != "" {
		item["task"] = task
	}
	if detailed {
		item["session_id"] = r.GetString("session_id")
		item["harness"] = r.GetString("harness")
		item["device"] = r.GetString("device_label")
		item["device_id"] = r.GetString("device")
		item["branch"] = r.GetString("branch")
		item["last_seen"] = omniStamp(r.GetDateTime("last_seen").Time())
		if mine {
			item["cwd"] = r.GetString("cwd")
		}
	}
	return item
}

// omniV8Listable: a real agent session (not the desktop presence, not an
// implicit MCP caller row).
func omniV8Listable(r *core.Record) bool { return !omniChatIsDesktop(r) && !omniImplicit(r) }

func omniV8RequestTo(app core.App, r *core.Record) string {
	if r.GetString("place") == boardPlace {
		return boardPlace
	}
	kind, value := itemAddress(r)
	switch kind {
	case "actor":
		if u, err := app.FindRecordById("users", value); err == nil {
			if h := omniChatHandleOf(app, u); h != "" {
				return "@" + h
			}
			return omniOwnerName(u)
		}
	case "session":
		var label string
		err := app.DB().NewQuery("SELECT label FROM mm_agents WHERE session_id = {:id}").Bind(dbx.Params{"id": value}).Row(&label)
		if err == nil {
			return label + " (" + omniRef(value) + ")"
		}
	}
	return omniAddress(kind, value)
}

func omniV8RequestFrom(r *core.Record) string {
	data := itemData(r)
	name := omniArgString(data, "from_name")
	if label := omniArgString(data, "from_label"); label != "" {
		return name + " / " + label
	}
	return name
}

// ---------------------------------------------------------------- status

func omniToolStatus(s omniScope, a map[string]any) (any, *omniFailure) {
	switch omniArgString(a, "scope") {
	case "project":
		project := omniArgString(a, "project")
		if project == "" {
			return nil, omniFailField("invalid_request", "project_id", "project id (see projects)", `Add project_id, or use scope "me".`)
		}
		return omniV8StatusProject(s, project)
	case "company":
		return omniV8StatusCompany(s), nil
	default:
		return omniV8StatusMe(s)
	}
}

// Status only looks up bindings; it never creates an implicit session or
// refreshes presence. An explicit binding can identify a hidden session.
func omniV8StatusSession(s omniScope, now time.Time) (string, *omniFailure) {
	if id := s.session; id != "" {
		r, err := sessionFind(s.app, id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", omniLookupMiss(s.app, "caller_session", id)
		}
		if err != nil {
			return "", omniFail("upstream_unavailable")
		}
		if !s.ownsSession(r) {
			return "", omniFail("forbidden")
		}
		return id, nil
	}
	implicit := omniImplicitSessionID(s.device.Id)
	rows, err := s.app.FindRecordsByFilter("mm_agents", `owner = {:o} && device = {:d} && closed = false &&
		(session_id = {:i} || (harness != 'mcp' && last_seen >= {:since}))`, "", 0, 0,
		dbx.Params{"o": s.user.Id, "d": s.device.Id, "i": implicit, "since": omniDate(now.Add(-omniIdleWindow))})
	if err != nil {
		return "", omniFail("upstream_unavailable")
	}
	var hello string
	count := 0
	for _, r := range rows {
		id := r.GetString("session_id")
		if id == implicit && omniImplicit(r) {
			return id, nil
		}
		if omniSessionStatus(r, now) != "closed" {
			hello, count = id, count+1
		}
	}
	if count == 1 {
		return hello, nil
	}
	return "", nil
}

func omniV8StatusMe(s omniScope) (any, *omniFailure) {
	now := time.Now()
	caller, f := omniV8StatusSession(s, now)
	if f != nil {
		return nil, f
	}
	sessions := []map[string]any{}
	shown, appOnline := omniShownSessions(omniRecentSessions(s.app, s.user.Id, now), s.user.Id, now)
	for _, r := range shown {
		if workerName.MatchString(strings.TrimPrefix(r.GetString("directory_spawn_target"), teamSessionTarget)) {
			continue // of a task, under workers
		}
		sessions = append(sessions, omniV8SessionItem(s, r, now, true))
	}
	unread, _ := omniV8Unread(s)
	asks := []map[string]any{}
	// The task of one of their sessions is not for the person to answer.
	open, err := s.app.FindRecordsByFilter(omniItems, "kind = 'ask' && to_person = {:u} && client_id !~ 'open:%' && (state = 'open' || state = 'accepted' || state = 'in_progress')", "-created", 10, 0, dbx.Params{"u": s.user.Id})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	for _, r := range open {
		item := map[string]any{"id": r.Id, "from": omniV8RequestFrom(r), "title": r.GetString("title"), "state": askWireState(r.GetString("state")), "at": omniV8Ago(r.GetDateTime("created").Time(), now)}
		if p := r.GetString("project"); p != "" {
			item["project"] = p
		}
		asks = append(asks, item)
	}
	delegations := []map[string]any{}
	outbox, err := s.app.FindRecordsByFilter(omniItems, "kind = 'ask' && from_person = {:u} && place != 'approval' && data !~ '\"access\":' && data !~ '\"workers\":true' && data !~ '\"work\":' && (state = 'open' || state = 'accepted' || state = 'in_progress' || updated >= {:since})", "-created", 10, 0,
		dbx.Params{"u": s.user.Id, "since": omniDate(now.Add(-48 * time.Hour))})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	for _, r := range outbox {
		if r.GetString("place") == boardPlace && !boardSees(s.app, r, s.user.Id) {
			continue
		}
		item := map[string]any{"id": r.Id, "to": omniV8RequestTo(s.app, r), "title": r.GetString("title"), "state": askWireState(r.GetString("state"))}
		if res := itemResult(r); res != "" {
			item["result"] = omniV8Trunc(res, 200)
		}
		sessionTaskEnd(item, r)
		delegations = append(delegations, item)
	}
	me := map[string]any{"handle": omniChatHandleOf(s.app, s.user), "name": omniOwnerName(s.user), "app_online": appOnline}
	if caller != "" {
		me["session_id"], me["session"] = caller, omniRef(caller)
	}
	out := map[string]any{
		"company":     Name(s.app),
		"me":          me,
		"sessions":    sessions,
		"inbox":       map[string]any{"unread": unread, "asks_for_me": asks},
		"delegations": delegations,
	}
	if out["board"], err = boardCounts(s.app, s.user.Id); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if claims := omniClaimsOf(s.app, "from_person = {:v}", s.user.Id, now, s.user.Id); len(claims) > 0 {
		out["claims"] = claims
	}
	if tasks, err := workBrief(s.app, s.user.Id, now); err != nil {
		return nil, omniFail("upstream_unavailable")
	} else if len(tasks) > 0 {
		out["workers"] = tasks
	}
	return out, nil
}

// omniV8Unread counts what waits for the caller: undelivered messages to the
// person or one of their sessions.
func omniV8Unread(s omniScope) (int, error) {
	var n int
	// Only what someone can still receive: items for the person, and for
	// sessions that are alive, may resume (ended under an hour ago) or are a
	// client presence. A dead session's items count once its heir has them.
	now := time.Now()
	// CROSS JOIN keeps SQLite on receipts first: skip read history before
	// fetching messages and parsing their JSON. (item, person) is unique.
	err := s.app.DB().NewQuery(`SELECT COUNT(*) FROM receipts rc CROSS JOIN items m
    ON m.id = rc.item AND m.to_person = rc.person
    WHERE rc.read_at = '' AND m.kind = 'message' AND m.place = ''
    AND m.expires_at > {:now} AND json_extract(m.data, '$.update') IS NULL AND
    (` + itemPersonAddressed("m") + ` AND m.to_person = {:u} OR m.to_session IN (SELECT session_id FROM mm_agents
      WHERE owner = {:u} AND (last_seen >= {:resume} OR harness = 'desktop')))`).
		Bind(dbx.Params{"u": s.user.Id, "now": omniDate(now), "resume": omniDate(now.Add(-omniEndedRerouteAfter))}).Row(&n)
	return n, err
}

func omniV8StatusProject(s omniScope, project string) (any, *omniFailure) {
	now := time.Now()
	record, f := omniVisibleProject(s.app, s.user, project)
	if f != nil {
		return nil, f
	}
	info := omniProjectInfo(project, record)
	byHandle := map[string][]map[string]any{}
	handles := omniChatHandleIndex(s.app, omniChatDirectoryUsers(s.app))
	agents, err := s.app.FindRecordsByFilter("mm_agents", "project = {:p} && closed = false && last_seen >= {:since} && harness != 'mcp' && harness != 'desktop'", "-last_seen", omniListLimit, 0,
		dbx.Params{"p": project, "since": omniDate(now.Add(-omniRecentWindow))})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	for _, r := range agents {
		owner := r.GetString("owner")
		if r.GetBool("hidden") && owner != s.user.Id {
			continue
		}
		handle := cmp.Or(handles[owner], r.GetString("owner_name"))
		byHandle[handle] = append(byHandle[handle], omniV8SessionItem(s, r, now, true))
	}
	people := []map[string]any{}
	for handle, sessions := range byHandle {
		people = append(people, map[string]any{"handle": handle, "sessions": sessions})
	}
	sort.Slice(people, func(i, j int) bool { return people[i]["handle"].(string) < people[j]["handle"].(string) })
	claims := omniClaimsOf(s.app, "project = {:v}", project, now, s.user.Id)
	out := map[string]any{"company": Name(s.app), "project": info, "people": people,
		"board": omniBoardEntries(s.app, project, 20, now), "claims": claims}
	if overlaps := omniClaimOverlaps(claims); len(overlaps) > 0 {
		out["overlaps"] = overlaps
	}
	return out, nil
}

func omniV8StatusCompany(s omniScope) map[string]any {
	now := time.Now()
	people := []map[string]any{}
	directory := omniChatDirectoryUsers(s.app)
	handles := omniChatHandleIndex(s.app, directory)
	sessionsByOwner := omniRecentSessionsByOwner(s.app, now)
	for _, user := range directory {
		sessions := []map[string]any{}
		shown, appOnline := omniShownSessions(sessionsByOwner[user.Id], s.user.Id, now)
		for _, r := range shown {
			sessions = append(sessions, omniV8SessionItem(s, r, now, true))
		}
		name := omniOwnerName(user)
		people = append(people, map[string]any{"handle": cmp.Or(handles[user.Id], name), "name": name, "app_online": appOnline, "sessions": sessions})
	}
	sort.Slice(people, func(i, j int) bool { return people[i]["handle"].(string) < people[j]["handle"].(string) })
	return map[string]any{"company": Name(s.app), "people": people}
}

func projectFind(app core.App, key string) (*core.Record, error) {
	return app.FindFirstRecordByData("mm_projects", "key", key)
}

// omniVisibleProject loads a project the user may see.
func omniVisibleProject(app core.App, user *core.Record, project string) (*core.Record, *omniFailure) {
	r, err := projectFind(app, project)
	if err != nil || !omniRoomVisible(r, user.Id) {
		return nil, omniProjectMiss(app, user, project)
	}
	return r, nil
}

func omniProjectMiss(app core.App, user *core.Record, project string) *omniFailure {
	f := omniFailField("not_found", "project_id", "project id (see projects)", "Call list_projects for the ids.")
	f.Message = "No project " + project + "."
	keys := []string{}
	if rs, err := app.FindAllRecords("mm_projects"); err == nil {
		for _, r := range rs {
			if omniRoomVisible(r, user.Id) {
				keys = append(keys, r.GetString("key"))
			}
		}
	}
	if near := omniNearest(project, keys, 3); len(near) > 0 {
		f.Candidates = near
		f.Hint = "Did you mean " + near[0] + "?"
	}
	return f
}

// -------------------------------------------------------------- projects

func omniProjectInfo(project string, r *core.Record) map[string]any {
	info := map[string]any{"id": project, "title": r.GetString("title"), "status": r.GetString("status")}
	if priority := omniProjectPriority(r); priority != nil {
		info["priority"] = priority
	}
	return info
}

// omniToolProjects: every visible project (one page), or one project's detail.
// Full-format callers (mm) also get the repos to map folders.
func omniToolProjects(s omniScope, a map[string]any) (any, *omniFailure) {
	now := time.Now()
	if project := omniArgString(a, "project"); project != "" {
		record, f := omniVisibleProject(s.app, s.user, project)
		if f != nil {
			return nil, f
		}
		info := omniProjectInfo(project, record)
		info["repos"] = omniStringList(record, "repos")
		devices := omniMappedDevices(s, now)[project]
		if devices == nil {
			devices = []map[string]any{}
		}
		info["devices"] = devices
		events := []map[string]any{}
		if rs, err := s.app.FindRecordsByFilter("mm_priority_events", "project = {:p}", "-at,-created,-id", 5, 0, dbx.Params{"p": project}); err == nil {
			for _, r := range rs {
				events = append(events, map[string]any{"kind": r.GetString("kind"), "title": r.GetString("title"), "at": omniStamp(r.GetDateTime("at").Time())})
			}
		}
		info["recent"] = events
		info["board"] = omniBoardEntries(s.app, project, 10, now)
		return map[string]any{"project": info}, nil
	}
	const all = 500
	if s.full {
		items, _, f := omniProjectList(s, "", all)
		return map[string]any{"items": items}, f
	}
	params := dbx.Params{}
	records, err := s.app.FindRecordsByFilter("mm_projects", "hidden != true && "+omniRoomListFilter(s.user.Id, params), "key", all, 0, params)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	mapped := omniMappedDevices(s, now)
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		key := r.GetString("key")
		item := map[string]any{"id": key, "title": r.GetString("title")}
		if st := r.GetString("status"); st != "" {
			item["status"] = st
		}
		if priority := omniProjectPriority(r); priority != nil {
			item["priority"] = priority["title"]
			if blocked, ok := priority["blocked"].([]string); ok && len(blocked) > 0 {
				item["blocked"] = len(blocked)
			}
		}
		if len(mapped[key]) > 0 {
			item["on_my_devices"] = len(mapped[key])
		}
		items = append(items, item)
	}
	return map[string]any{"items": items}, nil
}

// ------------------------------------------------------------ addresses

// omniV8AddressMiss turns a lookup miss into an actionable failure with the
// nearest people and sessions the caller can see.
func omniV8AddressMiss(s omniScope, field, value string, f *omniFailure) *omniFailure {
	if f == nil || (f.Code != "not_found" && f.Code != "conflict") {
		return f
	}
	now := time.Now()
	out := &omniFailure{Code: f.Code, Message: f.Message, Detail: f.Detail, Field: field,
		Expected: "#channel, @handle, session id, 6+ hex ref or label"}
	if f.Code == "conflict" {
		out.Hint = "Several sessions match; pass one ref from candidates."
		if d := asMap(f.Detail); d != nil {
			list, _ := d["candidates"].([]map[string]any)
			refs := make([]string, len(list))
			for i, c := range list {
				refs[i] = fmt.Sprintf("%s %v @%v", omniRef(c["session_id"].(string)), c["label"], c["owner"])
			}
			out.Candidates = refs
		}
		return out
	}
	options := []string{"#" + Tenant(s.app)}
	for _, handle := range omniChatHandleIndex(s.app, omniChatDirectoryUsers(s.app)) {
		options = append(options, "@"+handle)
	}
	for _, r := range omniAddressCandidates(s.app, now) {
		options = append(options, r.GetString("label"))
	}
	near := omniNearest(value, options, 5)
	if len(near) == 0 {
		out.Hint = "Call list_sessions to see people and sessions."
	} else {
		out.Hint = "Use one of candidates."
		out.Candidates = near
	}
	return out
}

// --------------------------------------------------------------- delegate

// omniV8Recipient resolves the to of delegate_task into the address of the
// ask and the project it implies.
func omniV8Recipient(s omniScope, to string) (kind, value, project string, f *omniFailure) {
	now := time.Now()
	if strings.HasPrefix(to, "project:") {
		project = strings.TrimPrefix(to, "project:")
		if !omniID.MatchString(project) {
			return "", "", "", omniFailField("invalid_request", "to", "project:<id>", "Use project:<id>, e.g. project:mainframe.")
		}
		if _, err := projectFind(s.app, project); err != nil {
			miss := omniProjectMiss(s.app, s.user, project)
			miss.Field = "to"
			return "", "", "", miss
		}
		// Your live session in that project takes it; otherwise it goes to
		// your inbox for the project (an App or mm with auto-open starts one).
		// The first idle session wins, otherwise take the newest working one.
		var working string
		for _, r := range omniRecentSessions(s.app, s.user.Id, now) {
			if !omniV8Listable(r) || r.GetString("project") != project {
				continue
			}
			switch omniSessionStatus(r, now) {
			case "idle":
				return "session", r.GetString("session_id"), project, nil
			case "working":
				if working == "" {
					working = r.GetString("session_id")
				}
			}
		}
		if working != "" {
			return "session", working, project, nil
		}
		return "actor", s.user.Id, project, nil
	}
	target, f := omniResolve(s, to)
	if f != nil {
		return "", "", "", omniV8AddressMiss(s, "to", to, f)
	}
	if kind, value = target.address(); kind == "" {
		f = omniFailField("invalid_request", "to", "session ref, @handle or project:<id>", "Delegate to a session, @handle or project:<id>, not a channel.")
	}
	return kind, value, "", f
}

func omniToolDelegate(s omniScope, a map[string]any) (any, *omniFailure) {
	session, f := omniCallerSession(s)
	if f != nil {
		return nil, f
	}
	// A retry is the same request even when its address no longer resolves (a
	// handle renamed, a session gone): replay before lookup.
	if r, err := itemByClient(s.app, s.user.Id, itemClient(session, s.requestID)); err == nil && r.GetString("kind") == itemAsk {
		if !omniAwaitable(s, r) {
			return nil, boardMiss(s.app, r.Id)
		}
		return omniV8RequestState(s.app, r, s.user.Id), nil
	}
	to := omniArgString(a, "to")
	if boardAddress(to) || teamAddress(s.app, to) != "" {
		return boardToolDelegate(s, a)
	}
	kind, value, project, f := omniV8Recipient(s, to)
	if f != nil {
		return nil, f
	}
	project = cmp.Or(omniArgString(a, "project"), project)
	agent, unknown := omniSession(s, session)
	if kind == "actor" {
		// A task for a person names its project (or the person's home).
		sender := ""
		if agent != nil {
			sender = agent.GetString("project")
		}
		if project, f = omniPersonProject(s.app, sender, value, project); f != nil {
			return nil, f
		}
	}
	if unknown != nil {
		return nil, unknown
	}
	r, _, f := askCreate(s, sendInput{from: agent, to: omniAddress(kind, value), title: omniArgString(a, "title"), body: omniArgString(a, "body"),
		project: project, ttlHours: omniArgInt(a, "ttl_hours", 0), requestID: s.callID("delegate", a)}, kind, value)
	if f != nil {
		return nil, f
	}
	return omniV8RequestState(s.app, r, s.user.Id), nil
}

// omniFollowDelegate holds an old delegate call (wait_s) until its task is
// finished. The current tools split that in two: delegate_task, then wait_for.
func omniFollowDelegate(s omniScope, a map[string]any, payload any) any {
	id := omniArgString(asMap(payload), "id")
	wait := omniArgInt(a, "wait_s", 0)
	if wait <= 0 || id == "" {
		return payload
	}
	s.waitUntil(wait, func() bool {
		r, err := itemFindKind(s.app, id, itemAsk)
		if err != nil || !omniAwaitable(s, r) {
			return false
		}
		payload = omniV8RequestState(s.app, r, s.user.Id)
		return itemTerminal(r.GetString("state"))
	})
	return payload
}

func omniV8RequestState(app core.App, r *core.Record, viewer string) map[string]any {
	out := map[string]any{"id": r.Id, "state": askWireState(r.GetString("state")), "to": omniV8RequestTo(app, r), "title": r.GetString("title")}
	if res := itemResult(r); res != "" {
		out["result"] = res
	}
	if by := omniVisibleRequestSession(app, r.GetString("assignee"), viewer); by != "" {
		out["session"] = omniRef(by)
	}
	sessionTaskEnd(out, r)
	return out
}

// ------------------------------------------------------------------ await

type omniAwaitTarget struct {
	id, kind string
}

// omniAwaitable: an ask of the caller, or a board task they may see.
func omniAwaitable(s omniScope, r *core.Record) bool {
	if r.GetString("place") == boardPlace {
		return boardSees(s.app, r, s.user.Id)
	}
	return r.GetString("from_person") == s.user.Id || r.GetString("to_person") == s.user.Id
}

func omniToolWaitFor(s omniScope, a map[string]any) (any, *omniFailure) {
	targets := []omniAwaitTarget{}
	for _, id := range omniArgStrings(a, "ids") {
		item, err := itemFind(s.app, id)
		if err == nil && item.GetString("kind") == itemAsk && omniAwaitable(s, item) {
			targets = append(targets, omniAwaitTarget{id, "request"})
			continue
		}
		if r, err := s.app.FindRecordById(omniCommands, id); err == nil &&
			r.GetString("actor") == s.user.Id &&
			r.GetString("oauth_client_id") == omniOperatorClient(s) &&
			omniCan(s, omniCommandScope[r.GetString("kind")], nil) == nil {
			targets = append(targets, omniAwaitTarget{id, "command"})
			continue
		}
		if err == nil && item.GetString("kind") == itemMessage && item.GetString("from_person") == s.user.Id {
			data := itemData(item)
			if omniArgString(data, "steer_mode") != "" && omniArgString(data, "steer_sender_device") == s.device.Id {
				targets = append(targets, omniAwaitTarget{id, "steer"})
				continue
			}
		}
		f := omniFailField("not_found", "ids", "ids of your delegations, asks, commands or steers", "Use an id returned by delegate_task, send_message (ask), start_session, read_session or steer_session.")
		f.Message = "No delegation, command or steer " + id + " of yours."
		return nil, f
	}
	return targets, nil
}

func omniFollowWaitFor(s omniScope, a map[string]any, payload any) any {
	var ready, pendingSteers []map[string]any
	var pending []string
	s.waitUntil(omniArgInt(a, "timeout_s", 25), func() bool {
		ready, pending, pendingSteers = []map[string]any{}, []string{}, nil
		for _, t := range payload.([]omniAwaitTarget) {
			item, done := omniV8AwaitState(s, t)
			if done {
				ready = append(ready, item)
				continue
			}
			pending = append(pending, t.id)
			if t.kind == "steer" {
				pendingSteers = append(pendingSteers, item)
			}
		}
		return len(ready) > 0
	})
	out := map[string]any{"ready": ready, "pending": pending}
	if len(pendingSteers) > 0 {
		out["pending_steers"] = pendingSteers
	}
	return out
}

func omniV8AwaitState(s omniScope, t omniAwaitTarget) (map[string]any, bool) {
	if t.kind == "steer" {
		item := map[string]any{"id": t.id, "kind": "steer", "state": "delivered"}
		r, err := itemFind(s.app, t.id)
		if err != nil {
			item["state"] = "gone"
			return item, true
		}
		if itemRead(s.app, r) {
			item["state"] = "read"
			return item, true
		}
		return item, false
	}
	if t.kind == "request" {
		r, err := itemFindKind(s.app, t.id, itemAsk)
		if err != nil || !omniAwaitable(s, r) {
			return map[string]any{"id": t.id, "state": "gone"}, true
		}
		item := omniV8RequestState(s.app, r, s.user.Id)
		item["kind"] = "delegation"
		owner := omniRequestUpdateOwner(r)
		omniWithSelf(item, owner, s.user.Id)
		omniWithSender(item, owner, itemDataString(r, "reply_from_via"))
		// A task whose session stopped is news too, though it stays open.
		return item, itemTerminal(r.GetString("state")) || item["ended_by"] != nil
	}
	view, kind, err := omniReadCommand(s, t.id)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]any{"id": t.id, "kind": "command", "state": "gone"}, true
	}
	if f, ok := errors.AsType[*omniFailure](err); ok && f.Code == "forbidden" {
		return map[string]any{"id": t.id, "kind": cmp.Or(kind, "command"), "state": "forbidden"}, true
	}
	if err != nil {
		return nil, false // not readable now: the next probe retries
	}
	// Later reads in this probe act as the caller re-read with the command.
	s.user, s.device = view.user, view.device
	r, status, result := view.record, view.status, view.result
	item := map[string]any{"id": t.id, "kind": r.GetString("kind"), "state": status}
	session := r.GetString("session_id")
	if session != "" {
		item["session"] = omniRef(session)
		item["session_id"] = session
	}
	if code, ok := result["error_code"]; ok {
		item["error"] = code
	}
	done := status == "done" || status == "failed"
	if r.GetString("kind") == "open" {
		// An open is ready once its session said hello (or it failed).
		done = session != "" || status == "failed"
		if session != "" {
			if agent := omniOperatorSession(s, session); agent != nil {
				item["session_item"] = omniV8SessionItem(s, agent, time.Now(), false)
			}
		}
	}
	if r.GetString("kind") == "transcript" && done {
		// omniReadCommand committed the retention stamp, or dropped the
		// transcript once it expired.
		if transcript, ok := result["transcript"]; ok {
			item["turns"] = omniV8Turns(transcript)
		}
	}
	return item, done
}

// ---------------------------------------------------------- read_session

// omniV8Target resolves a session argument; own restricts it to the sessions
// the caller controls, or reads with scope read (omniCan).
func omniV8Target(s omniScope, value string, own bool, scope string) (*core.Record, *omniFailure) {
	value = strings.TrimSpace(value)
	var agent *core.Record
	if id := strings.ToLower(value); omniUUID.MatchString(id) {
		if r, err := sessionFind(s.app, id); err == nil && (!r.GetBool("hidden") || r.GetString("owner") == s.user.Id) {
			agent = r
		}
	} else {
		target, f := omniResolve(s, value)
		if f != nil {
			miss := omniV8AddressMiss(s, "session", value, f)
			if miss.Code == "not_found" {
				miss.Hint = "Call list_sessions (refs are the first 8 hex of the id)."
				refs := []string{}
				for _, r := range omniRecentSessions(s.app, s.user.Id, time.Now()) {
					if omniV8Listable(r) {
						refs = append(refs, omniRef(r.GetString("session_id"))+" "+r.GetString("label"))
					}
				}
				if near := omniNearest(value, refs, 5); len(near) > 0 {
					miss.Candidates = near
				} else if len(refs) > 0 {
					miss.Candidates = refs[:min(5, len(refs))]
				}
			}
			return nil, miss
		}
		if target.kind == "session" {
			agent = target.agent
		}
	}
	if agent == nil || omniImplicit(agent) {
		return nil, omniFailField("unknown_session", "session", "session id, 6+ hex ref or label", "Call list_sessions.")
	}
	if own {
		if f := omniCan(s, scope, agent); f != nil {
			return nil, f
		}
	}
	return agent, nil
}

func omniToolReadSession(s omniScope, a map[string]any) (any, *omniFailure) {
	view := omniArgString(a, "view")
	own := view == "transcript"
	agent, f := omniV8Target(s, omniArgString(a, "session"), own, "read")
	if f != nil {
		return nil, f
	}
	now := time.Now()
	session := omniV8SessionItem(s, agent, now, true)
	session["owner"] = agent.GetString("owner_name")
	id := agent.GetString("session_id")
	limit := omniArgInt(a, "limit", 20)
	if view == "transcript" {
		if agent.GetString("harness") != "pi" {
			return nil, omniFailHint("harness_unsupported", `Transcripts exist for pi sessions only. Use view: "history".`)
		}
		r, err := newCommand(s, "transcript", agent.GetString("device"), id, map[string]any{"session_id": id, "limit": limit, "owner": agent.GetString("owner")}, now, now)
		if err != nil || s.app.Save(r) != nil {
			return nil, omniFail("upstream_unavailable")
		}
		return map[string]any{"session": session, "pending": map[string]any{"await_id": r.Id}}, nil
	}
	cursor := omniArgString(a, "cursor")
	if view != "history" {
		limit, cursor = 5, ""
	}
	history, f := omniSessionHistory(s.app, s.user, id, limit, cursor)
	if f != nil {
		return nil, f
	}
	if view != "history" {
		history = map[string]any{"items": history["items"]}
	}
	history["session"] = session
	return history, nil
}

// A timeout still returns the latest state, for start_session.
func (s omniScope) waitCommand(id string, wait int) (item map[string]any, ready bool) {
	ready = s.waitUntil(wait, func() bool {
		var done bool
		item, done = omniV8AwaitState(s, omniAwaitTarget{id, "command"})
		return done
	})
	return item, ready
}

func omniFollowReadSession(s omniScope, a map[string]any, payload any) any {
	out := asMap(payload)
	id := omniArgString(asMap(out["pending"]), "await_id")
	if id == "" {
		return payload
	}
	wait := omniArgInt(a, "wait_s", 20)
	if item, ready := s.waitCommand(id, wait); ready {
		delete(out, "pending")
		if item["state"] == "failed" {
			out["error"] = item["error"]
		} else {
			out["items"] = item["turns"]
		}
	}
	return out
}

// omniV8Turns keeps the last 20 transcript turns, each cut to 400 characters.
func omniV8Turns(raw any) []map[string]any {
	list, _ := raw.([]any)
	out := []map[string]any{}
	for _, t := range list[max(0, len(list)-20):] {
		turn := asMap(t)
		if turn == nil {
			continue
		}
		out = append(out, map[string]any{"role": turn["role"], "at": turn["at"], "text": omniV8Trunc(fmt.Sprint(turn["text"]), 400)})
	}
	return out
}

// --------------------------------------------------------- start_session

func omniToolStartSession(s omniScope, a map[string]any) (any, *omniFailure) {
	project := omniArgString(a, "project")
	if (omniArgString(a, "cwd") == "") == (project == "") {
		return nil, omniFailField("invalid_request", "project_id", "project id, or cwd instead", "Pass exactly one of project_id or cwd.")
	}
	if project != "" {
		if _, err := projectFind(s.app, project); err != nil {
			return nil, omniProjectMiss(s.app, s.user, project)
		}
	}
	if a["worktree"] == true && project == "" {
		return nil, omniFailField("invalid_request", "worktree", "worktree with project_id", "Worktrees require a mapped project_id, not cwd.")
	}
	origin := omniArgString(a, "origin_session_id")
	if alias := omniArgString(a, "origin_session"); alias != "" {
		if origin != "" && origin != alias {
			return nil, omniFailHint("invalid_request", "Use origin_session_id or supply the same UUID in both origin fields.")
		}
		origin = alias
	}
	if origin != "" {
		if omniOperatorSession(s, origin) == nil {
			return nil, omniFailHint("forbidden", "Pass an origin_session_id UUID of one of your sessions.")
		}
	} else {
		if s.session != "" {
			if _, f := omniSession(s, s.session); f != nil {
				return nil, f
			}
		}
		var f *omniFailure
		if origin, f = omniCallerSession(s); f != nil {
			return nil, f
		}
	}
	args := map[string]any{"harness": "pi"}
	for _, k := range []string{"cwd", "harness", "prompt", "title"} {
		if v, ok := a[k]; ok {
			args[k] = v
		}
	}
	if project != "" {
		args["project_id"] = project
	}
	if a["worktree"] == true {
		args["worktree"] = true
		if branch := omniArgString(a, "branch"); branch != "" {
			args["worktree"] = map[string]any{"branch": branch}
		}
	}
	requestID, previousID, device := s.requestID, "", omniArgString(a, "device")
	if requestID == "" {
		now, call := time.Now(), map[string]any{"args": args, "device": device, "origin": origin}
		requestID, previousID = s.derivedID("session_start", call, now), s.derivedID("session_start", call, now.Add(-time.Minute))
	}
	id, f := omniOpenSession(s, args, device, origin, requestID, previousID)
	if f != nil {
		return nil, f
	}
	started := map[string]any{"command_id": id, "await_id": id, "state": "queued"}
	if task, err := itemByClient(s.app, s.user.Id, sessionTaskPrefix+id); err == nil {
		started["task_id"] = task.Id
	}
	return started, nil
}

// Leave headroom within Agent v0.6.16's 15-second request timeout when wait_s is omitted.
const omniV8StartDefaultWait = 10

func omniFollowStartSession(s omniScope, a map[string]any, payload any) any {
	out := asMap(payload)
	id := omniArgString(out, "command_id")
	wait := omniArgInt(a, "wait_s", omniV8StartDefaultWait)
	if id == "" {
		return payload
	}
	item, _ := s.waitCommand(id, wait)
	if item == nil {
		return payload
	}
	out["state"] = item["state"]
	if sid, ok := item["session_id"].(string); ok {
		out["state"] = "started"
		session, ok := item["session_item"].(map[string]any)
		if !ok {
			session = map[string]any{"ref": omniRef(sid)}
		}
		session["session_id"] = sid
		out["session"] = session
	}
	if e, ok := item["error"]; ok {
		out["error"] = e
	}
	return out
}

// --------------------------------------------------------- steer / stop

func omniToolSteerSession(s omniScope, a map[string]any) (any, *omniFailure) {
	agent, f := omniV8Target(s, omniArgString(a, "session"), true, "speak")
	if f != nil {
		return nil, f
	}
	now := time.Now()
	state := omniSessionStatus(agent, now)
	if state == "closed" {
		return nil, omniFailField("conflict", "session", "", "That session is closed. Start one with start_session.")
	}
	caller, f := omniCallerSession(s)
	if f != nil {
		return nil, f
	}
	source, f := omniSession(s, caller)
	if f != nil {
		return nil, f
	}
	target := agent.GetString("session_id")
	sent, f := omniSend(s, sendInput{from: source, to: target, body: omniArgString(a, "input"), steer: cmp.Or(omniArgString(a, "mode"), "queue"),
		requestID: s.derivedID("session_steer", a, now), private: source.GetBool("hidden")}, &omniTarget{kind: "session", agent: agent})
	if f != nil {
		return nil, f
	}
	return map[string]any{"delivered": true, "id": sent.(map[string]any)["id"], "session": omniRef(target), "state": state}, nil
}

func omniToolStopSession(s omniScope, a map[string]any) (any, *omniFailure) {
	agent, f := omniV8Target(s, omniArgString(a, "session"), true, "close")
	if f != nil {
		return nil, f
	}
	if agent.GetBool("closed") {
		return map[string]any{"closed": true, "already": true, "session": omniRef(agent.GetString("session_id"))}, nil
	}
	if summary := omniArgString(a, "summary"); summary != "" {
		if _, f := omniCreateHandoff(s, agent, summary, agent.GetString("branch"), omniStringList(agent, "paths")); f != nil {
			return nil, f
		}
	}
	id, err := omniCloseSession(s, agent)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	opener := cmp.Or(s.session, omniImplicitSessionID(s.device.Id))
	if err := sessionTaskStopped(s.app, s.user.Id, opener, agent.GetString("session_id")); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return map[string]any{"closed": true, "command_id": id, "session": omniRef(agent.GetString("session_id"))}, nil
}

// ----------------------------------------------------------------- search

var likeEscape = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
var likeUnescape = strings.NewReplacer(`\%`, `%`, `\_`, `_`, `\\`, `\`)

func omniLikeClause(fields []string, terms []string, params dbx.Params) string {
	clauses := []string{}
	for i, t := range terms {
		key := fmt.Sprintf("q%d", i)
		params[key] = t
		ors := []string{}
		for _, f := range fields {
			ors = append(ors, "LOWER("+f+") LIKE {:"+key+"} ESCAPE '\\'")
		}
		clauses = append(clauses, "("+strings.Join(ors, " OR ")+")")
	}
	return strings.Join(clauses, " AND ")
}

func omniSnippet(text string, terms []string) string {
	lower := strings.ToLower(text)
	at := -1
	for _, t := range terms {
		word := likeUnescape.Replace(strings.Trim(t, "%"))
		if i := strings.Index(lower, word); i >= 0 {
			at = i
			break
		}
	}
	if at < 0 {
		return omniV8Trunc(text, 160)
	}
	start := max(0, at-60)
	for start > 0 && !utf8.RuneStart(text[start]) {
		start--
	}
	out := text[start:]
	if start > 0 {
		out = "…" + out
	}
	return omniV8Trunc(strings.ReplaceAll(out, "\n", " "), 160)
}

func omniToolSearch(s omniScope, a map[string]any) (any, *omniFailure) {
	terms := strings.Fields(strings.ToLower(omniArgString(a, "query")))
	for i, term := range terms {
		terms[i] = "%" + likeEscape.Replace(term) + "%"
	}
	if len(terms) == 0 {
		return nil, omniFailField("invalid_request", "query", "text", "Give at least one word.")
	}
	in := cmp.Or(omniArgString(a, "in"), "all")
	limit := omniArgInt(a, "limit", 20)
	project := omniArgString(a, "project")
	since := ""
	if v := omniArgString(a, "since"); v != "" {
		t, _ := time.Parse(time.RFC3339, v)
		since = omniDate(t)
	}
	me := s.user.Id
	hidePrivateRooms := omniHiddenPrivateRoomsSQL("u")
	sources := []struct {
		in, table, at string
		fields        []string
		scope         string
		hit           func(r *core.Record) (kind, text, from string)
	}{
		{"messages", omniItems, "created", []string{"body"},
			"kind = 'message' AND place != '' AND (place = {:group} OR instr(place, {:dm}) > 0) AND (COALESCE(json_extract(data, '$.room_id'), '') = '' OR json_extract(data, '$.room_id') NOT IN (" + hidePrivateRooms + "))",
			func(r *core.Record) (string, string, string) {
				return "chat", r.GetString("body"), itemDataString(r, "author_name")
			}},
		{"messages", omniItems, "created", []string{"body"},
			"kind = 'message' AND place = '' AND json_extract(data, '$.update') IS NULL AND (from_person = {:u} OR to_person = {:u})",
			func(r *core.Record) (string, string, string) {
				return "message", r.GetString("body"), itemDataString(r, "from_name")
			}},
		{"tasks", omniItems, "created", []string{"title", "body", "result"},
			"kind = 'ask' AND CASE WHEN place = 'board' THEN " + boardSeesSQL("project", "u") + " ELSE from_person = {:u} OR to_person = {:u} END",
			func(r *core.Record) (string, string, string) {
				return "task", r.GetString("title") + " — " + r.GetString("body") + " " + itemResult(r), itemDataString(r, "from_name")
			}},
		{"handoffs", omniItems, "created", []string{"body", "json_extract(data, '$.branch')"},
			"kind = 'handoff' AND " + boardSeesSQL("project", "u"),
			func(r *core.Record) (string, string, string) {
				return "handoff", r.GetString("body"), itemDataString(r, "from_name")
			}},
		{"board", omniItems, "created", []string{"title", "body"},
			"kind = 'note' AND " + boardSeesSQL("project", "u"),
			func(r *core.Record) (string, string, string) {
				text := r.GetString("body")
				if title := r.GetString("title"); title != "" {
					text = title + " — " + text
				}
				return "board:" + itemDataString(r, "note"), text, itemDataString(r, "from_name")
			}},
		// A session's note is searched and shown only for its own person.
		{"sessions", "mm_agents", "last_seen", []string{"label", "CASE WHEN owner = {:u} THEN note ELSE '' END", "branch"},
			"harness != 'mcp' AND (hidden = FALSE OR owner = {:u})",
			func(r *core.Record) (string, string, string) {
				return "session", strings.TrimSpace(r.GetString("label") + " " + ownerText(r, me, "note")), r.GetString("owner_name")
			}},
	}
	hits := []map[string]any{}
	for _, src := range sources {
		if in != "all" && in != src.in {
			continue
		}
		p := dbx.Params{"u": me, "group": Tenant(s.app), "dm": ":" + me, "project": project, "since": since}
		// Raw SQL: the filter grammar of records has no LIKE ESCAPE.
		filter := omniLikeClause(src.fields, terms, p) + " AND (" + src.scope + ")"
		if project != "" {
			filter += " AND project = {:project}"
		}
		if since != "" {
			filter += " AND " + src.at + " >= {:since}"
		}
		var rows []*core.Record
		if err := s.app.RecordQuery(src.table).Where(dbx.NewExp(filter, p)).OrderBy(src.at + " DESC").Limit(int64(limit)).All(&rows); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		for _, r := range rows {
			kind, text, from := src.hit(r)
			hit := map[string]any{"kind": kind, "id": r.Id, "at": omniStamp(r.GetDateTime(src.at).Time()), "snippet": omniSnippet(text, terms)}
			if kind == "session" {
				hit["id"] = omniRef(r.GetString("session_id"))
			}
			if project := r.GetString("project"); project != "" {
				hit["project"] = project
			}
			if from != "" {
				hit["from"] = from
			}
			hits = append(hits, hit)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i]["at"].(string) > hits[j]["at"].(string) })
	return map[string]any{"hits": hits[:min(len(hits), limit)], "more": len(hits) > limit}, nil
}

// omniPersonProject is the project of a message or ask to a person: the
// explicit one, "home", or the sender session's; without any, the sender gets
// project_required.
func omniPersonProject(app core.App, sender, recipient, explicit string) (string, *omniFailure) {
	project, home := omniItemProject(explicit, sender)
	if home {
		return omniHomeProject, nil
	}
	if project == "" {
		return "", omniProjectRequired(app, recipient, time.Now())
	}
	return project, nil
}
