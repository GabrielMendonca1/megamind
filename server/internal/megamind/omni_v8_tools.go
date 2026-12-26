package megamind

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// v8 tools: thin compositions over the existing handlers (omni_core.go,
// omni_store.go, omni_operator_commands.go, omni_session_history.go).

func omniRef(session string) string {
	return strings.ReplaceAll(session, "-", "")[:8]
}

func omniV8Detailed(a map[string]any) bool { return omniArgString(a, "response_format") == "detailed" }

func omniV8Trunc(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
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
func omniV8SessionItem(app core.App, r *core.Record, now time.Time, mine, detailed bool) map[string]any {
	item := map[string]any{"ref": omniRef(r.GetString("session_id")), "label": r.GetString("label"), "project": r.GetString("project"),
		"state": omniSessionStatus(r, now), "since": omniV8Ago(r.GetDateTime("status_since").Time(), now)}
	if mine {
		if origin := omniOpenOrigin(app, r.GetString("owner"), r.GetString("session_id")); origin != "" {
			item["origin_session_id"] = origin
		}
		if p := r.GetString("last_prompt"); p != "" {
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
		if a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value}); err == nil {
			return a.GetString("label") + " (" + omniRef(a.GetString("session_id")) + ")"
		}
	}
	return omniAddress(kind, value)
}

func omniV8RequestFrom(r *core.Record) string {
	name := itemDataString(r, "from_name")
	if label := itemDataString(r, "from_label"); label != "" {
		return name + " / " + label
	}
	return name
}

var omniTerminalRequest = []string{"done", "failed", "cancelled", "declined", "expired"}

// ---------------------------------------------------------------- status

func omniV8Status(s omniScope, a map[string]any) (any, *omniFailure) {
	var out map[string]any
	var failure *omniFailure
	switch omniArgString(a, "scope") {
	case "project":
		project := omniArgString(a, "project_id")
		if project == "" {
			f := omniFailHint("invalid_request", `Add project_id, or use scope "me".`)
			f.Field, f.Expected = "project_id", "project id (see projects)"
			return nil, f
		}
		out, failure = omniV8StatusProject(s, project, omniV8Detailed(a))
	case "company":
		out, failure = omniV8StatusCompany(s, omniV8Detailed(a))
	default:
		out, failure = omniV8StatusMe(s, omniArgString(a, "session_id"), omniV8Detailed(a))
	}
	if failure != nil {
		return nil, failure
	}
	out["company"] = Name(s.app)
	return out, nil
}

// Status only looks up bindings; it never creates an implicit session or
// refreshes presence. An explicit binding can identify a hidden session.
func omniV8StatusSession(s omniScope, id string, now time.Time) (string, *omniFailure) {
	if id != "" {
		r, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": id})
		if errors.Is(err, sql.ErrNoRows) {
			return "", omniLookupMiss(s.app, "caller_session", id)
		}
		if err != nil {
			return "", omniFail("upstream_unavailable")
		}
		if r.GetString("owner") != s.user.Id || r.GetString("device") != s.device.Id {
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

func omniV8StatusMe(s omniScope, sessionID string, detailed bool) (map[string]any, *omniFailure) {
	now := time.Now()
	caller, f := omniV8StatusSession(s, sessionID, now)
	if f != nil {
		return nil, f
	}
	sessions := []map[string]any{}
	appOnline := false
	for _, r := range omniRecentSessions(s.app, s.user.Id, now) {
		if omniChatIsDesktop(r) {
			appOnline = appOnline || now.Sub(r.GetDateTime("last_seen").Time()) <= omniActiveWindow
			continue
		}
		if !omniV8Listable(r) {
			continue
		}
		sessions = append(sessions, omniV8SessionItem(s.app, r, now, true, detailed))
	}
	unread, _ := omniV8Unread(s)
	asks := []map[string]any{}
	// The task of one of their sessions is not for the person to answer.
	open, err := s.app.FindRecordsByFilter(omniItems, "kind = 'ask' && to_person = {:u} && client_id !~ 'open:%' && (state = 'open' || state = 'accepted' || state = 'in_progress')", "-created", 10, 0, dbx.Params{"u": s.user.Id})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	for _, r := range open {
		item := map[string]any{"id": r.Id, "from": omniV8RequestFrom(r), "title": r.GetString("title"), "state": itemWireState(itemAsk, r.GetString("state")), "at": omniV8Ago(r.GetDateTime("created").Time(), now)}
		if p := r.GetString("project"); p != "" {
			item["project"] = p
		}
		asks = append(asks, item)
	}
	delegations := []map[string]any{}
	outbox, err := s.app.FindRecordsByFilter(omniItems, "kind = 'ask' && from_person = {:u} && (state = 'open' || state = 'accepted' || state = 'in_progress' || updated >= {:since})", "-created", 10, 0,
		dbx.Params{"u": s.user.Id, "since": omniDate(now.Add(-48 * time.Hour))})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	for _, r := range outbox {
		if r.GetString("place") == boardPlace && !boardSees(s.app, r, s.user.Id) {
			continue
		}
		item := map[string]any{"id": r.Id, "to": omniV8RequestTo(s.app, r), "title": r.GetString("title"), "state": itemWireState(itemAsk, r.GetString("state"))}
		if res := r.GetString("result"); res != "" {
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
	err := s.app.DB().NewQuery(`SELECT COUNT(*) FROM items m WHERE m.kind = 'message' AND m.place = '' AND json_extract(m.data, '$.update') IS NULL
    AND m.expires_at > {:now} AND ` + itemUnreadSQL("m") + ` AND
    (` + itemPersonAddressed("m") + ` AND m.to_person = {:u} OR m.to_session IN (SELECT session_id FROM mm_agents
      WHERE owner = {:u} AND (last_seen >= {:resume} OR harness = 'desktop')))`).
		Bind(dbx.Params{"u": s.user.Id, "now": omniDate(now), "resume": omniDate(now.Add(-omniEndedRerouteAfter))}).Row(&n)
	return n, err
}

func omniV8StatusProject(s omniScope, project string, detailed bool) (map[string]any, *omniFailure) {
	now := time.Now()
	record, err := s.app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": project})
	if err != nil || !omniRoomVisible(record, s.user.Id) {
		return nil, omniV8ProjectMiss(s, project)
	}
	info := map[string]any{"id": project, "title": record.GetString("title"), "status": record.GetString("status")}
	if priority, ok := omniProjectPriority(s.app, project); ok {
		info["priority"] = priority
	}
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
		handle := handles[owner]
		if handle == "" {
			handle = r.GetString("owner_name")
		}
		byHandle[handle] = append(byHandle[handle], omniV8SessionItem(s.app, r, now, owner == s.user.Id, detailed))
	}
	people := []map[string]any{}
	for handle, sessions := range byHandle {
		people = append(people, map[string]any{"handle": handle, "sessions": sessions})
	}
	sort.Slice(people, func(i, j int) bool { return people[i]["handle"].(string) < people[j]["handle"].(string) })
	claims := omniClaimsOf(s.app, "project = {:v}", project, now, s.user.Id)
	out := map[string]any{"project": info, "people": people, "board": omniBoardEntries(s.app, project, 20, now), "claims": claims}
	if overlaps := omniClaimOverlaps(claims); len(overlaps) > 0 {
		out["overlaps"] = overlaps
	}
	return out, nil
}

func omniV8StatusCompany(s omniScope, detailed bool) (map[string]any, *omniFailure) {
	now := time.Now()
	people := []map[string]any{}
	directory := omniChatDirectoryUsers(s.app)
	handles := omniChatHandleIndex(s.app, directory)
	sessionsByOwner := omniRecentSessionsByOwner(s.app, now)
	for _, user := range directory {
		sessions := []map[string]any{}
		appOnline := false
		for _, r := range sessionsByOwner[user.Id] {
			if omniChatIsDesktop(r) {
				appOnline = appOnline || now.Sub(r.GetDateTime("last_seen").Time()) <= omniActiveWindow
				continue
			}
			if !omniV8Listable(r) || (r.GetBool("hidden") && user.Id != s.user.Id) {
				continue
			}
			sessions = append(sessions, omniV8SessionItem(s.app, r, now, user.Id == s.user.Id, detailed))
		}
		handle := handles[user.Id]
		if handle == "" {
			handle = omniOwnerName(user)
		}
		people = append(people, map[string]any{"handle": handle, "name": omniOwnerName(user), "app_online": appOnline, "sessions": sessions})
	}
	sort.Slice(people, func(i, j int) bool { return people[i]["handle"].(string) < people[j]["handle"].(string) })
	return map[string]any{"people": people}, nil
}

func omniV8ProjectMiss(s omniScope, project string) *omniFailure {
	f := omniFailHint("not_found", "Call list_projects for the ids.")
	f.Message = "No project " + project + "."
	f.Field, f.Expected = "project_id", "project id (see projects)"
	keys := []string{}
	if rs, err := s.app.FindAllRecords("mm_projects"); err == nil {
		for _, r := range rs {
			if omniRoomVisible(r, s.user.Id) {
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

func omniV8Projects(s omniScope, a map[string]any) (any, *omniFailure) {
	now := time.Now()
	if project := omniArgString(a, "project_id"); project != "" {
		record, err := s.app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": project})
		if err != nil || !omniRoomVisible(record, s.user.Id) {
			return nil, omniV8ProjectMiss(s, project)
		}
		info := map[string]any{"id": project, "title": record.GetString("title"), "status": record.GetString("status"), "repos": omniStringList(record, "repos")}
		if priority, ok := omniProjectPriority(s.app, project); ok {
			info["priority"] = priority
		}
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
	limit := omniArgInt(a, "limit", 20)
	params := dbx.Params{}
	filter := "hidden != true && " + omniRoomListFilter(s.user.Id, params)
	if cursor := omniArgString(a, "cursor"); cursor != "" {
		filter += " && key > {:cursor}"
		params["cursor"] = cursor
	}
	records, err := s.app.FindRecordsByFilter("mm_projects", filter, "key", limit+1, 0, params)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	var next any
	if len(records) > limit {
		records = records[:limit]
		next = records[len(records)-1].GetString("key")
	}
	mapped := omniMappedDevices(s, now)
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		key := r.GetString("key")
		item := map[string]any{"id": key, "title": r.GetString("title")}
		if st := r.GetString("status"); st != "" {
			item["status"] = st
		}
		if priority, ok := omniProjectPriority(s.app, key); ok {
			item["priority"] = priority["title"]
			if blocked, ok := priority["blocked"].([]string); ok && len(blocked) > 0 {
				item["blocked"] = len(blocked)
			}
		}
		if len(mapped[key]) > 0 {
			item["on_my_devices"] = len(mapped[key])
		}
		if omniV8Detailed(a) {
			item["repos"] = omniStringList(r, "repos")
			item["devices"] = mapped[key]
		}
		items = append(items, item)
	}
	return map[string]any{"items": items, "next_cursor": next}, nil
}

// ----------------------------------------------------------------- inbox

func omniV8Inbox(s omniScope, a map[string]any) (any, *omniFailure) {
	session, f := omniCallerSession(s, a)
	if f != nil {
		return nil, f
	}
	read := map[string]any{"session_id": session}
	for _, k := range []string{"with", "cursor", "since", "limit", "kinds"} {
		if v, ok := a[k]; ok {
			read[k] = v
		}
	}
	if _, ok := read["cursor"]; !ok && read["with"] == nil {
		read["cursor"] = "" // confirmed delivery: the page is acknowledged by the next cursor
	}
	if f := omniCheckArgs("read", read); f != nil {
		return nil, f
	}
	if with := omniArgString(a, "with"); with != "" {
		if _, f := omniResolveToRead(s, with); f != nil {
			return nil, omniV8AddressMiss(s, "with", with, f)
		}
	}
	return omniToolRead(s, read)
}

// ------------------------------------------------------------ send/reply

func omniV8Send(s omniScope, a map[string]any) (any, *omniFailure) {
	if boardAddress(omniArgString(a, "to")) || teamAddress(s.app, omniArgString(a, "to")) != "" || boardReplyTo(s.app, omniArgString(a, "reply_to")) != "" {
		return boardToolMessage(s, a)
	}
	session, f := omniCallerSession(s, a)
	if f != nil {
		return nil, f
	}
	send := map[string]any{"session_id": session}
	for _, k := range []string{"to", "body", "reply_to", "ask", "request_id", "human", "hold_when_offline", "attachments", "attachment_ids"} {
		if v, ok := a[k]; ok {
			send[k] = v
		}
	}
	if send["request_id"] == nil {
		send["request_id"] = omniDerivedRequestID(s.device.Id, "send", a, time.Now())
	}
	target, f := omniResolve(s, omniArgString(a, "to"))
	if f != nil {
		return nil, omniV8AddressMiss(s, "to", omniArgString(a, "to"), f)
	}
	if ask, ok := a["ask"].(map[string]any); ok && target.kind == "person" {
		if f := omniPersonProjectArg(s, session, target.user.Id, a, send); f != nil {
			return nil, f
		}
		// A v8 ask to a person is a tracked request (the legacy name keeps its
		// auto-approved approval shape).
		create := map[string]any{"from_session": session, "to": "actor:pb:" + target.user.Id, "title": ask["title"], "body": a["body"], "request_id": send["request_id"]}
		if project, ok := send["project_id"].(string); ok && project != "" && project != omniHomeProject {
			create["project_id"] = project
		}
		if ttl, ok := ask["ttl_hours"]; ok {
			create["ttl_hours"] = ttl
		}
		if f := omniSecretScan(create, nil); f != nil {
			return nil, f
		}
		out, f := omniRequestCreate(s, create, "actor:pb:"+target.user.Id)
		if f != nil {
			return nil, f
		}
		item, _ := out.(map[string]any)
		item["kind"] = "request"
		return item, nil
	}
	if target.kind == "person" {
		// A person without an open session still gets the message when back.
		send["hold_when_offline"] = true
		if f := omniPersonProjectArg(s, session, target.user.Id, a, send); f != nil {
			return nil, f
		}
	}
	return omniToolSend(s, send)
}

func omniV8Reply(s omniScope, a map[string]any) (any, *omniFailure) {
	session, f := omniCallerSession(s, a)
	if f != nil {
		return nil, f
	}
	reply := map[string]any{"session_id": session}
	for _, k := range []string{"id", "status", "result", "session_end"} {
		if v, ok := a[k]; ok {
			reply[k] = v
		}
	}
	return omniToolReply(s, reply)
}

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
		if d, ok := f.Detail.(map[string]any); ok {
			refs := []string{}
			if list, ok := d["candidates"].([]map[string]any); ok {
				for _, c := range list {
					refs = append(refs, omniRef(c["session_id"].(string))+" "+fmt.Sprint(c["label"])+" @"+fmt.Sprint(c["owner"]))
				}
			}
			out.Candidates = refs
		}
		return out
	}
	options := []string{"#" + Tenant(s.app)}
	for handle := range omniChatHandleSet(s.app) {
		options = append(options, "@"+handle)
	}
	for _, r := range omniAddressCandidates(s.app, now) {
		if omniV8Listable(r) {
			options = append(options, r.GetString("label"))
		}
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

func omniChatHandleSet(app core.App) map[string]bool {
	out := map[string]bool{}
	for _, handle := range omniChatHandleIndex(app, omniChatDirectoryUsers(app)) {
		if handle != "" {
			out[handle] = true
		}
	}
	return out
}

// --------------------------------------------------------------- delegate

// omniV8Recipient resolves the v8 `to` of delegate into a
// delegate_task address and the project it implies.
func omniV8Recipient(s omniScope, field, to string) (address, project string, f *omniFailure) {
	now := time.Now()
	if strings.HasPrefix(to, "project:") {
		project = strings.TrimPrefix(to, "project:")
		if !omniID.MatchString(project) {
			f := omniFailHint("invalid_request", "Use project:<id>, e.g. project:mainframe.")
			f.Field, f.Expected = field, "project:<id>"
			return "", "", f
		}
		if _, err := s.app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": project}); err != nil {
			miss := omniV8ProjectMiss(s, project)
			miss.Field = field
			return "", "", miss
		}
		// Your live session in that project takes it; otherwise it goes to
		// your inbox for the project (an App or mm with auto-open starts one).
		var best *core.Record
		for _, r := range omniRecentSessions(s.app, s.user.Id, now) {
			if !omniV8Listable(r) || r.GetString("project") != project || omniSessionStatus(r, now) == "closed" {
				continue
			}
			if best == nil || omniSessionStatus(r, now) == "idle" && omniSessionStatus(best, now) != "idle" {
				best = r
			}
		}
		if best != nil {
			return best.GetString("session_id"), project, nil
		}
		return "actor:pb:" + s.user.Id, project, nil
	}
	target, rf := omniResolve(s, to)
	if rf != nil {
		return "", "", omniV8AddressMiss(s, field, to, rf)
	}
	switch target.kind {
	case "person":
		return "actor:pb:" + target.user.Id, "", nil
	case "session":
		return target.agent.GetString("session_id"), "", nil
	case "device":
		return "device:" + target.deviceID, "", nil
	}
	bad := omniFailHint("invalid_request", "Delegate to a session, @handle or project:<id>, not a channel.")
	bad.Field, bad.Expected = field, "session ref, @handle or project:<id>"
	return "", "", bad
}

func omniV8Delegate(s omniScope, a map[string]any) (any, *omniFailure) {
	session, f := omniCallerSession(s, a)
	if f != nil {
		return nil, f
	}
	if requestID := omniArgString(a, "request_id"); requestID != "" {
		// A retry is the same request even when its address no longer
		// resolves (a handle renamed, a session gone): replay before lookup.
		if r, err := itemByClient(s.app, s.user.Id, itemClient(session, requestID)); err == nil && r.GetString("kind") == itemAsk {
			if !omniAwaitable(s, r) {
				return nil, boardMiss(s.app, r.Id)
			}
			return omniV8RequestState(s.app, r, s.user.Id), nil
		}
	}
	if boardAddress(omniArgString(a, "to")) || teamAddress(s.app, omniArgString(a, "to")) != "" {
		return boardToolDelegate(s, a)
	}
	to, project, f := omniV8Recipient(s, "to", omniArgString(a, "to"))
	if f != nil {
		return nil, f
	}
	if p := omniArgString(a, "project_id"); p != "" {
		project = p
	}
	if strings.HasPrefix(to, "actor:pb:") {
		// A task for a person names its project (or the person's home).
		caller, _ := omniSession(s, session)
		sender := ""
		if caller != nil {
			sender = caller.GetString("project")
		}
		resolved, home := omniItemProject(project, sender)
		if resolved == "" && !home {
			return nil, omniProjectRequired(s.app, strings.TrimPrefix(to, "actor:pb:"), time.Now())
		}
		project = resolved
	}
	requestID := omniArgString(a, "request_id")
	if requestID == "" {
		requestID = omniDerivedRequestID(s.device.Id, "delegate", a, time.Now())
	}
	args := map[string]any{"from_session": session, "to": to, "title": a["title"], "body": a["body"], "request_id": requestID}
	if project != "" {
		args["project_id"] = project
	}
	if ttl, ok := a["ttl_hours"]; ok {
		args["ttl_hours"] = ttl
	}
	if f := omniSecretScan(args, nil); f != nil {
		return nil, f
	}
	out, f := omniRequestCreate(s, args, to)
	if f != nil {
		return nil, f
	}
	item, _ := out.(map[string]any)
	id, _ := item["id"].(string)
	r, err := itemFindKind(s.app, id, itemAsk)
	if err != nil {
		return map[string]any{"id": id, "state": "sent"}, nil
	}
	return omniV8RequestState(s.app, r, s.user.Id), nil
}

// omniV8DelegateFollow holds an old delegate call (wait_s) until its task is
// finished. The current tools split that in two: delegate_task, then wait_for.
func omniV8DelegateFollow(s omniScope, a map[string]any, payload any) any {
	out, _ := payload.(map[string]any)
	id, _ := out["id"].(string)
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
	out := map[string]any{"id": r.Id, "state": itemWireState(itemAsk, r.GetString("state")), "to": omniV8RequestTo(app, r), "title": r.GetString("title")}
	if res := r.GetString("result"); res != "" {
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

func omniV8Await(s omniScope, a map[string]any) (any, *omniFailure) {
	after := time.Now()
	ids := omniArgStrings(a, "ids")
	if len(ids) == 0 && a["inbox"] != true {
		f := omniFailHint("invalid_request", `Pass ids from delegate_task, send_message (ask), start_session or steer_session.`)
		f.Field, f.Expected = "ids", "array of record ids"
		return nil, f
	}
	targets := []omniAwaitTarget{}
	for _, id := range ids {
		if r, err := itemFindKind(s.app, id, itemAsk); err == nil && omniAwaitable(s, r) {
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
		if r, err := itemFindKind(s.app, id, itemMessage); err == nil && itemDataString(r, "steer_mode") != "" &&
			r.GetString("from_person") == s.user.Id && itemDataString(r, "steer_sender_device") == s.device.Id {
			targets = append(targets, omniAwaitTarget{id, "steer"})
			continue
		}
		f := omniFailHint("not_found", "Use an id returned by delegate_task, send_message (ask), start_session, read_session or steer_session.")
		f.Message = "No delegation, command or steer " + id + " of yours."
		f.Field, f.Expected = "ids", "ids of your delegations, asks, commands or steers"
		return nil, f
	}
	out := map[string]any{"targets": targets}
	if a["inbox"] == true {
		id, f := omniCallerSession(s, a)
		if f != nil {
			return nil, f
		}
		agent, f := omniSession(s, id)
		if f != nil {
			return nil, f
		}
		if since := omniArgString(a, "since"); since != "" {
			after, _ = time.Parse(time.RFC3339, since) // already validated
		}
		out["inbox_agent"] = agent
		out["inbox_after"] = omniDate(after)
	}
	return out, nil
}

func omniV8AwaitFollow(s omniScope, a map[string]any, payload any) any {
	plan := payload.(map[string]any)
	targets, _ := plan["targets"].([]omniAwaitTarget)
	agent, inbox := plan["inbox_agent"].(*core.Record)
	var probe func() bool
	if inbox {
		probe = omniV8InboxProbe(s, agent, plan["inbox_after"].(string))
	}
	var newInbox bool
	var ready, pendingSteers []map[string]any
	var pending []string
	check := func() bool {
		pendingSteers = nil
		ready, pending = []map[string]any{}, []string{}
		for _, t := range targets {
			item, done := omniV8AwaitState(s, t)
			if done {
				ready = append(ready, item)
			} else {
				pending = append(pending, t.id)
				if t.kind == "steer" {
					pendingSteers = append(pendingSteers, item)
				}
			}
		}
		if inbox {
			newInbox = probe()
		}
		return len(ready) > 0 || newInbox
	}
	timeout := omniArgInt(a, "timeout_s", 25)
	s.waitUntil(timeout, check)
	out := map[string]any{"ready": ready, "pending": pending}
	if len(pendingSteers) > 0 {
		out["pending_steers"] = pendingSteers
	}
	if inbox {
		out["inbox"], _ = omniV8Unread(s)
		out["inbox_new"] = newInbox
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
	if f := (*omniFailure)(nil); errors.As(err, &f) && f.Code == "forbidden" {
		if kind == "" {
			kind = "command"
		}
		return map[string]any{"id": t.id, "kind": kind, "state": "forbidden"}, true
	}
	if err != nil {
		return nil, false // not readable now: the next probe retries
	}
	// Later reads in this probe act as the caller re-read with the command.
	s.user, s.device = view.user, view.device
	r, status, result := view.record, view.status, view.result
	item := map[string]any{"id": t.id, "kind": r.GetString("kind"), "state": status}
	if session := r.GetString("session_id"); session != "" {
		item["session"] = omniRef(session)
		item["session_id"] = session
	}
	if code, ok := result["error_code"]; ok {
		item["error"] = code
	}
	done := status == "done" || status == "failed"
	if r.GetString("kind") == "open" {
		// An open is ready once its session said hello (or it failed).
		sid := r.GetString("session_id")
		done = sid != "" || status == "failed"
		if sid != "" {
			if agent := omniOperatorSession(s, sid); agent != nil {
				item["session_item"] = omniV8SessionItem(s.app, agent, time.Now(), true, false)
			}
		}
	}
	if r.GetString("kind") == "transcript" && done {
		// omniReadCommand committed the retention stamp, or dropped the
		// transcript once it expired.
		if transcript, ok := result["transcript"]; ok {
			item["turns"] = omniV8Turns(transcript, 20)
		}
	}
	return item, done
}

// ---------------------------------------------------------- read_session

// omniV8Target resolves a session argument; own restricts it to the caller's
// sessions (control and transcripts).
func omniV8Target(s omniScope, value string, own bool, scope string) (*core.Record, *omniFailure) {
	value = strings.TrimSpace(value)
	var agent *core.Record
	if omniUUID.MatchString(strings.ToLower(value)) {
		if r, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": strings.ToLower(value)}); err == nil && (!r.GetBool("hidden") || r.GetString("owner") == s.user.Id) {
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
		f := omniFailHint("unknown_session", "Call list_sessions.")
		f.Field, f.Expected = "session", "session id, 6+ hex ref or label"
		return nil, f
	}
	if own {
		if f := omniCan(s, scope, agent); f != nil {
			return nil, f
		}
	}
	return agent, nil
}

func omniV8SessionRead(s omniScope, a map[string]any) (any, *omniFailure) {
	view := omniArgString(a, "view")
	if view == "" {
		view = "summary"
	}
	own := view == "transcript"
	agent, f := omniV8Target(s, omniArgString(a, "session"), own, "read")
	if f != nil {
		return nil, f
	}
	now := time.Now()
	mine := agent.GetString("owner") == s.user.Id
	session := omniV8SessionItem(s.app, agent, now, mine, true)
	session["owner"] = agent.GetString("owner_name")
	switch view {
	case "transcript":
		if agent.GetString("harness") != "pi" {
			return nil, omniFailHint("harness_unsupported", `Transcripts exist for pi sessions only. Use view: "history".`)
		}
		out, f := omniOperatorCommand(s, "session_transcript", map[string]any{"session_id": agent.GetString("session_id"), "limit": float64(omniArgInt(a, "limit", 20))})
		if f != nil {
			return nil, f
		}
		return map[string]any{"session": session, "pending": map[string]any{"await_id": out.(map[string]any)["command_id"]}}, nil
	case "history":
		limit := omniArgInt(a, "limit", 20)
		history, f := omniSessionHistory(s.app, s.user, agent.GetString("session_id"), limit, omniArgString(a, "cursor"))
		if f != nil {
			return nil, f
		}
		history["session"] = session
		return history, nil
	}
	history, f := omniSessionHistory(s.app, s.user, agent.GetString("session_id"), 5, "")
	if f != nil {
		return nil, f
	}
	return map[string]any{"session": session, "items": history["items"]}, nil
}

func omniV8SessionReadFollow(s omniScope, a map[string]any, payload any) any {
	out, _ := payload.(map[string]any)
	pending, _ := out["pending"].(map[string]any)
	id, _ := pending["await_id"].(string)
	if id == "" {
		return payload
	}
	wait := omniArgInt(a, "wait_s", 20)
	var item map[string]any
	if s.waitUntil(wait, func() bool {
		var done bool
		item, done = omniV8AwaitState(s, omniAwaitTarget{id, "command"})
		return done
	}) {
		delete(out, "pending")
		if item["state"] == "failed" {
			out["error"] = item["error"]
		} else {
			out["items"] = item["turns"]
		}
	}
	return out
}

// omniV8Turns keeps the last n transcript turns, each cut to 400 characters.
func omniV8Turns(raw any, n int) []map[string]any {
	list, _ := raw.([]any)
	if len(list) > n {
		list = list[len(list)-n:]
	}
	out := []map[string]any{}
	for _, t := range list {
		turn, _ := t.(map[string]any)
		if turn == nil {
			continue
		}
		out = append(out, map[string]any{"role": turn["role"], "at": turn["at"], "text": omniV8Trunc(fmt.Sprint(turn["text"]), 400)})
	}
	return out
}

// --------------------------------------------------------- start_session

func omniV8SessionStart(s omniScope, a map[string]any) (any, *omniFailure) {
	if (omniArgString(a, "cwd") == "") == (omniArgString(a, "project_id") == "") {
		f := omniFailHint("invalid_request", "Pass exactly one of project_id or cwd.")
		f.Field, f.Expected = "project_id", "project id, or cwd instead"
		return nil, f
	}
	if p := omniArgString(a, "project_id"); p != "" {
		if _, err := s.app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": p}); err != nil {
			return nil, omniV8ProjectMiss(s, p)
		}
	}
	if a["worktree"] != nil && omniArgString(a, "project_id") == "" {
		f := omniFailHint("invalid_request", "Worktrees require a mapped project_id, not cwd.")
		f.Field, f.Expected = "worktree", "worktree with project_id"
		return nil, f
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
		if caller := omniArgString(a, "session_id"); caller != "" {
			if _, f := omniSession(s, caller); f != nil {
				return nil, f
			}
		}
		var f *omniFailure
		origin, f = omniCallerSession(s, a)
		if f != nil {
			return nil, f
		}
	}
	args := map[string]any{"harness": "pi", "origin_session_id": origin}
	for _, k := range []string{"project_id", "cwd", "harness", "device", "prompt", "title", "worktree"} {
		if v, ok := a[k]; ok {
			args[k] = v
		}
	}
	requestID := omniArgString(a, "request_id")
	if requestID == "" {
		now := time.Now()
		requestID = omniDerivedRequestID(s.device.Id, "session_start", args, now)
		previous := omniDerivedRequestID(s.device.Id, "session_start", args, now.Add(-time.Minute))
		args["previous_request_id"] = previous
	}
	args["request_id"] = requestID
	out, f := omniOperatorCommand(s, "session_open", args)
	if f != nil {
		if f.Code == "invalid_request" {
			if d, ok := f.Detail.(map[string]any); ok && d["reason"] == "project_not_mapped" {
				f.Field = "project_id"
				f.Hint = "Map the project to a folder in the Megamind app (or mm map), or pass cwd."
				f.Expected = "a project mapped on one of your online desktops (see projects detailed)"
			}
		}
		return nil, f
	}
	id, _ := out.(map[string]any)["command_id"].(string)
	started := map[string]any{"command_id": id, "await_id": id, "state": "queued"}
	if task, err := itemByClient(s.app, s.user.Id, sessionTaskPrefix+id); err == nil {
		started["task_id"] = task.Id
	}
	return started, nil
}

// Leave headroom within Agent v0.6.16's 15-second request timeout when wait_s is omitted.
const omniV8StartDefaultWait = 10

func omniV8SessionStartFollow(s omniScope, a map[string]any, payload any) any {
	out, _ := payload.(map[string]any)
	id, _ := out["command_id"].(string)
	wait := omniArgInt(a, "wait_s", omniV8StartDefaultWait)
	if id == "" {
		return payload
	}
	var item map[string]any
	s.waitUntil(wait, func() bool {
		var done bool
		item, done = omniV8AwaitState(s, omniAwaitTarget{id, "command"})
		return done
	})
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

func omniV8SessionSteer(s omniScope, a map[string]any) (any, *omniFailure) {
	agent, f := omniV8Target(s, omniArgString(a, "session"), true, "speak")
	if f != nil {
		return nil, f
	}
	now := time.Now()
	if omniSessionStatus(agent, now) == "closed" {
		f := omniFailHint("conflict", "That session is closed. Start one with start_session.")
		f.Field = "session"
		return nil, f
	}
	caller, f := omniCallerSession(s, a)
	if f != nil {
		return nil, f
	}
	send := map[string]any{"session_id": caller, "to": agent.GetString("session_id"), "body": a["input"],
		"request_id": omniDerivedRequestID(s.device.Id, "session_steer", a, now)}
	if a["session_id"] != nil {
		source, f := omniSession(s, caller)
		if f != nil {
			return nil, f
		}
		if source.GetBool("hidden") {
			// Keep the legacy send checks and use the existing v7 projection
			// to keep the Personal pane's session and device off the wire.
			if f := omniSecretScan(send, nil); f != nil {
				return nil, f
			}
			s.stamp = &itemStamp{privateOrigin: caller}
		}
	}
	s.steerMode = omniArgString(a, "mode")
	if s.steerMode == "" {
		s.steerMode = "queue"
	}
	out, f := omniToolSend(s, send)
	if f != nil {
		return nil, f
	}
	item, _ := out.(map[string]any)
	return map[string]any{"delivered": true, "id": item["id"], "session": omniRef(agent.GetString("session_id")), "state": omniSessionStatus(agent, now)}, nil
}

func omniV8SessionStop(s omniScope, a map[string]any) (any, *omniFailure) {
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
	out, f := omniOperatorCommand(s, "session_close", map[string]any{"session_id": agent.GetString("session_id")})
	if f != nil {
		return nil, f
	}
	opener := omniArgString(a, "session_id")
	if opener == "" {
		opener = omniImplicitSessionID(s.device.Id)
	}
	if err := s.app.RunInTransaction(func(tx core.App) error {
		return sessionTaskStopped(tx, s.user.Id, opener, agent.GetString("session_id"))
	}); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return map[string]any{"closed": true, "command_id": out.(map[string]any)["command_id"], "session": omniRef(agent.GetString("session_id"))}, nil
}

// ---------------------------------------------------------------- handoff

// ----------------------------------------------------------------- search

func omniLikeTerms(query string) []string {
	terms := []string{}
	for _, w := range strings.Fields(strings.ToLower(query)) {
		w = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(w)
		if w != "" {
			terms = append(terms, "%"+w+"%")
		}
	}
	return terms
}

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
		word := strings.Trim(t, "%")
		word = strings.NewReplacer(`\%`, `%`, `\_`, `_`, `\\`, `\`).Replace(word)
		if i := strings.Index(lower, word); i >= 0 {
			at = i
			break
		}
	}
	if at < 0 {
		return omniV8Trunc(text, 160)
	}
	start := max(0, at-60)
	for start > 0 && !utf8RuneStart(text[start]) {
		start--
	}
	out := text[start:]
	if start > 0 {
		out = "…" + out
	}
	return omniV8Trunc(strings.ReplaceAll(out, "\n", " "), 160)
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

func omniV8Search(s omniScope, a map[string]any) (any, *omniFailure) {
	terms := omniLikeTerms(omniArgString(a, "query"))
	if len(terms) == 0 {
		f := omniFailHint("invalid_request", "Give at least one word.")
		f.Field, f.Expected = "query", "text"
		return nil, f
	}
	in := omniArgString(a, "in")
	if in == "" {
		in = "all"
	}
	limit := omniArgInt(a, "limit", 20)
	project := omniArgString(a, "project_id")
	since := ""
	if v := omniArgString(a, "since"); v != "" {
		t, _ := time.Parse(time.RFC3339, v)
		since = omniDate(t)
	}
	hits := []map[string]any{}
	add := func(kind, id string, at time.Time, text, project, from string) {
		hit := map[string]any{"kind": kind, "id": id, "at": omniStamp(at), "snippet": omniSnippet(text, terms)}
		if project != "" {
			hit["project"] = project
		}
		if from != "" {
			hit["from"] = from
		}
		hits = append(hits, hit)
	}
	run := func(collection, filter, field string, params dbx.Params, each func(r *core.Record)) *omniFailure {
		if project != "" {
			filter += " && project = {:project}"
			params["project"] = project
		}
		if since != "" {
			filter += " && " + field + " >= {:since}"
			params["since"] = since
		}
		rs, err := s.app.FindRecordsByFilter(collection, filter, "-"+field, limit, 0, params)
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		for _, r := range rs {
			each(r)
		}
		return nil
	}
	// The record filter grammar has no LIKE ESCAPE; match with raw SQL ids.
	ids := func(table string, fields []string, scope string, params dbx.Params) []string {
		clause := omniLikeClause(fields, terms, params)
		var out []string
		_ = s.app.DB().NewQuery("SELECT id FROM " + table + " WHERE " + clause + " AND (" + scope + ") LIMIT 500").Bind(params).Column(&out)
		return out
	}
	idFilter := func(list []string, params dbx.Params) string {
		if len(list) == 0 {
			return "id = ''"
		}
		keys := []string{}
		for i, id := range list {
			k := fmt.Sprintf("id%d", i)
			params[k] = id
			keys = append(keys, "id = {:"+k+"}")
		}
		return "(" + strings.Join(keys, " || ") + ")"
	}
	me := s.user.Id
	hidePrivateRooms := omniHiddenPrivateRoomsSQL("u")
	if in == "all" || in == "messages" {
		params := dbx.Params{"u": me, "group": Tenant(s.app), "dm": ":" + me}
		list := ids("items", []string{"body"}, "kind = 'message' AND place != '' AND (place = {:group} OR instr(place, {:dm}) > 0) AND (COALESCE(json_extract(data, '$.room_id'), '') = '' OR json_extract(data, '$.room_id') NOT IN ("+hidePrivateRooms+"))", params)
		p2 := dbx.Params{}
		if f := run(omniItems, idFilter(list, p2), "created", p2, func(r *core.Record) {
			add("chat", r.Id, r.GetDateTime("created").Time(), r.GetString("body"), r.GetString("project"), itemDataString(r, "author_name"))
		}); f != nil {
			return nil, f
		}
		params = dbx.Params{"u": me}
		list = ids("items", []string{"body"}, "kind = 'message' AND place = '' AND json_extract(data, '$.update') IS NULL AND (from_person = {:u} OR to_person = {:u})", params)
		p2 = dbx.Params{}
		if f := run(omniItems, idFilter(list, p2), "created", p2, func(r *core.Record) {
			add("message", r.Id, r.GetDateTime("created").Time(), r.GetString("body"), r.GetString("project"), itemDataString(r, "from_name"))
		}); f != nil {
			return nil, f
		}
	}
	if in == "all" || in == "tasks" {
		params := dbx.Params{"u": me}
		list := ids("items", []string{"title", "body", "result"}, "kind = 'ask' AND CASE WHEN place = 'board' THEN "+boardSeesSQL("project", "u")+" ELSE from_person = {:u} OR to_person = {:u} END", params)
		p2 := dbx.Params{}
		if f := run(omniItems, idFilter(list, p2), "created", p2, func(r *core.Record) {
			add("task", r.Id, r.GetDateTime("created").Time(), r.GetString("title")+" — "+r.GetString("body")+" "+r.GetString("result"), r.GetString("project"), itemDataString(r, "from_name"))
		}); f != nil {
			return nil, f
		}
	}
	if in == "all" || in == "handoffs" {
		params := dbx.Params{"u": me}
		list := ids("items", []string{"body", "json_extract(data, '$.branch')"}, "kind = 'handoff' AND (project = '' OR project NOT IN ("+hidePrivateRooms+"))", params)
		p2 := dbx.Params{}
		if f := run(omniItems, idFilter(list, p2), "created", p2, func(r *core.Record) {
			add("handoff", r.Id, r.GetDateTime("created").Time(), r.GetString("body"), r.GetString("project"), itemDataString(r, "from_name"))
		}); f != nil {
			return nil, f
		}
	}
	if in == "all" || in == "board" {
		params := dbx.Params{"u": me}
		list := ids("items", []string{"title", "body"}, "kind = 'note' AND (project = '' OR project NOT IN ("+hidePrivateRooms+"))", params)
		p2 := dbx.Params{}
		if f := run(omniItems, idFilter(list, p2), "created", p2, func(r *core.Record) {
			text := r.GetString("body")
			if title := r.GetString("title"); title != "" {
				text = title + " — " + text
			}
			add("board:"+itemDataString(r, "note"), r.Id, r.GetDateTime("created").Time(), text, r.GetString("project"), itemDataString(r, "from_name"))
		}); f != nil {
			return nil, f
		}
	}
	if in == "all" || in == "sessions" {
		params := dbx.Params{"u": me}
		list := ids("mm_agents", []string{"label", "note", "branch"}, "harness != 'mcp' AND (hidden = FALSE OR owner = {:u})", params)
		p2 := dbx.Params{}
		if f := run("mm_agents", idFilter(list, p2), "last_seen", p2, func(r *core.Record) {
			add("session", omniRef(r.GetString("session_id")), r.GetDateTime("last_seen").Time(), r.GetString("label")+" "+r.GetString("note"), r.GetString("project"), r.GetString("owner_name"))
		}); f != nil {
			return nil, f
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i]["at"].(string) > hits[j]["at"].(string) })
	more := len(hits) > limit
	if more {
		hits = hits[:limit]
	}
	return map[string]any{"hits": hits, "more": more}, nil
}

// omniPersonProjectArg resolves the project of a message or ask to a person
// (R2: the explicit project_id, "home", or the sender session's project) into
// send["project_id"]; without any, the sender gets project_required.
func omniPersonProjectArg(s omniScope, session, recipient string, a, send map[string]any) *omniFailure {
	if omniArgString(a, "reply_to") != "" {
		return nil // a reply follows its thread
	}
	sender := ""
	if agent, f := omniSession(s, session); f == nil && s.device.GetString("source") != "oauth" {
		sender = agent.GetString("project")
	}
	project, home := omniItemProject(omniArgString(a, "project_id"), sender)
	if project == "" && !home {
		return omniProjectRequired(s.app, recipient, time.Now())
	}
	if home {
		send["project_id"] = omniHomeProject
	} else {
		send["project_id"] = project
	}
	return nil
}
