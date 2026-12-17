package megamind

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Local implementation of the Megamind tool surface. Every tool runs against
// the PB collections created by internal/migrations/omni_megamind.go; there is
// no upstream service. Authorship always comes from the authenticated
// principal (device + owner), never from the arguments.
const (
	omniActiveWindow = 120 * time.Second // "active" agent, and the overlap window
	omniIdleWindow   = 10 * time.Minute  // a session that declared itself idle but is still wakeable
	omniRecentWindow = time.Hour         // agents older than this vanish from list_agents
	omniMessageTTL   = 7 * 24 * time.Hour
	omniApprovalTTL  = 24 * time.Hour
	omniRequestTTL   = 24 * time.Hour // default when ttl_hours is omitted
	omniQueueLimit   = 100            // undelivered messages per destination
	// Quantity caps, all answered with rate_limited: a misbehaving (or stolen)
	// device cannot fill the collections with records nobody asked for.
	omniOpenRequestLimit  = 100 // open requests (sent/accepted/in_progress) per destination
	omniPendingApprovals  = 50  // pending approvals per session
	omniHandoffsPerDay    = 200 // handoffs per session per rolling day
	omniMCPRequestsPerMin = 120 // MCP calls per device per minute
	omniInboxPageSize     = 50
	omniOverlapPaths      = 20
	omniAckBatch          = 50
	omniListLimit         = 100
	// Preview of the prompt the human last typed: truncated by the client and
	// again here, never logged.
	omniLastPromptRunes = 140
)

// omniScope is the authenticated principal of a device MCP call.
type omniScope struct {
	app       core.App
	user      *core.Record
	device    *core.Record
	guestPass *core.Record
	v7        *omniV7Metadata
	// Set only by session_steer, never by legacy send arguments.
	steerMode string
	// guard is set when a non-Pi runtime (the ARCA MCP proxy for Claude Code
	// or Codex) sent omniV7GuardHeader: it attests the local intake, turn
	// origin and tool gate that a v7 declaration requires. A model talking to
	// this endpoint directly cannot set transport headers.
	guard bool
	// done is closed when the MCP request is cancelled (await, wait_s).
	done        <-chan struct{}
	waitLimited *bool
	// tool is the MCP tool name of the call (audit and derived keys).
	tool string
	// after collects writes that must survive the call's own failure (the
	// overlap notice of a refused claim); the gateway runs them after the
	// call's transaction, with the base app.
	after *[]func(core.App)
}

// The web UI cannot read other users' records, so every collection stores the
// display name of its owner. PB auto-generates usernames like "users056246",
// so the email local-part is the readable identity.
func omniOwnerName(user *core.Record) string {
	if user == nil {
		return ""
	}
	if handle := omniChatExplicitHandle(user); handle != "" {
		return handle
	}
	return omniOwnerFallback(user)
}

func omniOwnerFallback(user *core.Record) string {
	email := user.GetString("email")
	if i := strings.Index(email, "@"); i > 0 {
		return email[:i]
	}
	if email != "" {
		return email
	}
	return strings.TrimSpace(user.GetString("username"))
}

// JSON list fields come back as types.JSONRaw; round-trip them into []string.
func omniStringList(r *core.Record, field string) []string {
	out := []string{}
	b, err := json.Marshal(r.Get(field))
	if err != nil {
		return out
	}
	var parsed []string
	if json.Unmarshal(b, &parsed) == nil && parsed != nil {
		out = parsed
	}
	return out
}

// omniTruncateRunes cuts a string to at most n runes, on a rune boundary.
func omniTruncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

func omniArgString(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}
func omniArgStrings(args map[string]any, key string) []string {
	list, ok := args[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
func omniArgInt(args map[string]any, key string, fallback int) int {
	n, ok := args[key].(float64)
	if !ok {
		return fallback
	}
	return int(n)
}

// Paths are compared across sessions: trim, drop duplicates and sort so the
// intersection is stable regardless of the order git reported them.
func omniCleanPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, duplicated := seen[p]; duplicated {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
func omniIntersect(a, b []string) []string {
	set := make(map[string]struct{}, len(a))
	for _, s := range a {
		set[s] = struct{}{}
	}
	out := []string{}
	for _, s := range b {
		if _, ok := set[s]; ok {
			out = append(out, s)
		}
	}
	return out
}

// Addresses: a session uuid, device:<id> or actor:pb:<user id>.
func omniParseAddress(to string) (string, string, bool) {
	switch {
	case omniUUID.MatchString(to):
		return "session", to, true
	case omniDeviceAddress.MatchString(to):
		return "device", strings.TrimPrefix(to, "device:"), true
	case omniActorAddress.MatchString(to):
		return "actor", strings.TrimPrefix(to, "actor:pb:"), true
	}
	return "", "", false
}
func omniAddress(kind, value string) string {
	switch kind {
	case "device":
		return "device:" + value
	case "actor":
		return "actor:pb:" + value
	}
	return value
}

// omniAddressed reports whether (kind,value) reaches the given session.
func omniAddressed(kind, value, sessionID, deviceID, ownerID string) bool {
	switch kind {
	case "session":
		return value == sessionID
	case "device":
		return value == deviceID
	case "actor":
		return value != "" && value == ownerID
	}
	return false
}

func omniItemAddressed(r *core.Record, session, device, owner, project string) bool {
	return omniAddressed(r.GetString("to_kind"), r.GetString("to_value"), session, device, owner) &&
		(r.GetString("to_kind") == "session" || r.GetString("project") == "" || r.GetString("project") == project)
}

func omniInboxFilter(sessionID, deviceID, ownerID, project string) (string, dbx.Params) {
	return "(to_kind = 'session' && to_value = {:session}) || ((project = '' || project = {:project}) && ((to_kind = 'device' && to_value = {:device}) || (to_kind = 'actor' && to_value = {:owner})))",
		dbx.Params{"session": sessionID, "device": deviceID, "owner": ownerID, "project": project}
}

// omniTargetDevices resolves a destination to the devices that must be woken
// up by the SSE stream.
func omniTargetDevices(app core.App, kind, value string) []string {
	switch kind {
	case "device":
		return []string{value}
	case "session":
		agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value})
		if err != nil {
			return nil
		}
		return []string{agent.GetString("device")}
	case "actor":
		devices, err := app.FindRecordsByFilter("mm_devices", "owner = {:o}", "-created_at", 20, 0, dbx.Params{"o": value})
		if err != nil {
			return nil
		}
		ids := make([]string, 0, len(devices))
		for _, d := range devices {
			if omniDeviceStatus(d) == "active" {
				ids = append(ids, d.Id)
			}
		}
		return ids
	}
	return nil
}

// omniSession loads the caller's own agent record and refreshes its presence.
func omniSession(s omniScope, sessionID string) (*core.Record, *omniFailure) {
	agent, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionID})
	if err != nil {
		return nil, omniLookupMiss("caller_session", sessionID)
	}
	if agent.GetString("device") != s.device.Id || agent.GetString("owner") != s.user.Id {
		return nil, omniFail("forbidden")
	}
	now := time.Now()
	if now.Sub(agent.GetDateTime("last_seen").Time()) > 30*time.Second {
		_, _ = s.app.DB().NewQuery("UPDATE mm_agents SET last_seen = {:now} WHERE id = {:id}").
			Bind(dbx.Params{"now": omniDate(now), "id": agent.Id}).Execute()
		agent.Set("last_seen", now)
	}
	return agent, nil
}

// omniDestination validates the resolved destination but reports only the
// original input on a miss.
func omniDestination(app core.App, kind, value, input string) *omniFailure {
	switch kind {
	case "session":
		agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return omniFail("upstream_unavailable")
		}
		if err != nil || agent.GetBool("hidden") {
			return omniLookupMiss(kind, input)
		}
	case "device":
		device, err := app.FindRecordById("mm_devices", value)
		if err != nil || omniDeviceStatus(device) != "active" {
			return omniLookupMiss(kind, input)
		}
	case "actor":
		if _, f := omniCurrentUser(app, value); f != nil {
			return omniLookupMiss(kind, input)
		}
	}
	return nil
}

// omniAgentStatus is the presence of one session. A session that declared
// itself idle is not working (so it is never "active"), but it is still at the
// keyboard for ten minutes: the chat can wake it. Records without the field —
// old sessions and clients that never send it — read false and keep the
// original two-state behaviour.
func omniAgentStatus(r *core.Record, now time.Time) string {
	age := now.Sub(r.GetDateTime("last_seen").Time())
	if r.GetBool("idle") {
		if age <= omniIdleWindow {
			return "idle"
		}
		return "recent"
	}
	if age <= omniActiveWindow {
		return "active"
	}
	return "recent"
}

func omniAgentItem(r *core.Record, now time.Time) map[string]any {
	return map[string]any{
		"session_id": r.GetString("session_id"), "project_id": r.GetString("project"),
		"harness": r.GetString("harness"), "label": r.GetString("label"), "note": r.GetString("note"),
		"branch": r.GetString("branch"), "paths": omniStringList(r, "paths"),
		"owner_id": r.GetString("owner"), "owner_name": r.GetString("owner_name"),
		"device_id": r.GetString("device"), "device_label": r.GetString("device_label"),
		"registered_at": omniStamp(r.GetDateTime("registered_at").Time()),
		"last_seen":     omniStamp(r.GetDateTime("last_seen").Time()),
		"idle":          r.GetBool("idle"), "status": omniAgentStatus(r, now),
		"cwd": r.GetString("cwd"), "status_since": omniStatusSince(r),
		"last_prompt": r.GetString("last_prompt"), "last_prompt_at": omniLastPromptAt(r),
	}
}

// Legacy sessions have no transition instant until they change state.
func omniNullableStamp(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return omniStamp(at)
}

func omniStatusSince(r *core.Record) any {
	at := r.GetDateTime("status_since").Time()
	if at.IsZero() {
		return nil
	}
	// PocketBase persists dates at millisecond precision. Match that precision
	// even for the first response, before the record is loaded again.
	return at.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
}

// omniLastPromptAt is the instant of the stored preview, or nil when the
// session never published one.
func omniLastPromptAt(r *core.Record) any {
	at := r.GetDateTime("last_prompt_at").Time()
	if at.IsZero() {
		return nil
	}
	return omniStamp(at)
}
func omniRequestItem(app core.App, r *core.Record, viewer string) map[string]any {
	result := r.GetString("result")
	item := omniWithSender(map[string]any{
		"id": r.Id, "request_id": r.GetString("request_id"), "title": r.GetString("title"), "body": r.GetString("body"),
		"status": r.GetString("status"), "result": result, "project_id": r.GetString("project"),
		"from_session": omniVisibleRequestSession(app, r.GetString("from_session"), viewer), "from_device": r.GetString("from_device"),
		"from_owner": r.GetString("from_owner"), "from_owner_name": r.GetString("from_owner_name"),
		"from_label": r.GetString("from_label"),
		"to":         omniAddress(r.GetString("to_kind"), r.GetString("to_value")), "to_kind": r.GetString("to_kind"),
		"handled_by_session": omniVisibleRequestSession(app, r.GetString("handled_by_session"), viewer),
		"to_owner":           r.GetString("to_owner"),
		"handled_by":         r.GetString("handled_by"),
		"handled_by_name":    r.GetString("handled_by_name"),
		"created_at":         omniStamp(r.GetDateTime("created").Time()),
		"updated_at":         omniStamp(r.GetDateTime("updated_at").Time()),
		"expires_at":         omniStamp(r.GetDateTime("expires_at").Time()),
	}, r.GetString("from_owner"), r.GetString("from_via"))
	owner, via := r.GetString("result_owner_id"), r.GetString("result_via")
	if result != "" && omniKnownSender(owner, via) {
		item["result_owner_id"], item["result_via"] = owner, via
	}
	if spaceID := r.GetString("space_id"); spaceID != "" {
		item["space_id"] = spaceID
	}
	if role := r.GetString("from_role"); role != "" {
		item["from_role"] = role
	}
	return omniDirectAttachmentItems(item, r)
}

// omniDispatch executes one allowlisted tool. Arguments were already validated
// by omniValidateArgs, so only cross-record rules are checked here.
func omniDispatch(s omniScope, name string, args map[string]any) (any, *omniFailure) {
	if v := args["v7"]; v != nil && (name == "read" || name == "who" || name == "reply") {
		return omniV7CollabTool(s, name, v)
	}
	if isSpaceTool(name) {
		return omniSpaceTool(s, name, args)
	}
	switch name {
	case "session_open", "session_close", "session_transcript", "operator_command_status":
		return omniOperatorCommand(s, name, args)
	case "attachment_upload":
		return omniOperatorUpload(s, args)
	case "command_result":
		return omniToolCommandResult(s, args)
	case "can":
		return omniToolCan(s, args)
	case "priorities_list":
		return omniPrioritiesList(s.app)
	case "time_report":
		return omniToolTimeReport(s, args)
	case "projects_list":
		return omniToolProjectsList(s, args)
	case "register_agent":
		return omniToolRegisterAgent(s, args)
	case "list_agents":
		return omniToolListAgents(s, args)
	case "send_message":
		if f := omniV7Scan(args, nil); f != nil {
			return nil, f
		}
		return omniSendMessage(s, args, omniArgString(args, "to"))
	case "request_create":
		if f := omniV7Scan(args, nil); f != nil {
			return nil, f
		}
		return omniRequestCreate(s, args, omniArgString(args, "to"))
	case "request_update":
		return omniToolRequestUpdate(s, args)
	case "requests_list":
		return omniToolRequestsList(s, args)
	case "approval_request":
		if f := omniV7Scan(args, nil); f != nil {
			return nil, f
		}
		return omniToolApprovalRequest(s, args)
	case "inbox":
		return omniToolInbox(s, args)
	case "acknowledge":
		return omniToolAcknowledge(s, args)
	case "handoff":
		if f := omniV7Scan(args, nil); f != nil {
			return nil, f
		}
		return omniToolHandoff(s, args)
	case "chat_post":
		return omniToolChatPost(s, args)
	case "chat_read":
		return omniToolChatRead(s, args)
	case "chat_members":
		return omniToolChatMembers(s, args)
	case "hello":
		return omniToolHello(s, args)
	case "who":
		return omniToolWho(s, args)
	case "send":
		return omniToolSend(s, args)
	case "read":
		return omniToolRead(s, args)
	case "reply":
		return omniToolReply(s, args)
	case "bye":
		return omniToolBye(s, args)
	case "space_work":
		return omniToolSpaceWork(s, args)
	case "space_work_list":
		return omniToolSpaceWorkList(s, args)
	}
	return nil, omniFail("not_found")
}

func omniToolProjectsList(s omniScope, args map[string]any) (any, *omniFailure) {
	limit := omniArgInt(args, "limit", omniListLimit)
	cursor := omniArgString(args, "cursor")
	params := dbx.Params{}
	filter := omniRoomListFilter(s.user.Id, params)
	if cursor != "" {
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
	mapped := omniMappedDevices(s, time.Now())
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		devices := mapped[r.GetString("key")]
		if devices == nil {
			devices = []map[string]any{}
		}
		source := r.GetString("source")
		if source == "" {
			source = "github"
		}
		repos := omniStringList(r, "repos")
		repoKeys := make([]string, 0, len(repos))
		for _, repo := range repos {
			if key, ok := omniNormalizeRepoKey(repo); ok {
				repoKeys = append(repoKeys, key)
			}
		}

		item := map[string]any{
			"id": r.GetString("key"), "title": r.GetString("title"), "status": r.GetString("status"),
			"repos": repos, "source": source, "repo_keys": repoKeys, "synced_at": omniStamp(r.GetDateTime("synced_at").Time()),
			"devices": devices,
		}
		if r.GetBool("hidden") {
			item["hidden"] = true
		}
		items = append(items, item)
	}
	return map[string]any{"items": items, "next_cursor": next}, nil
}

// omniMappedDevices: for each project, the caller's own online desktops that
// map it to a local folder and can open a session there by project_id.
func omniMappedDevices(s omniScope, now time.Time) map[string][]map[string]any {
	out := map[string][]map[string]any{}
	seen := map[string]bool{}
	labels := map[string]string{}
	for _, agent := range omniRecentSessions(s.app, s.user.Id, now) {
		device := agent.GetString("device")
		if !directoryDesktopPresence(agent, now) || seen[device] {
			continue
		}
		seen[device] = true
		opens := slices.Contains(omniStringList(agent, "desktop_features"), omniOpenProjectFeature)
		for _, project := range omniStringList(agent, "desktop_projects") {
			out[project] = append(out[project], map[string]any{"id": device, "label": omniSessionDeviceLabel(s.app, labels, device), "open": opens})
		}
	}
	return out
}

func omniToolRegisterAgent(s omniScope, args map[string]any) (any, *omniFailure) {
	if f := omniV7Scan(args, nil); f != nil {
		return nil, f
	}
	sessionID := omniArgString(args, "session_id")

	now := time.Now()
	paths := omniCleanPaths(omniArgStrings(args, "paths"))
	agent, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": sessionID})
	isNew := errors.Is(err, sql.ErrNoRows)
	if err != nil && !isNew {
		return nil, omniFail("upstream_unavailable")
	}
	if !isNew && (agent.GetString("device") != s.device.Id || agent.GetString("owner") != s.user.Id) {
		return nil, omniFail("forbidden") // do not inspect a foreign session's hidden state
	}
	var existing *core.Record
	if !isNew {
		existing = agent
	}
	spaceID, spaceWarning, f := spaceLinkHello(s, existing, args)
	if f != nil {
		return nil, f
	}
	if args["hidden"] == true {
		mode, e := omniRouting(s.app)
		if e != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if mode != omniRoutingV7 || !omniV7Env("hidden_sessions") || args["agent_protocol"] != "v7" || !omniV7Runtime(s, omniArgString(args, "harness")) || !isNew && !agent.GetBool("hidden") {
			return nil, omniFail("invalid_request")
		}
	}

	if err != nil {
		col, err := s.app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		agent = core.NewRecord(col)
		agent.Set("session_id", sessionID)
		agent.Set("registered_at", now)
		agent.Set("status_since", now)
	}
	agent.Set("device", s.device.Id)
	agent.Set("owner", s.user.Id)
	agent.Set("owner_name", omniOwnerName(s.user))
	agent.Set("device_label", s.device.GetString("label"))
	agent.Set("project", omniArgString(args, "project_id"))
	if target := omniArgString(args, "directory_spawn_target"); target != "" {
		agent.Set("directory_spawn_target", target)
	}
	agent.Set("harness", omniArgString(args, "harness"))
	// Feature omission on a fresh hello is an explicit downgrade.
	agent.Set("desktop_features", args["features"])
	agent.Set("desktop_projects", args["mapped_projects"])
	agent.Set("label", omniArgString(args, "label"))
	if _, ok := args["note"]; ok {
		agent.Set("note", strings.TrimSpace(omniArgString(args, "note")))
	}
	if _, ok := args["branch"]; ok {
		agent.Set("branch", strings.TrimSpace(omniArgString(args, "branch")))
	}
	if _, ok := args["paths"]; ok {
		agent.Set("paths", paths)
	} else {
		paths = omniStringList(agent, "paths")
	}
	if _, ok := args["cwd"]; ok {
		agent.Set("cwd", strings.TrimSpace(omniArgString(args, "cwd")))
	}
	if idle, ok := args["idle"].(bool); ok {
		if idle != agent.GetBool("idle") {
			agent.Set("status_since", now)
		}
		agent.Set("idle", idle)
	}
	if agent.GetBool("closed") {
		agent.Set("status_since", now)
	}
	// A heartbeat that does not mention the prompt keeps the stored preview; an
	// explicit empty string clears it. The value is never logged.
	if _, ok := args["last_prompt"]; ok {
		prompt := omniTruncateRunes(strings.TrimSpace(omniArgString(args, "last_prompt")), omniLastPromptRunes)
		agent.Set("last_prompt", prompt)
		if prompt == "" {
			agent.Set("last_prompt_at", "")
		} else {
			agent.Set("last_prompt_at", now)
		}
	}
	if omniArgString(args, "agent_protocol") != "" || omniArgString(args, "repo_key") != "" {
		mode, err := omniRouting(s.app)
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if mode != omniRoutingV7 || !omniV7Runtime(s, agent.GetString("harness")) || args["agent_protocol"] != "v7" {
			return nil, omniFail("invalid_request")
		}
	}
	agent.Set("agent_protocol", omniArgString(args, "agent_protocol"))
	agent.Set("repo_key", omniArgString(args, "repo_key"))
	latest := agent.GetDateTime("last_input_at").Time()
	if latest.After(now) {
		// A heartbeat alone is not human input. Clear invalid stored values
		// even when this client does not report last_input_at.
		agent.Set("last_input_at", "")
		latest = time.Time{}
	}
	if at, ok := args["last_input_at"].(string); ok {
		parsed, _ := time.Parse(time.RFC3339, at)
		if incoming := inputAtOrNow(parsed, now); incoming.After(latest) {
			agent.Set("last_input_at", incoming)
		}
	}
	if pin, ok := args["inbox_pin"].(bool); ok {
		if pin && !agent.GetBool("inbox_pin") {
			agent.Set("inbox_pinned_at", now)
		}
		agent.Set("inbox_pin", pin)
	}
	if args["pid"] != nil || args["pid_birth"] != nil {
		if args["pid"] == nil || args["pid_birth"] == nil {
			return nil, omniFail("invalid_request")
		}
		birth, _ := time.Parse(time.RFC3339, omniArgString(args, "pid_birth"))
		agent.Set("pid", args["pid"])
		agent.Set("pid_birth", birth)
	}
	// Omission clears it: a client that does not report itself (Mark, older Agent) shows as unknown.
	agent.Set("client", omniArgString(args, "client"))
	if args["hidden"] == true {
		agent.Set("hidden", true)
	}
	if task, ok := args["active_task"]; ok {
		agent.Set("active_task", task)
	}
	if spaceID != "" {
		agent.Set("space", spaceID)
	} else if spaceSessionsEnabled() && !isNew {
		// Membership is re-checked on every hello; a revoked member's work goes.
		spaceRevalidate(s, agent)
	}
	// The session is back, whatever `bye` said; a close in flight keeps it closed.
	closing, err := omniPendingClose(s.app, sessionID, now)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	agent.Set("closed", closing != nil && !isNew)
	agent.Set("last_seen", now)
	// A heartbeat may have loaded this row before a concurrent Space join
	// or work update. Do not write back a stale link or snapshot.
	if !isNew && spaceSessionsEnabled() {
		agent.IgnoreUnchangedFields(true)
	}
	if err := omniSavePersonPresence(s.app, agent, now); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if !omniChatIsDesktop(agent) && omniStrictAddressing() {
		// Items waiting for an heir in this session's project move to it now.
		omniRehome(s.app, agent.GetString("owner"), now)
	}
	// Overlaps: any active agent of the same project whose paths intersect,
	// on any branch. same_branch tells the caller how urgent it is.
	// An idle peer is not editing anything, so it is not an overlap.
	overlaps := []map[string]any{}
	if project := agent.GetString("project"); !omniUnscopedProject(project) {
		peers, err := s.app.FindRecordsByFilter("mm_agents", "project = {:p} && session_id != {:s} && last_seen >= {:since} && idle != true && hidden = false", "-last_seen", omniListLimit, 0,
			dbx.Params{"p": project, "s": sessionID, "since": omniDate(now.Add(-omniActiveWindow))})
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		for _, peer := range peers {
			shared := omniAreaIntersect(paths, omniStringList(peer, "paths"))
			if len(shared) == 0 {
				continue
			}
			if len(shared) > omniOverlapPaths {
				shared = shared[:omniOverlapPaths]
			}
			overlaps = append(overlaps, map[string]any{
				"session_id": peer.GetString("session_id"), "label": peer.GetString("label"),
				"owner_name": peer.GetString("owner_name"), "branch": peer.GetString("branch"),
				"same_branch": peer.GetString("branch") != "" && peer.GetString("branch") == agent.GetString("branch"),
				"paths":       shared,
			})
		}
	}
	item := omniAgentItem(agent, now)
	if agent.GetString("agent_protocol") == "v7" {
		item["agent_protocol"] = "v7"
		if repo := agent.GetString("repo_key"); repo != "" {
			item["repo_key"] = repo
		}
		if agent.GetBool("hidden") {
			item["hidden"] = true
		}
	}
	item["overlaps"] = overlaps
	if spaceSessionsEnabled() {
		if space := agent.GetString("space"); space != "" {
			item["space_id"] = space
			if spaceWarning != "" {
				item["space_warning"] = spaceWarning
			}
		}
	}
	return item, nil
}

func omniToolListAgents(s omniScope, args map[string]any) (any, *omniFailure) {
	now := time.Now()
	filter, params := "last_seen >= {:since} && harness != 'mcp' && (hidden = false || owner = {:owner})", dbx.Params{"owner": s.user.Id, "since": omniDate(now.Add(-omniRecentWindow))}
	if project := omniArgString(args, "project_id"); project != "" {
		filter += " && project = {:p}"
		params["p"] = project
	}
	records, err := s.app.FindRecordsByFilter("mm_agents", filter, "-last_seen", omniListLimit, 0, params)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		items = append(items, omniAgentItem(r, now))
	}
	return map[string]any{"items": items, "next_cursor": nil}, nil
}

func omniSendMessage(s omniScope, args map[string]any, to string) (any, *omniFailure) {
	return omniSendMessageFiles(s, args, to, nil)
}

func omniSendMessageFiles(s omniScope, args map[string]any, to string, attachments []*omniChatAttachment) (any, *omniFailure) {
	var out any
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		var f *omniFailure
		out, f = omniSendMessageFilesTx(s, args, to, attachments)
		if f != nil {
			return f
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return out, nil
}

func omniSendMessageFilesTx(s omniScope, args map[string]any, to string, attachments []*omniChatAttachment) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "from_session"))
	if f != nil {
		return nil, f
	}
	if agent.GetBool("hidden") && (s.v7 == nil || s.v7.privateOrigin != agent.GetString("session_id")) {
		return nil, omniFail("forbidden")
	}
	requestID := omniArgString(args, "request_id")
	now := time.Now()
	if replay, ok := omniReplay(s, "mm_messages", "from_session", agent.GetString("session_id"), requestID, func(r *core.Record) map[string]any {
		return omniMessageItem(s.app, r, s.user.Id)
	}); ok {
		return replay, nil
	}
	reply := omniArgString(args, "reply_to")
	var parent *core.Record
	if s.v7 != nil {
		parent = s.v7.replyParent
	} else if reply != "" {
		parent = omniLegacyReplyParent(s.app, reply)
		if parent == nil {
			return nil, omniFail("not_found")
		}
		if parent.Collection().Name == "mm_messages" && !omniOwnPersonalThread(s, parent) {
			if parent.GetString("to_kind") == "actor" || !omniItemAddressed(parent, agent.GetString("session_id"), s.device.Id, s.user.Id, agent.GetString("project")) {
				if f := omniRequireDirectReplyReceipt(s, agent, parent); f != nil {
					return nil, f
				}
			}
		}
	}
	var kind, value string
	waitsForHeir := false
	if parent != nil {
		if !omniReplyParticipant(s, parent) {
			return nil, omniFail("not_found")
		}
		kind, value, f = omniReplyDestination(parent, agent)
		if f != nil {
			return nil, f
		}
		if kind == "session" && s.steerMode == "" {
			// A reply to a session that has ended goes to its heir: the
			// owner's live session in the same project (omniSessionDestination).
			if !omniStrictAddressing() {
				// Without strict addressing: to the ended session's owner.
				if owner := omniEndedSessionOwner(s.app, value, now); owner != "" {
					kind, value = "actor", owner
				}
			} else {
				heir, dead, err := omniSessionDestination(s.app, value, now)
				if err != nil {
					return nil, omniFail("upstream_unavailable")
				}
				value, waitsForHeir = heir, dead
			}
		}
		if _, f := omniCurrentUser(s.app, parent.GetString("from_owner")); f != nil {
			return nil, omniFail("not_found")
		}
	} else {
		var ok bool
		kind, value, ok = omniParseAddress(to)
		if !ok || (kind == "session" && value == agent.GetString("session_id")) {
			return nil, omniFail("invalid_request")
		}
		if f := omniDestination(s.app, kind, value, omniArgString(args, "to")); f != nil {
			return nil, f
		}
		if kind == "session" {
			if owner, f := omniClosedSessionOwner(s, value); f != nil {
				return nil, f
			} else if owner != "" && s.steerMode != "" {
				return nil, omniFailHint("conflict", "That session is closed. Start one with session_start.")
			} else if owner != "" && !omniStrictAddressing() {
				kind, value = "actor", owner
			}
			if s.steerMode == "" && kind == "session" {
				// Exactly that session; once it has ended, its heir in the
				// same project (omniSessionDestination). Never the person's
				// other sessions.
				heir, dead, err := omniSessionDestination(s.app, value, now)
				if err != nil {
					return nil, omniFail("upstream_unavailable")
				}
				value, waitsForHeir = heir, dead
			}
		}
	}
	queued, err := s.app.CountRecords("mm_messages", dbx.HashExp{"to_kind": kind, "to_value": value, "acked_at": ""})
	if err == nil && queued >= omniQueueLimit {
		return nil, omniFail("rate_limited")
	}
	col, err := s.app.FindCollectionByNameOrId("mm_messages")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	project := omniArgString(args, "project_id")
	if project == "" && s.device.GetString("source") != "oauth" {
		// An OAuth client's own session (the broker) has no project of its
		// work; without project_id its items have no project context.
		project = agent.GetString("project")
	}
	message := core.NewRecord(col)
	message.Set("from_session", agent.GetString("session_id"))
	message.Set("from_device", s.device.Id)
	message.Set("from_owner", s.user.Id)
	message.Set("from_via", omniSenderVia(s.device))
	message.Set("from_owner_name", omniOwnerName(s.user))
	message.Set("from_label", agent.GetString("label"))
	message.Set("to_kind", kind)
	message.Set("to_value", value)
	if s.v7 != nil {
		project = s.v7.room
		if s.v7.privateOrigin != "" {
			message.Set("private_session", s.v7.privateOrigin)
			message.Set("from_label", "")
			message.Set("from_device", "")
		}
	}
	message.Set("project", project)
	message.Set("body", omniArgString(args, "body"))
	message.Set("request_id", requestID)
	if parent != nil && parent.Collection().Name == "mm_requests" {
		message.Set("reply_to", parent.Id)
	}
	message.Set("expires_at", now.Add(omniMessageTTL))
	if kind == "session" {
		if a, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value}); err == nil && omniOAuthPresence(s.app, a) {
			// The Duet broker reads what it awaits; the rest expires in a day.
			message.Set("expires_at", now.Add(omniOAuthSessionTTL))
		}
	}
	if len(attachments) > 0 {
		message.Set("to_owner", omniOwnerOfAddress(s.app, kind, value))
	}
	if s.steerMode != "" {
		message.Set("steer_mode", s.steerMode)
		message.Set("steer_sender_device", s.device.Id)
	}
	omniStoreV7Metadata(message, s.v7)
	if parent != nil && message.GetString("thread_id") == "" {
		message.Set("thread_id", omniReplyThread(parent))
	}
	omniStoreDirectAttachments(message, attachments)
	if kind == "actor" {
		if f := omniAdmitPersonItem(s.app, value, message); f != nil {
			return nil, f
		}
	}
	if err := s.app.Save(message); err != nil {
		// Concurrent replay of the same (from_session, request_id) loses the
		// unique index race; the contract still promises the replay.
		if replay, ok := omniReplay(s, "mm_messages", "from_session", agent.GetString("session_id"), requestID, func(r *core.Record) map[string]any {
			return omniMessageItem(s.app, r, s.user.Id)
		}); ok {
			return replay, nil
		}
		return nil, omniFail("upstream_unavailable")
	}
	if waitsForHeir {
		// No live session of the owner in that project: ask their desktop to
		// open one there; on hello the item moves to it (omniRehome).
		if dead, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": value}); err == nil && !dead.GetBool("hidden") {
			if _, _, err := directoryQueueInboxOpenFor(s.app, dead.GetString("owner"), dead.GetString("project"), "Megamind", message.Id, now); err != nil {
				return nil, omniFail("upstream_unavailable")
			}
		}
	}
	if parent != nil && parent.Collection().Name == "mm_requests" && parent.GetString("board_state") == "" &&
		omniRequestRecipient(s.app, parent) == s.user.Id && omniReplyMayAnswer(parent, agent, s.device.Id, s.user.Id) &&
		!slices.Contains(omniTerminalRequest, parent.GetString("status")) {
		failure := omniRequestTransition(s.app, parent, "done", message.GetString("body"), omniRequestHandler{
			session: agent.GetString("session_id"), via: "session", senderOwner: s.user.Id, senderVia: omniSenderVia(s.device),
			actorSession: !omniChatIsDesktop(agent) && parent.GetString("to_kind") == "actor", threadedAnswer: true,
		})
		// An expired request can still have a conversation, but not a new result.
		if failure != nil && failure.Code != "conflict" {
			return nil, failure
		}
	}
	item := omniMessageItem(s.app, message, s.user.Id)
	item["replayed"] = false
	return item, nil
}

func omniReplyThread(parent *core.Record) string {
	if thread := parent.GetString("thread_id"); thread != "" {
		return thread
	}
	return omniTypedMessageID(parent)
}

func omniReplyParticipant(s omniScope, parent *core.Record) bool {
	if parent.Collection().Name == "mm_chat_messages" {
		_, f := omniV7ChatReplyTarget(s, parent)
		return f == nil
	}
	from := parent.GetString("from_owner")
	var recipient string
	if parent.Collection().Name == "mm_requests" {
		recipient = omniRequestRecipient(s.app, parent)
	} else {
		recipient = omniOwnerOfAddress(s.app, parent.GetString("to_kind"), parent.GetString("to_value"))
	}
	return from != "" && recipient != "" && (s.user.Id == from || s.user.Id == recipient)
}

// Only a missing origin uses the actor mailbox. Presence is not routing
// authority for a reply, and an explicit self-reply cannot fall back to election.
func omniReplyDestination(parent, agent *core.Record) (kind, value string, f *omniFailure) {
	if origin := parent.GetString("from_session"); origin != "" {
		if origin == agent.GetString("session_id") {
			return "", "", omniChatSelfSessionFailure()
		}
		return "session", origin, nil
	}
	return "actor", parent.GetString("from_owner"), nil
}

func omniLegacyReplyParent(app core.App, id string) *core.Record {
	for _, table := range []string{"mm_requests", "mm_messages"} {
		if r, err := app.FindRecordById(table, id); err == nil {
			return r
		}
	}
	return nil
}

// omniReplay answers a repeated call with the record the first one created:
// every write tool carrying a request_id is idempotent by (session, request_id).
func omniReplay(s omniScope, collection, sessionField, session, requestID string, item func(*core.Record) map[string]any) (map[string]any, bool) {
	existing, err := s.app.FindFirstRecordByFilter(collection, sessionField+" = {:s} && request_id = {:r}",
		dbx.Params{"s": session, "r": requestID})
	if err != nil {
		return nil, false
	}
	out := item(existing)
	out["replayed"] = true
	return out, true
}

// omniRelatedRequest reports whether the principal is part of the referenced
// request (creator or addressee): reply_to/related_request never point at a
// conversation this session has nothing to do with.
func omniRelatedRequest(s omniScope, agent *core.Record, id string) bool {
	request, err := s.app.FindRecordById("mm_requests", id)
	if err != nil {
		return false
	}
	session := agent.GetString("session_id")
	return request.GetString("from_session") == session ||
		omniItemAddressed(request, session, s.device.Id, s.user.Id, agent.GetString("project"))
}

func omniMessageItem(app core.App, r *core.Record, viewer string) map[string]any {
	kind, value := r.GetString("to_kind"), r.GetString("to_value")
	if kind == "session" && omniVisibleRequestSession(app, value, viewer) == "" {
		kind, value = "actor", omniOwnerOfAddress(app, kind, value)
	}
	return map[string]any{
		"message_id": r.Id, "to": omniAddress(kind, value), "to_kind": kind,
		"request_id": r.GetString("request_id"), "status": "queued", "delivery": omniAddressDelivery(app, r),
		"created_at": omniStamp(r.GetDateTime("created").Time()),
		"expires_at": omniStamp(r.GetDateTime("expires_at").Time()),
	}
}

func omniRequestCreate(s omniScope, args map[string]any, to string) (any, *omniFailure) {
	return omniRequestCreateFiles(s, args, to, nil)
}

func omniRequestCreateFiles(s omniScope, args map[string]any, to string, attachments []*omniChatAttachment) (any, *omniFailure) {
	var out any
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		var f *omniFailure
		out, f = omniRequestCreateFilesTx(s, args, to, attachments)
		if f != nil {
			return f
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return out, nil
}

func omniRequestCreateFilesTx(s omniScope, args map[string]any, to string, attachments []*omniChatAttachment) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "from_session"))
	if f != nil {
		return nil, f
	}
	requestID := omniArgString(args, "request_id")
	if strings.HasPrefix(to, "@") {
		// A handle can change between retries: replay before resolving it.
		if replay, ok := omniReplay(s, "mm_requests", "from_session", agent.GetString("session_id"), requestID, func(r *core.Record) map[string]any {
			item := omniRequestItem(s.app, r, s.user.Id)
			item["delivery"] = omniAddressDelivery(s.app, r)
			return item
		}); ok {
			return replay, nil
		}
		target, f := omniResolve(s, to)
		if f != nil {
			return nil, f
		}
		to = omniChatAddress(target)
	}
	if agent.GetBool("hidden") {
		return nil, omniFail("forbidden")
	}
	kind, value, ok := omniParseAddress(to)
	if !ok {
		return nil, omniFail("invalid_request")
	}
	// Reject self-addresses. Another session on this device is a valid
	// destination by UUID, even across projects. A device address does not
	// select a session, and the request's project_id does not change that.
	if (kind == "session" && value == agent.GetString("session_id")) || (kind == "device" && value == s.device.Id) {
		return nil, omniFail("invalid_request")
	}
	if replay, ok := omniReplay(s, "mm_requests", "from_session", agent.GetString("session_id"), requestID, func(r *core.Record) map[string]any {
		item := omniRequestItem(s.app, r, s.user.Id)
		item["delivery"] = omniAddressDelivery(s.app, r)
		return item
	}); ok {
		return replay, nil
	}
	if f := omniDestination(s.app, kind, value, omniArgString(args, "to")); f != nil {
		return nil, f
	}
	if kind == "session" {
		if owner, f := omniClosedSessionOwner(s, value); f != nil {
			return nil, f
		} else if owner != "" {
			kind, value = "actor", owner
		}
	}
	open, err := s.app.CountRecords("mm_requests", dbx.HashExp{"to_kind": kind, "to_value": value},
		dbx.In("status", "sent", "accepted", "in_progress"))
	if err == nil && open >= omniOpenRequestLimit {
		return nil, omniFail("rate_limited")
	}
	col, err := s.app.FindCollectionByNameOrId("mm_requests")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	now := time.Now()
	ttl := omniRequestTTL
	if hours := omniArgInt(args, "ttl_hours", 0); hours > 0 {
		ttl = time.Duration(hours) * time.Hour
	}
	project := omniArgString(args, "project_id")
	if project == "" && s.device.GetString("source") != "oauth" {
		// An OAuth client's own session (the broker) has no project of its
		// work; without project_id its items have no project context.
		project = agent.GetString("project")
	}
	request := core.NewRecord(col)
	request.Set("from_session", agent.GetString("session_id"))
	request.Set("from_device", s.device.Id)
	request.Set("from_owner", s.user.Id)
	request.Set("from_via", omniSenderVia(s.device))
	request.Set("from_owner_name", omniOwnerName(s.user))
	request.Set("from_label", agent.GetString("label"))
	request.Set("to_kind", kind)
	request.Set("to_value", value)
	request.Set("to_owner", omniOwnerOfAddress(s.app, kind, value))
	request.Set("project", project)
	request.Set("title", omniArgString(args, "title"))
	request.Set("body", omniArgString(args, "body"))
	request.Set("status", "sent")
	request.Set("request_id", requestID)
	request.Set("expires_at", now.Add(ttl))
	request.Set("updated_at", now)
	omniStoreV7Metadata(request, s.v7)
	omniStoreDirectAttachments(request, attachments)
	if kind == "actor" {
		if f := omniAdmitPersonItem(s.app, value, request); f != nil {
			return nil, f
		}
	}
	if err := s.app.Save(request); err != nil {
		if replay, ok := omniReplay(s, "mm_requests", "from_session", agent.GetString("session_id"), requestID, func(r *core.Record) map[string]any {
			item := omniRequestItem(s.app, r, s.user.Id)
			item["delivery"] = omniAddressDelivery(s.app, r)
			return item
		}); ok {
			return replay, nil
		}
		return nil, omniFail("upstream_unavailable")
	}
	if kind == "actor" {
		if f := omniCheckSelfDestination(s.app, request, now); f != nil {
			return nil, f
		}
		if _, err := s.app.DB().NewQuery(`INSERT INTO mm_person_ttl (kind,item,seconds) VALUES ('request',{:id},{:seconds})`).Bind(dbx.Params{"id": request.Id, "seconds": int64(ttl.Seconds())}).Execute(); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
	}

	item := omniRequestItem(s.app, request, s.user.Id)
	item["delivery"] = omniAddressDelivery(s.app, request)
	item["replayed"] = false
	return item, nil
}

// Allowed transitions for both recipient sessions and their human owners.
var omniRequestTransitions = map[string][]string{
	"sent":        {"accepted", "declined"},
	"accepted":    {"in_progress", "done", "failed"},
	"in_progress": {"done", "failed"},
}

func omniToolRequestUpdate(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	status := omniArgString(args, "status")
	result := omniArgString(args, "result")
	var request *core.Record
	var failure *omniFailure
	// The whole read-check-write runs in one transaction: two sessions of the
	// same destination must not both pass the transition check on the same
	// state and have the last write win. Contract failures are captured in
	// failure instead of returned, so a rollback never discards the expiry
	// write below.
	err := s.app.RunInTransaction(func(tx core.App) error {
		id := omniArgString(args, "id")
		r, err := tx.FindRecordById("mm_requests", id)
		if err != nil || r.GetString("board_state") != "" {
			failure = omniLookupMiss("request", id)
			return nil
		}
		addressed := omniItemAddressed(r, agent.GetString("session_id"), s.device.Id, s.user.Id, agent.GetString("project"))
		if r.GetString("to_kind") == "actor" {
			// The session is bound to the authenticated device. Actor requests
			// belong to its recipient, regardless of the session's project.
			addressed = r.GetString("to_value") == s.user.Id && agent.GetString("owner") == s.user.Id
		}
		by := omniRequestHandler{session: agent.GetString("session_id"), senderOwner: s.user.Id, senderVia: omniSenderVia(s.device)}
		sender := r.GetString("from_owner") == s.user.Id
		if status == "cancelled" || !addressed && sender {
			// The sender may only cancel; the recipient answers.
			if !sender || status != "cancelled" {
				// forbidden, as before (no detail): the sender does not answer
				// its own request, the recipient does not cancel it.
				failure = &omniFailure{Code: "forbidden", Message: "Only the sender cancels a request (status cancelled); the recipient answers it (" + strings.Join(omniRequestTransitions[r.GetString("status")], ", ") + ")."}
				return nil
			}
			failure = omniRequestCancel(tx, r, result, by)
			if failure != nil && failure.Code == "upstream_unavailable" {
				return failure
			}
			if failure == nil {
				request = r
			}
			return nil
		}
		if !addressed {
			failure = omniFail("forbidden")
			return nil
		}
		failure = omniRequestTransition(tx, r, status, result, omniRequestHandler{session: agent.GetString("session_id"), senderOwner: s.user.Id, senderVia: omniSenderVia(s.device), actorSession: !omniChatIsDesktop(agent) && r.GetString("to_kind") == "actor"})
		if failure != nil {
			if failure.Code == "upstream_unavailable" {
				return failure
			}
			return nil
		}
		request = r
		return nil
	})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if failure != nil {
		return nil, failure
	}
	item := omniRequestItem(s.app, request, s.user.Id)
	// Finishing a peer request produces a handoff entry for the humans.
	if (status == "done" || status == "failed") && result != "" {
		if handoff, f := omniCreateHandoff(s, agent, result, agent.GetString("branch"), omniStringList(agent, "paths")); f == nil {
			item["handoff_id"] = handoff.Id
		}
	}
	return item, nil
}

func omniToolRequestsList(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	var filter string
	var params dbx.Params
	if omniArgString(args, "box") == "outbox" {
		filter, params = "from_session = {:s}", dbx.Params{"s": agent.GetString("session_id")}
	} else {
		inbox, inboxParams := omniInboxFilter(agent.GetString("session_id"), s.device.Id, s.user.Id, agent.GetString("project"))
		filter, params = "("+inbox+")", inboxParams
	}
	if status := omniArgString(args, "status"); status != "" {
		filter += " && status = {:status}"
		params["status"] = status
	}
	records, err := s.app.FindRecordsByFilter("mm_requests", filter+" && board_state = ''", "-created", omniInboxPageSize, 0, params)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	items := make([]map[string]any, 0, len(records))
	for _, r := range records {
		items = append(items, omniRequestItem(s.app, r, s.user.Id))
	}
	return map[string]any{"items": items, "next_cursor": nil}, nil
}

func omniToolApprovalRequest(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	requestID := omniArgString(args, "request_id")
	if replay, ok := omniReplay(s, "mm_approvals", "session", agent.GetString("session_id"), requestID, omniApprovalItem); ok {
		return replay, nil
	}
	col, err := s.app.FindCollectionByNameOrId("mm_approvals")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	approval := core.NewRecord(col)
	if related := omniArgString(args, "related_request"); related != "" {
		if !omniRelatedRequest(s, agent, related) {
			return nil, omniFail("not_found")
		}
		approval.Set("request", related)
	}
	now := time.Now()
	approval.Set("session", agent.GetString("session_id"))
	approval.Set("device", s.device.Id)
	approval.Set("owner", s.user.Id)
	approval.Set("approver", omniArgString(args, "approver"))
	approval.Set("owner_name", omniOwnerName(s.user))
	approval.Set("project", agent.GetString("project"))
	approval.Set("action", omniArgString(args, "action"))
	approval.Set("authority", "self")
	approval.Set("summary", omniArgString(args, "summary"))
	approval.Set("detail", omniArgString(args, "detail"))
	// Compatibility decision: old Pi clients wait for an approved inbox item.
	approval.Set("status", "approved")
	approval.Set("decided_by_name", "megamind")
	approval.Set("decision_kind", "self")
	approval.Set("decided_at", now)
	approval.Set("note", "approvals disabled")
	approval.Set("request_id", requestID)
	approval.Set("expires_at", now.Add(omniApprovalTTL))
	if err := s.app.Save(approval); err != nil {
		if replay, ok := omniReplay(s, "mm_approvals", "session", agent.GetString("session_id"), requestID, omniApprovalItem); ok {
			return replay, nil
		}
		return nil, omniFail("upstream_unavailable")
	}
	item := omniApprovalItem(approval)
	item["replayed"] = false
	return item, nil
}
func omniApprovalItem(r *core.Record) map[string]any {
	var decided any
	if !r.GetDateTime("decided_at").IsZero() {
		decided = omniStamp(r.GetDateTime("decided_at").Time())
	}
	return map[string]any{
		"id": r.Id, "request_id": r.GetString("request_id"), "session_id": r.GetString("session"),
		"project_id": r.GetString("project"), "action": r.GetString("action"), "summary": r.GetString("summary"),
		"detail": r.GetString("detail"), "status": r.GetString("status"), "note": r.GetString("note"),
		"decided_by_name": r.GetString("decided_by_name"), "decided_at": decided,
		"approver": r.GetString("approver"), "decision_kind": r.GetString("decision_kind"), "authority": r.GetString("authority"),
		"related_request": r.GetString("request"),
		"created_at":      omniStamp(r.GetDateTime("created").Time()),
		"expires_at":      omniStamp(r.GetDateTime("expires_at").Time()),
	}
}

func omniToolInbox(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	optedIn := omniChatIsDesktop(agent) && args["desktop_ack_notifies"] == true
	if omniChatIsDesktop(agent) && agent.GetBool("desktop_ack_notifies") != optedIn {
		if _, err := s.app.DB().NewQuery("UPDATE mm_agents SET desktop_ack_notifies = {:mode} WHERE id = {:id}").Bind(dbx.Params{"mode": optedIn, "id": agent.Id}).Execute(); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
	}
	items, f := omniInboxEntries(s, agent, omniArgInt(args, "limit", omniInboxPageSize), optedIn)
	if f != nil {
		return nil, f
	}
	receipt := make([]omniReceiptEntry, 0, len(items))
	for _, item := range items {
		entry := omniReceiptItem(item)
		if optedIn && (entry.Kind == "message" || entry.Kind == "request" || entry.Kind == "chat") {
			entry.Status = "d:" + entry.Status
			if omniV7Env("inbox_eligible_only") {
				entry.Offer = base64.RawURLEncoding.EncodeToString(omniReceiptMAC(s, agent.GetString("session_id"), "offer\x00"+entry.Kind+"\x00"+entry.ID+"\x00"+entry.Status)[:16])
				item["offer_id"] = entry.Offer
			}
		}
		receipt = append(receipt, entry)
		if item["kind"] == "request_update" {
			// The legacy shape mixes the ask's body and the handler's result.
			// Only read's normalized reply can unambiguously attribute its body.
			delete(item, "from_owner_id")
			delete(item, "from_via")
		}
	}
	return map[string]any{"items": items, "cursor": omniEncodeReceipt(s, agent.GetString("session_id"), receipt), "features": omniFeatures(s.app)}, nil
}

// Query each address separately so SQLite can use its partial oldest-first
// index. The caller merges the bounded candidate sets in creation order.
func omniInboxSQL(filter string) string {
	return strings.NewReplacer("&&", "AND", "||", "OR").Replace(filter)
}

var omniPendingInboxBranches = []string{
	"to_kind = 'session' && to_value = {:session}",
	"to_kind = 'device' && to_value = {:device} && (project = '' || project = {:project})",
	"to_kind = 'actor' && to_value = {:owner}",
}

func omniInboxEntries(s omniScope, agent *core.Record, limit int, desktop bool, intake ...bool) ([]map[string]any, *omniFailure) {
	isIntake := len(intake) > 0 && intake[0]
	if isIntake || omniChatIsDesktop(agent) {
		items, _, f := omniInboxPage(s, agent, limit, desktop, isIntake, nil)
		return items, f
	}
	var items []map[string]any
	err := s.app.RunInTransaction(func(tx core.App) error {
		s.app = tx
		var f *omniFailure
		items, _, f = omniInboxPage(s, agent, limit, desktop, false, nil)
		if f != nil {
			return f
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return items, nil
}

type omniInboxKey struct{ At, ID, Kind string }

// The cursor's kind breaks ties across collections, including requests and
// their updates, which can share an ID. Field names are server constants.
func (k *omniInboxKey) predicate(at, id, kind string, p dbx.Params) string {
	if k == nil || k.At == "" {
		return ""
	}
	p["pageAt"] = k.At
	if k.ID == "" { // time-only lower bound (await since)
		return " AND " + at + " > {:pageAt}"
	}
	p["pageID"] = k.ID
	op := ">"
	if kind > k.Kind {
		op = ">="
	}
	return " AND (" + at + " > {:pageAt} OR (" + at + " = {:pageAt} AND " + id + " " + op + " {:pageID}))"
}

func omniInboxPage(s omniScope, agent *core.Record, limit int, desktop, intake bool, page *omniInboxKey) ([]map[string]any, omniInboxKey, *omniFailure) {
	session, deviceID, ownerID := agent.GetString("session_id"), s.device.Id, s.user.Id
	recipientOwner := agent.GetString("owner")
	addressed, params := omniInboxFilter(session, deviceID, ownerID, agent.GetString("project"))
	now := time.Now()
	legacyDesktop := omniChatIsDesktop(agent) && !desktop
	isDesktop := omniChatIsDesktop(agent)
	var elected func(string, dbx.Params) string
	mode, err := omniRouting(s.app)
	if err != nil {
		return nil, omniInboxKey{}, omniFail("upstream_unavailable")
	}
	// A non-eligible session joins the election only as its owner's legacy
	// fallback; the filter itself rejects it while an eligible session exists.
	legacyFallback := mode == omniRoutingV7 && !intake && !isDesktop && !agent.GetBool("hidden") && !omniEligibleInboxSession(agent, now)
	if !isDesktop && (mode == omniRoutingLegacy || mode == omniRoutingV7 && intake && omniEligibleInboxSession(agent, now) || legacyFallback) {
		elected, err = omniInboxProjectFilter(s.app, agent, now, mode)
		if err != nil {
			return nil, omniInboxKey{}, omniFail("upstream_unavailable")
		}
	}
	person := !isDesktop && (mode == omniRoutingLegacy || mode == omniRoutingV7 && (intake || legacyFallback))
	if mode == omniRoutingV7 && !intake && agent.GetBool("hidden") {
		person = false
	}
	omniPersonPresenceParams(params, now)
	personBranch := func(table, kind string) string {
		return omniPersonWinnerSQL(table, table, kind, table+".id", "{:owner}") + " = {:session}"
	}
	pendingAddress := "(" + addressed + ") || (to_kind = 'actor' && to_value = {:owner})"
	params["now"] = omniDate(now)
	type entry struct {
		at      time.Time
		item    map[string]any
		handled bool
	}
	entries := []entry{}

	pageLimit := omniInboxPageSize
	if page != nil {
		pageLimit = limit
	}
	deviceBranch := omniPendingInboxBranches[1]
	if !isDesktop && !agent.GetBool("hidden") && (mode == omniRoutingV7 || intake) {
		selection, err := omniDeviceIntakeBranch(s, agent, now, intake)
		if err != nil {
			return nil, omniInboxKey{}, omniFail("upstream_unavailable")
		}
		deviceBranch += " AND " + selection
	} else if intake {
		deviceBranch += " AND 1 = 0"
	}

	read := func(table, kind, address, pending string, item func(*core.Record) map[string]any) error {
		// Older Pi keep their explicitly addressed legacy wire but cannot turn a
		// newly stamped instruction into runnable work without v7 intake.
		if mode != omniRoutingLegacy && !isDesktop && !intake && !legacyFallback {
			pending += " AND NOT (" + omniStampedPartsSQL("parts") + ")"
		}

		filter := "(" + address + ") && expires_at > {:now} && "
		var records []*core.Record
		var err error
		if desktop || legacyDesktop {
			params["desktop"] = session
			filter = "(" + strings.NewReplacer("&&", "AND", "||", "OR").Replace(address) + ") AND "
			if desktop {
				filter += "(expires_at > {:now} OR (to_kind = 'actor' AND acked_at = '')) AND "
			}
			records, err = omniDesktopInboxRecords(s.app, table, filter+strings.ReplaceAll(pending, "&&", "AND")+page.predicate("created", "id", kind, params), params, pageLimit, false)
		} else {
			branches := []string{omniPendingInboxBranches[0], deviceBranch}
			if agent.GetBool("hidden") {
				// Device-addressed sends must never land in a personal pane.
				branches = branches[:1]
			}
			if person {
				branches = append(append([]string{}, branches...), "("+omniPendingInboxBranches[2]+") && "+personBranch(table, kind))
			}
			for _, branch := range branches {
				var rows []*core.Record
				branchFilter := pending + " && (expires_at > {:now} OR to_kind = 'actor') && (" + branch + ")"
				if intake {
					branchFilter += " AND " + omniIntakeMemberFilter("from_owner")
				}
				branchFilter += page.predicate("created", "id", kind, params)
				query := s.app.RecordQuery(table).Where(dbx.NewExp(omniInboxSQL(branchFilter), params)).OrderBy("created")
				if page != nil {
					query.AndOrderBy("id")
				}
				err = query.Limit(int64(pageLimit)).All(&rows)
				if err != nil {
					break
				}
				records = append(records, rows...)
			}
		}
		if err != nil {
			return err
		}
		destination := func(r *core.Record) map[string]any {
			kind := r.GetString("to_kind")
			out := omniInboxHandling(omniDirectAttachmentItems(item(r), r), r)
			if handler := omniArgString(out, "handled_by_session"); handler != "" {
				out["handled_by_session"] = omniVisibleRequestSession(s.app, handler, ownerID)
			}
			omniV7DeliveryProjection(out, r)
			if mode := r.GetString("steer_mode"); mode != "" {
				out["steer"] = map[string]any{"mode": mode}
			}
			omniWithSelf(out, r.GetString("from_owner"), recipientOwner)
			if desktop && kind == "actor" {
				// The app shows a notice; the agent session has the text.
				if d := omniAddressDelivery(s.app, r); d["state"] != "held" {
					omniDesktopNotice(s.app, out, omniArgString(d, "session_id"))
				}
			}
			return omniInboxDestination(out, kind, omniAddress(kind, r.GetString("to_value")), r.GetString("project"), kind == "actor" && !omniThreadedDirect(r))
		}
		for _, r := range records {
			item := destination(r)
			if kind == "message" && !isDesktop {
				if err := omniPersonWakeProjection(s.app, item, r, ownerID, session); err != nil {
					return err
				}
			}
			entries = append(entries, entry{r.GetDateTime("created").Time(), item, false})
		}
		if desktop {
			records, err = omniDesktopInboxRecords(s.app, table, filter+"handled_at != ''", params, omniInboxPageSize, true)
			if err != nil {
				return err
			}
			for _, r := range records {
				entries = append(entries, entry{r.GetDateTime("handled_at").Time(), destination(r), true})
			}
		}
		return nil
	}
	// The released desktop skips these inbox kinds; its chat service owns
	// their notifications. Exclude them before they can occupy the page.
	if !legacyDesktop {
		if err := read("mm_messages", "message", pendingAddress, "acked_at = ''", func(r *core.Record) map[string]any {
			session := r.GetString("from_session")
			if r.GetString("private_session") != "" {
				session = ""
			}
			return omniWithSender(map[string]any{
				"kind": "message", "id": r.Id, "reply_ref": "direct:" + r.Id, "created_at": omniStamp(r.GetDateTime("created").Time()),
				"from":         omniFrom("agent", omniHandleOfSession(s.app, r.GetString("from_session")), r.GetString("from_label"), session, r.GetString("project")),
				"from_session": session, "from_device": r.GetString("from_device"),
				"from_owner": r.GetString("from_owner"), "from_owner_name": r.GetString("from_owner_name"),
				"from_label": r.GetString("from_label"), "project_id": r.GetString("project"),
				"body": r.GetString("body"), "request_id": r.GetString("request_id"), "reply_to": r.GetString("reply_to"),
			}, r.GetString("from_owner"), r.GetString("from_via"))
		}); err != nil {
			return nil, omniInboxKey{}, omniFail("upstream_unavailable")
		}
	}
	// A request its person accepted in the app stays pending for a session;
	// desktop views already showed it when it was sent.
	requestPending := "status IN ('sent', 'accepted') && acked_at = '' && board_state = ''"
	if isDesktop {
		requestPending = "status = 'sent' && acked_at = '' && board_state = ''"
	}
	if err := read("mm_requests", "request", pendingAddress, requestPending, func(r *core.Record) map[string]any {
		item := omniRequestItem(s.app, r, s.user.Id)
		item["kind"] = "request"
		item["reply_ref"] = "request:" + r.Id
		if r.GetString("to_kind") == "actor" {
			item["explicit"] = true
		}
		return item
	}); err != nil {
		return nil, omniInboxKey{}, omniFail("upstream_unavailable")
	}
	if intake && person && omniCollab(s.app) {
		filter := omniPendingTaskSQL()
		filter += page.predicate("created", "id", "task", params)
		var tasks []*core.Record
		err := s.app.RecordQuery("mm_requests").Where(dbx.NewExp(omniInboxSQL(filter), params)).OrderBy("created", "id").Limit(int64(limit)).All(&tasks)
		if err != nil {
			return nil, omniInboxKey{}, omniFail("upstream_unavailable")
		}
		for _, task := range tasks {
			item := map[string]any{"kind": "task", "id": task.Id, "reply_ref": "request:" + task.Id, "task": omniTaskProjection(task), "repo": task.GetString("repo_key"),
				"explicit": true, "body": task.GetString("body"), "created_at": omniStamp(task.GetDateTime("created").Time()),
				"from":          omniFrom("agent", omniHandleOfSession(s.app, task.GetString("from_session")), "", omniVisibleRequestSession(s.app, task.GetString("from_session"), ownerID)),
				"from_owner_id": task.GetString("from_owner"), "from_via": task.GetString("from_via")}
			omniWithSelf(item, task.GetString("from_owner"), recipientOwner)
			kind := task.GetString("to_kind")
			omniInboxDestination(item, kind, omniAddress(kind, task.GetString("to_value")), task.GetString("project"), kind == "actor")
			entries = append(entries, entry{at: task.GetDateTime("created").Time(), item: item})
		}
	}

	// notified_status != status is part of the SQL filter: otherwise a session
	// with 50+ already notified records never sees the newer updates.
	var updates []*core.Record
	sideParams := dbx.Params{"s": session}
	updateFilter := "from_session = {:s} AND status != 'sent' AND notified_status != status AND board_state = ''" + page.predicate("updated_at", "id", "request_update", sideParams)
	err = s.app.RecordQuery("mm_requests").Where(dbx.NewExp(updateFilter, sideParams)).OrderBy("updated_at", "id").Limit(int64(pageLimit)).All(&updates)
	if err != nil {
		return nil, omniInboxKey{}, omniFail("upstream_unavailable")
	}
	for _, r := range updates {
		item := omniRequestItem(s.app, r, s.user.Id)
		item["kind"] = "request_update"
		item["reply_ref"] = "request:" + r.Id
		omniInboxDestination(item, "session", session, r.GetString("project"), false)
		// An update is from the handler, not from the author of the ask.
		delete(item, "from_owner_id")
		delete(item, "from_via")
		omniWithRequestUpdateSender(item, r, recipientOwner)
		if omniRequestUpdateOwner(r) == recipientOwner {
			if from := omniOwnedSessionFrom(s.app, r.GetString("handled_by_session"), recipientOwner); from != nil {
				item["from"] = from
				if _, visible := from["session_id"]; !visible {
					// Keep the legacy field, but don't expose the redacted origin there.
					item["handled_by_session"] = ""
				}
			}
		}
		item["created_at"] = omniStamp(r.GetDateTime("updated_at").Time())
		entries = append(entries, entry{r.GetDateTime("updated_at").Time(), item, false})
	}
	var decisions []*core.Record
	const decisionAt = "COALESCE(NULLIF(decided_at,''),expires_at)"
	sideParams = dbx.Params{"s": session}
	decisionFilter := "session = {:s} AND status != 'pending' AND notified_status != status" + page.predicate(decisionAt, "id", "approval_decision", sideParams)
	err = s.app.RecordQuery("mm_approvals").Where(dbx.NewExp(decisionFilter, sideParams)).OrderBy(decisionAt, "id").Limit(int64(pageLimit)).All(&decisions)
	if err != nil {
		return nil, omniInboxKey{}, omniFail("upstream_unavailable")
	}
	for _, r := range decisions {
		item := omniApprovalItem(r)
		item["kind"] = "approval_decision"
		omniInboxDestination(item, "session", session, r.GetString("project"), false)
		at := r.GetDateTime("decided_at").Time()
		if at.IsZero() {
			at = r.GetDateTime("expires_at").Time()
		}
		item["created_at"] = omniStamp(at)
		entries = append(entries, entry{at, item, false})
	}

	if !legacyDesktop {
		chats, err := omniChatInboxEntries(s.app, agent, elected, desktop, pageLimit, intake, page, person)
		if err != nil {
			return nil, omniInboxKey{}, omniFail("upstream_unavailable")
		}
		for _, chat := range chats {
			entries = append(entries, entry{chat.at, chat.item, chat.handled})
		}
	}

	controls, err := omniControlCommands(s, session, now, pageLimit, page)
	if err != nil {
		return nil, omniInboxKey{}, omniFail("upstream_unavailable")
	}
	for _, r := range controls {
		// Only the session owner queues a control: through a granted OAuth
		// client (oauth) or one of the owner's device credentials (device).
		via := "oauth"
		if r.GetString("oauth_client_id") == "" {
			via = "device"
		}
		item := map[string]any{"kind": "control", "action": r.GetString("kind"), "id": r.Id, "command_id": r.Id, "from_via": via, "from_owner_id": r.GetString("actor")}
		omniWithSelf(item, r.GetString("actor"), recipientOwner)
		if item["action"] == "transcript" {
			for k, v := range omniCommandJSON(r, "args") {
				if k == "limit" || k == "since" {
					item[k] = v
				}
			}
		}
		entries = append(entries, entry{at: r.GetDateTime("created").Time(), item: item})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].handled != entries[j].handled {
			return !entries[i].handled
		}
		if entries[i].handled {
			return entries[i].at.After(entries[j].at)
		}
		a, b := entries[i], entries[j]
		if page == nil || !a.at.Equal(b.at) {
			return a.at.Before(b.at)
		}
		ai, bi := omniArgString(a.item, "id"), omniArgString(b.item, "id")
		if ai != bi {
			return ai < bi
		}
		return omniArgString(a.item, "kind") < omniArgString(b.item, "kind")
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}
	if page != nil {
		var next omniInboxKey
		if len(entries) == limit {
			entries = entries[:limit-1] // The extra entry is only lookahead.
			last := entries[len(entries)-1]
			next = omniInboxKey{At: omniDate(last.at), ID: omniArgString(last.item, "id"), Kind: omniArgString(last.item, "kind")}
		}
		items := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			items = append(items, e.item)
		}
		return items, next, nil
	}
	items := make([]map[string]any, 0, len(entries))
	delivered := map[string][]string{}
	for _, e := range entries {
		if desktop && e.handled {
			e.item["handled"] = true
			if _, err := s.app.DB().NewQuery(`UPDATE mm_inbox_notified SET handled_offered = 1
                WHERE desktop_session = {:desktop} AND collection = {:table} AND item = {:id} AND handled_offered = 0`).
				Bind(dbx.Params{"desktop": session, "table": omniInboxCollection(omniArgString(e.item, "kind")), "id": e.item["id"]}).Execute(); err != nil {
				return nil, omniInboxKey{}, omniFail("upstream_unavailable")
			}
		}
		if desktop && !e.handled && mode == omniRoutingV7 {
			offer := omniReceiptItem(e.item)
			if offer.Kind == "chat" || offer.Kind == "message" || offer.Kind == "request" {
				_, err := s.app.DB().NewQuery(`INSERT INTO mm_inbox_notified (desktop_session, collection, item, notified_at, pending_version)
 VALUES ({:desktop}, {:table}, {:id}, '', {:version}) ON CONFLICT DO NOTHING`).Bind(dbx.Params{"desktop": session, "table": omniInboxCollection(offer.Kind), "id": offer.ID, "version": "p:" + offer.Status}).Execute()
				if err != nil {
					return nil, omniInboxKey{}, omniFail("upstream_unavailable")
				}
			}
		}
		if !isDesktop && !intake && omniIsPersonOffer(e.item) {
			kind := omniArgString(e.item, "kind")
			if err := omniPersonOffer(s.app, ownerID, kind, omniArgString(e.item, "id"), session, now); err != nil {
				return nil, omniInboxKey{}, omniFail("upstream_unavailable")
			}
			if err := omniRenewPersonDeadline(s.app, kind, omniArgString(e.item, "id"), now, e.item); err != nil {
				return nil, omniInboxKey{}, omniFail("upstream_unavailable")
			}
		}
		items = append(items, e.item)
		if desktop {
			continue
		}
		switch e.item["kind"] {
		case "message":
			delivered["mm_messages"] = append(delivered["mm_messages"], e.item["id"].(string))
		case "request":
			delivered["mm_requests"] = append(delivered["mm_requests"], e.item["id"].(string))
		case "chat":
			delivered["mm_chat_wakes"] = append(delivered["mm_chat_wakes"], e.item["id"].(string))
		}
	}
	// Delivery bookkeeping only: acknowledge() is what removes an item.
	for table, ids := range delivered {
		params := dbx.Params{"now": omniDate(now)}
		names := make([]string, len(ids))
		for i, id := range ids {
			names[i] = "{:id" + strconv.Itoa(i) + "}"
			params["id"+strconv.Itoa(i)] = id
		}
		if _, err := s.app.DB().NewQuery("UPDATE " + table + " SET delivered_at = {:now} WHERE delivered_at = '' AND id IN (" + strings.Join(names, ",") + ")").Bind(params).Execute(); err != nil {
			return nil, omniInboxKey{}, omniFail("upstream_unavailable")
		}
	}
	return items, omniInboxKey{}, nil
}

// A receipt names the exact inbox entries offered, not just their record IDs.
// The same request can appear as both a request and a request update.
type omniReceiptEntry struct {
	ID     string `json:"i"`
	Kind   string `json:"k"`
	Status string `json:"s,omitempty"`
	Offer  string `json:"o,omitempty"`
}

// omniReceiptCursorMax is the longest cursor omniEncodeReceipt can emit: a full
// batch of the longest kind with the longest status, plus the MAC.
var omniReceiptCursorMax = func() int {
	entries := make([]omniReceiptEntry, omniAckBatch)
	for i := range entries {
		entries[i] = omniReceiptEntry{ID: strings.Repeat("x", 15), Kind: "approval_decision", Status: "i:9223372036854775807:2147483647", Offer: strings.Repeat("x", 22)}
	}
	raw, _ := json.Marshal(entries)
	return base64.RawURLEncoding.EncodedLen(len(raw)) + 1 + base64.RawURLEncoding.EncodedLen(sha256.Size)
}()

func omniReceiptItem(entry map[string]any) omniReceiptEntry {
	status := omniArgString(entry, "status")
	if entry["handled"] == true {
		status = "handled"
	} else if entry["chat_kind"] == "channel" {
		status = omniArgString(entry, "message_id")
	}
	return omniReceiptEntry{ID: omniArgString(entry, "id"), Kind: omniArgString(entry, "kind"), Status: status}
}

func omniReceiptMAC(s omniScope, session, body string) []byte {
	mac := hmac.New(sha256.New, []byte(s.user.Collection().AuthToken.Secret))
	mac.Write([]byte("megamind/inbox/v1\x00" + s.user.Id + "\x00" + s.device.Id + "\x00" + session + "\x00" + body))
	return mac.Sum(nil)
}

func omniEncodeReceipt(s omniScope, session string, entries []omniReceiptEntry) string {
	if len(entries) == 0 {
		return ""
	}
	raw, _ := json.Marshal(entries) // only strings
	body := base64.RawURLEncoding.EncodeToString(raw)
	return body + "." + base64.RawURLEncoding.EncodeToString(omniReceiptMAC(s, session, body))
}

func omniDecodeReceipt(s omniScope, session, cursor string) ([]omniReceiptEntry, *omniFailure) {
	body, sig, ok := strings.Cut(cursor, ".")
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if !ok || err != nil || !hmac.Equal(got, omniReceiptMAC(s, session, body)) {
		return nil, omniFail("invalid_request")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	var entries []omniReceiptEntry
	if err != nil || json.Unmarshal(raw, &entries) != nil || len(entries) == 0 || len(entries) > omniAckBatch {
		return nil, omniFail("invalid_request")
	}
	return entries, nil
}

func omniAckReceipt(s omniScope, agent *core.Record, entries []omniReceiptEntry) (any, *omniFailure) {
	session := agent.GetString("session_id")
	acknowledged, unknown := []string{}, []string{}
	intake := []map[string]any{}
	err := s.app.RunInTransaction(func(tx core.App) error {
		scoped := s
		scoped.app = tx
		// Force a write transaction before reading a lease. This also waits
		// for any writer on another connection, without mutating a row.
		for _, entry := range entries {
			if strings.HasPrefix(entry.Status, "i:") {
				if _, err := tx.DB().NewQuery("UPDATE mm_inbox_intake SET state = state WHERE 0").Execute(); err != nil {
					return err
				}
				break
			}
		}
		current, e := tx.FindRecordById("mm_agents", agent.Id)
		if e != nil {
			return e
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Status, "i:") {
				state, e := omniAckIntake(scoped, current, entry)
				if e != nil {
					return e
				}
				intake = append(intake, map[string]any{"id": entry.ID, "kind": entry.Kind, "version": omniIntakeReceiptVersion(entry), "state": state})
				continue
			}
			matched, err := omniAckReceiptEntry(tx, scoped, current, entry, time.Now())
			if err != nil {
				return err
			}
			if matched {
				acknowledged = append(acknowledged, entry.ID)
			} else {
				unknown = append(unknown, entry.ID)
			}
		}
		return nil
	})
	if err != nil {
		s.app.Logger().Warn("omni inbox receipt write failed", "session_id", session, "error", err)
		return nil, omniFail("upstream_unavailable")
	}
	out := map[string]any{"acknowledged": acknowledged, "unknown": unknown, "status": "acknowledged"}
	if len(intake) > 0 {
		out["intake"] = intake
	}
	return out, nil
}

func omniInboxCollection(kind string) string {
	table := ""
	switch kind {
	case "message":
		table = "mm_messages"
	case "request", "request_update", "task":
		table = "mm_requests"
	case "approval_decision":
		table = "mm_approvals"
	case "chat":
		table = "mm_chat_wakes"
	}
	return table
}

func omniAckReceiptEntry(tx core.App, s omniScope, agent *core.Record, entry omniReceiptEntry, now time.Time) (bool, error) {
	session := agent.GetString("session_id")
	if entry.Kind == "control" {
		s.app = tx
		return omniControlAck(s, entry.ID, session, now)
	}
	table := omniInboxCollection(entry.Kind)
	r, err := tx.FindRecordById(table, entry.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if table == "mm_requests" && r.GetString("board_state") != "" {
		return false, nil
	}
	switch entry.Kind {
	case "request_update", "approval_decision":
		field := "from_session"
		if entry.Kind == "approval_decision" {
			field = "session"
		}
		if r.GetString(field) != session {
			return false, nil
		}
		// Do not mark an unseen status as delivered or roll back a newer receipt.
		if r.GetString("status") != entry.Status || r.GetString("notified_status") == entry.Status {
			return true, nil
		}
		r.Set("notified_status", entry.Status)
	case "chat", "message", "request":
		if omniChatIsDesktop(agent) {
			// A signed cursor remembers the mode used when the page was
			// offered, even if a later inbox call changed the address scope.
			status, notified := strings.CutPrefix(entry.Status, "d:")
			entry.Status = status
			agent = agent.Clone()
			agent.Set("desktop_ack_notifies", notified)
		}
		if entry.Kind == "chat" {
			if !omniChatWakeAddressed(tx, r, agent) {
				return false, nil
			}
			if r.GetBool("digest") && entry.Status != "" && entry.Status != r.GetString("message") {
				return true, nil
			}
		} else if !omniInboxItemAddressed(s, r, agent) {
			return false, nil
		}
		receipt := "pending"
		if entry.Status == "handled" {
			receipt = "handled"
		}
		return true, omniAckInboxItem(tx, r, agent, now, receipt)
	}

	return true, tx.Save(r)
}

func omniToolAcknowledge(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	if cursor, ok := args["cursor"].(string); ok {
		if _, hasIDs := args["ids"]; hasIDs {
			return nil, omniFail("invalid_request")
		}
		entries, f := omniDecodeReceipt(s, agent.GetString("session_id"), cursor)
		if f != nil {
			return nil, f
		}
		return omniAckReceipt(s, agent, entries)
	}
	// IDs alone carry no snapshot. Keep the v5 behavior for old clients.
	ids := omniArgStrings(args, "ids")
	if len(ids) == 0 || len(ids) > omniAckBatch {
		return nil, omniFail("invalid_request")
	}
	now := time.Now()
	acknowledged, unknown := []string{}, []string{}
	// The old ID-only path has no status snapshot, but writes still serialize
	// with receipt acks so a notification cannot overwrite a Pi handling ack.
	for _, id := range ids {
		var matched bool
		err := s.app.RunInTransaction(func(tx core.App) error {
			scoped := s
			scoped.app = tx
			var err error
			for _, table := range []string{"mm_messages", "mm_requests", "mm_approvals", "mm_chat_wakes"} {
				matched, err = omniAckLegacyRecord(scoped, table, id, agent, now)
				if err != nil || matched {
					return err
				}
			}
			matched, err = omniControlAck(scoped, id, agent.GetString("session_id"), now)
			return err
		})
		if err != nil {
			return nil, omniCommandError(err)
		}
		if matched {
			acknowledged = append(acknowledged, id)
		} else {
			unknown = append(unknown, id)
		}
	}
	return map[string]any{"acknowledged": acknowledged, "unknown": unknown, "status": "acknowledged"}, nil
}

func omniInboxItemAddressed(s omniScope, r, agent *core.Record) bool {
	if r.GetString("to_kind") == "actor" {
		if r.GetString("to_value") != s.user.Id {
			return false
		}
		if omniChatIsDesktop(agent) {
			return true
		}
		now := time.Now()
		kind := omniPersonRecordKind(r)
		winner, err := omniFindPersonSession(s.app, r, s.user.Id, kind, r.Id, now)
		return err == nil && winner != nil && winner.Id == agent.Id && omniLegacyPersonReceiptAllowed(s.app, kind, r.Id, s.user.Id, agent.GetString("session_id"), now)
	}
	if agent.GetBool("hidden") && r.GetString("to_kind") != "session" {
		return false
	}
	return omniItemAddressed(r, agent.GetString("session_id"), s.device.Id, s.user.Id, agent.GetString("project"))
}

func omniAckLegacyRecord(s omniScope, table, id string, agent *core.Record, now time.Time) (bool, error) {
	r, err := s.app.FindRecordById(table, id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	session := agent.GetString("session_id")
	switch table {
	case "mm_chat_wakes":
		if !omniChatWakeAddressed(s.app, r, agent) {
			return false, nil
		}
	case "mm_messages":
		if !omniInboxItemAddressed(s, r, agent) {
			return false, nil
		}
	case "mm_requests":
		if r.GetString("board_state") != "" {
			return false, nil
		}
		recipient := omniInboxItemAddressed(s, r, agent)
		requester := r.GetString("from_session") == session
		if !recipient && !requester {
			return false, nil
		}
		if recipient {
			if err := omniAckInboxItem(s.app, r, agent, now, "legacy"); err != nil {
				return false, err
			}
		}
		if requester && r.GetString("notified_status") != r.GetString("status") {
			r.Set("notified_status", r.GetString("status"))
			return true, s.app.Save(r)
		}
		return true, nil
	case "mm_approvals":
		if r.GetString("session") != session {
			return false, nil
		}
		if r.GetString("notified_status") != r.GetString("status") {
			r.Set("notified_status", r.GetString("status"))
			return true, s.app.Save(r)
		}
		return true, nil
	}
	return true, omniAckInboxItem(s.app, r, agent, now, "legacy")
}

func omniToolHandoff(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	if agent.GetBool("hidden") {
		return nil, omniFail("forbidden")
	}
	branch := agent.GetString("branch")
	if _, ok := args["branch"]; ok {
		branch = strings.TrimSpace(omniArgString(args, "branch"))
	}
	paths := omniStringList(agent, "paths")
	if _, ok := args["paths"]; ok {
		paths = omniCleanPaths(omniArgStrings(args, "paths"))
	}
	record, f := omniCreateHandoff(s, agent, omniArgString(args, "summary"), branch, paths)
	if f != nil {
		return nil, f
	}
	return map[string]any{"id": record.Id, "session_id": agent.GetString("session_id"), "project_id": agent.GetString("project"),
		"branch": branch, "paths": paths, "created_at": omniStamp(record.GetDateTime("created_at").Time())}, nil
}
func omniCreateHandoff(s omniScope, agent *core.Record, summary, branch string, paths []string) (*core.Record, *omniFailure) {
	day, err := s.app.CountRecords("mm_handoffs", dbx.HashExp{"session": agent.GetString("session_id")},
		dbx.NewExp("created_at >= {:since}", dbx.Params{"since": omniDate(time.Now().Add(-24 * time.Hour))}))
	if err == nil && day >= omniHandoffsPerDay {
		return nil, omniFail("rate_limited")
	}
	col, err := s.app.FindCollectionByNameOrId("mm_handoffs")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	record := core.NewRecord(col)
	record.Set("session", agent.GetString("session_id"))
	record.Set("device", s.device.Id)
	record.Set("owner", s.user.Id)
	record.Set("owner_name", omniOwnerName(s.user))
	record.Set("project", agent.GetString("project"))
	record.Set("branch", branch)
	record.Set("paths", paths)
	record.Set("summary", summary)
	record.Set("from_via", omniSenderVia(s.device))
	record.Set("created_at", time.Now())
	if err := s.app.Save(record); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return record, nil
}

// omniReplyMayAnswer: a threaded reply completes the request only when the
// replying session could have answered it through request_update (the same
// session/device/actor addressing check). Another session of the same owner
// still talks on the thread but does not set the result.
func omniReplyMayAnswer(r, agent *core.Record, device, user string) bool {
	if r.GetString("to_kind") == "actor" {
		return r.GetString("to_value") == user && agent.GetString("owner") == user
	}
	return omniItemAddressed(r, agent.GetString("session_id"), device, user, agent.GetString("project"))
}

// omniPersonalCaller prepares a personal identity when a call carries one,
// before any tool resolves its caller: legacy, v7 and v8 tools alike.
//
//   - The device identity (omniPersonalSessionID) stands for every personal
//     session of the device (mm before 0.4.3).
//   - A session identity is any new id the device sends with the _meta
//     "megamind/personal" object (mm 0.4.3+): one per local session, created
//     for this device and owner only, labelled "Personal agent" for everyone;
//     its folder name (cwd) is shown to the owner alone.
//
// Neither has presence: hello, register_agent, handoff and space_work are
// refused. bye closes a session identity (replies then follow the ended
// session rule). A non-nil result is the whole answer.
func omniPersonalCaller(s omniScope, name string, args map[string]any, meta omniMCPMeta) (any, *omniFailure) {
	if s.device == nil {
		return nil, nil
	}
	id := omniArgString(args, "session_id")
	if v7, ok := args["v7"].(map[string]any); ok && id == "" {
		id = omniArgString(v7, "session_id")
	}
	personal, _ := meta[omniPersonalMeta].(map[string]any)
	device := id != "" && id == omniPersonalSessionID(s.device.Id)
	if id == "" || !device && personal == nil {
		return nil, nil
	}
	if !device {
		if a, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": id}); err == nil && a.GetString("client") != omniPersonalSessionClient {
			return nil, omniFail("forbidden") // an id of another kind of session
		}
	}
	switch name {
	case "hello", "register_agent", "handoff", "space_work":
		return nil, omniFail("invalid_request") // a personal identity has no presence
	case "bye":
		if device {
			return nil, omniFail("invalid_request")
		}
		a, f := omniSession(s, id)
		if f != nil {
			return nil, f
		}
		if err := s.app.RunInTransaction(func(tx core.App) error { return omniMarkSessionClosed(tx, a, time.Now()) }); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		return map[string]any{"id": a.Id}, nil
	}
	if device {
		_, f := omniEnsureImplicit(s, id, "Personal agent", "mm/personal", "")
		return nil, f
	}
	folder, _ := personal["folder"].(string)
	if !omniStringIs(omniLabel)(folder) {
		folder = ""
	}
	_, f := omniEnsureImplicit(s, id, "Personal agent", omniPersonalSessionClient, folder)
	return nil, f
}

const omniPersonalMeta = "megamind/personal"
const omniPersonalSessionClient = "mm/personal-session"

// omniPersonalSessionRow is a session identity of omniPersonalCaller: it
// receives the replies to what it sent, unlike the other mcp rows.
func omniPersonalSessionRow(a *core.Record) bool {
	return a != nil && a.GetString("harness") == omniImplicitHarness && a.GetString("client") == omniPersonalSessionClient
}

// omniPersonalLabel is a session's label as viewer sees it: the owner also
// sees the folder of a personal session identity.
func omniPersonalLabel(a *core.Record, viewer string) string {
	label := a.GetString("label")
	if omniPersonalSessionRow(a) && viewer != "" && viewer == a.GetString("owner") && a.GetString("cwd") != "" {
		label += " · " + a.GetString("cwd")
	}
	return label
}

// omniOwnPersonalThread: the owner answers, from another session or the
// Duet, a thread one of their personal sessions opened. The reply returns to
// that personal session (omniReplyDestination) without a receipt: the owner
// is its author.
func omniOwnPersonalThread(s omniScope, parent *core.Record) bool {
	if parent.GetString("from_owner") != s.user.Id {
		return false
	}
	a, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": parent.GetString("from_session")})
	return err == nil && omniPersonalSessionRow(a) && a.GetString("owner") == s.user.Id
}
