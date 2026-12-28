package megamind

import (
	"cmp"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/henrygd/beszel/internal/redact"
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
	omniRequestTTL   = 24 * time.Hour // default when ttl_hours is omitted
	omniQueueLimit   = 100            // undelivered messages per destination
	// Quantity caps, all answered with rate_limited: a misbehaving (or stolen)
	// device cannot fill the collections with records nobody asked for.
	omniOpenRequestLimit  = 100 // open requests (sent/accepted/in_progress) per destination
	omniHandoffsPerDay    = 200 // handoffs per session per rolling day
	omniMCPRequestsPerMin = 120 // MCP calls per device per minute
	omniOverlapPaths      = 20
	omniAckBatch          = 50
	omniListLimit         = 100
	// Preview of the prompt the human last typed: truncated by the client and
	// again here, never logged.
	omniLastPromptRunes = 140
)

// omniScope is the authenticated principal of a device MCP call.
type omniScope struct {
	app    core.App
	user   *core.Record
	device *core.Record
	// guard is set when a non-Pi runtime (the ARCA MCP proxy for Claude Code
	// or Codex) sent omniGuardHeader: it attests the local intake, turn
	// origin and tool gate that a v7 declaration requires. A model talking to
	// this endpoint directly cannot set transport headers.
	guard bool
	// done is closed when the MCP request is cancelled (await, wait_s).
	done        <-chan struct{}
	waitLimited *bool
	// session is the caller's own, requestID its idempotency key and task what
	// the mm of its computer says about the session's task: a runtime sends
	// them in _meta, never a model as arguments. "" when it sends none.
	session, requestID string
	task               any
	// upload is what omniScanUpload found, before the transaction.
	upload *omniUploadScan
	// full: the caller (mm, a runtime, an old client) gets whole payloads,
	// not the stripped and capped answer for a model.
	full bool
	// readOnly and toolsets narrow the tool list of an MCP connection.
	readOnly bool
	toolsets []string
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

// omniStringList reads a JSON list field.
func omniStringList(r *core.Record, field string) []string {
	var out []string
	if r.UnmarshalJSONField(field, &out) != nil || out == nil {
		return []string{}
	}
	return out
}

// omniTruncateRunes cuts a string to at most n runes, on a rune boundary.
func omniTruncateRunes(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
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
	out := []string{}
	for _, p := range paths {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// omniAddress is how the wire spells an address: a session uuid, device:<id> or
// actor:pb:<user id>.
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

// omniTargetDevices resolves a destination to the devices that must be woken
// up by the SSE stream.
func omniTargetDevices(app core.App, kind, value string) []string {
	switch kind {
	case "device":
		return []string{value}
	case "session":
		agent, err := sessionFind(app, value)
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

func (s omniScope) ownsSession(agent *core.Record) bool {
	return agent.GetString("device") == s.device.Id && agent.GetString("owner") == s.user.Id
}

// omniSession loads the caller's own agent record and refreshes its presence.
func omniSession(s omniScope, sessionID string) (*core.Record, *omniFailure) {
	agent, err := sessionFind(s.app, sessionID)
	if err != nil {
		return nil, omniLookupMiss(s.app, "caller_session", sessionID)
	}
	if !s.ownsSession(agent) {
		return nil, omniFail("forbidden")
	}
	now := time.Now()
	if now.Sub(agent.GetDateTime("last_seen").Time()) > 30*time.Second {
		_, err := s.app.DB().NewQuery("UPDATE mm_agents SET last_seen = {:now} WHERE id = {:id}").
			Bind(dbx.Params{"now": omniDate(now), "id": agent.Id}).Execute()
		logLookup(s.app, "session presence", err)
		agent.Set("last_seen", now)
	}
	return agent, nil
}

// omniDestination validates the resolved destination but reports only the
// original input on a miss.
func omniDestination(app core.App, kind, value, input string) *omniFailure {
	switch kind {
	case "session":
		agent, err := sessionFind(app, value)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return omniFail("upstream_unavailable")
		}
		if err != nil || agent.GetBool("hidden") {
			return omniLookupMiss(app, kind, input)
		}
	case "device":
		device, err := app.FindRecordById("mm_devices", value)
		if err != nil || omniDeviceStatus(device) != "active" {
			return omniLookupMiss(app, kind, input)
		}
	case "actor":
		if _, f := omniCurrentUser(app, value); f != nil {
			return omniLookupMiss(app, kind, input)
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

// ownerText is a field of a session that only its own person may read: the
// note, the folder, the preview of the last prompt. For anyone else it is
// empty. Every projection of a session reads these fields through it.
func ownerText(r *core.Record, viewer, field string) string {
	if viewer == "" || r.GetString("owner") != viewer {
		return ""
	}
	return r.GetString(field)
}

// omniAgentItem is a session as viewer sees it.
func omniAgentItem(r *core.Record, now time.Time, viewer string) map[string]any {
	var promptAt any
	if viewer != "" && r.GetString("owner") == viewer {
		promptAt = omniNullableStamp(r.GetDateTime("last_prompt_at").Time())
	}
	return map[string]any{
		"session_id": r.GetString("session_id"), "project_id": r.GetString("project"),
		"harness": r.GetString("harness"), "label": r.GetString("label"), "note": ownerText(r, viewer, "note"),
		"branch": r.GetString("branch"), "paths": omniStringList(r, "paths"),
		"owner_id": r.GetString("owner"), "owner_name": r.GetString("owner_name"),
		"device_id": r.GetString("device"), "device_label": r.GetString("device_label"),
		"registered_at": omniStamp(r.GetDateTime("registered_at").Time()),
		"last_seen":     omniStamp(r.GetDateTime("last_seen").Time()),
		"idle":          r.GetBool("idle"), "status": omniAgentStatus(r, now),
		"cwd": ownerText(r, viewer, "cwd"), "status_since": omniStatusSince(r),
		"last_prompt": redact.Text(ownerText(r, viewer, "last_prompt")), "last_prompt_at": promptAt,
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

// omniProjectList is a page of the projects the caller sees, with their repos,
// and the cursor of the next one (nil at the end).
func omniProjectList(s omniScope, cursor string, limit int) ([]map[string]any, any, *omniFailure) {
	params := dbx.Params{}
	filter := omniRoomListFilter(s.user.Id, params)
	if cursor != "" {
		filter += " && key > {:cursor}"
		params["cursor"] = cursor
	}
	records, err := s.app.FindRecordsByFilter("mm_projects", filter, "key", limit+1, 0, params)
	if err != nil {
		return nil, nil, omniFail("upstream_unavailable")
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
		repos := omniStringList(r, "repos")
		repoKeys := make([]string, 0, len(repos))
		for _, repo := range repos {
			if key, ok := omniNormalizeRepoKey(repo); ok {
				repoKeys = append(repoKeys, key)
			}
		}
		item := map[string]any{
			"id": r.GetString("key"), "title": r.GetString("title"), "status": r.GetString("status"),
			"repos": repos, "source": cmp.Or(r.GetString("source"), "github"), "repo_keys": repoKeys, "synced_at": omniStamp(r.GetDateTime("synced_at").Time()),
			"devices": devices,
		}
		if r.GetBool("hidden") {
			item["hidden"] = true
		}
		items = append(items, item)
	}
	return items, next, nil
}

// omniMappedDevices: for each project, the caller's own online desktops that
// map it to a local folder and can open a session there by project_id.
func omniMappedDevices(s omniScope, now time.Time) map[string][]map[string]any {
	out := map[string][]map[string]any{}
	seen := map[string]bool{}
	agents := omniRecentSessions(s.app, s.user.Id, now)
	labels := omniDeviceLabels(s.app, agents)
	for _, agent := range agents {
		device := agent.GetString("device")
		if !directoryDesktopPresence(agent, now) || seen[device] {
			continue
		}
		seen[device] = true
		opens := slices.Contains(omniStringList(agent, "desktop_features"), omniOpenProjectFeature)
		for _, project := range omniStringList(agent, "desktop_projects") {
			out[project] = append(out[project], map[string]any{"id": device, "label": labels[device], "open": opens})
		}
	}
	return out
}

// presence prepares the shared fields of an implicit caller or a hello.
// Only pass an existing agent after checking its owner and device.
func (s omniScope) presence(agent *core.Record, id string, now time.Time) (*core.Record, *omniFailure) {
	if agent == nil {
		var err error
		if agent, err = newRecord(s.app, "mm_agents"); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		agent.Set("session_id", id)
		agent.Set("registered_at", now)
		agent.Set("status_since", now)
	}
	agent.Set("device", s.device.Id)
	agent.Set("owner", s.user.Id)
	agent.Set("owner_name", omniOwnerName(s.user))
	agent.Set("device_label", s.device.GetString("label"))
	agent.Set("last_seen", now)
	return agent, nil
}

// omniRegisterAgent creates or refreshes the presence of a session.
func omniRegisterAgent(s omniScope, args map[string]any) (map[string]any, *omniFailure) {
	sessionID := omniArgString(args, "session_id")

	now := time.Now()
	agent, err := sessionFind(s.app, sessionID)
	isNew := errors.Is(err, sql.ErrNoRows)
	if err != nil && !isNew {
		return nil, omniFail("upstream_unavailable")
	}
	if isNew {
		agent = nil
	} else if !s.ownsSession(agent) {
		return nil, omniFail("forbidden") // do not inspect a foreign session's hidden state
	}
	spaceID, spaceWarning, f := spaceLinkHello(s, agent, args)
	if f != nil {
		return nil, f
	}
	// A personal pane requires a guarded v7 runtime; an existing session cannot become one.
	harness := omniArgString(args, "harness")
	protocol := omniArgString(args, "agent_protocol")
	repo := omniArgString(args, "repo_key")
	if args["hidden"] == true && !isNew && !agent.GetBool("hidden") {
		return nil, omniFail("invalid_request")
	}
	if args["hidden"] == true || protocol != "" || repo != "" {
		if protocol != "v7" || !omniGuardedRuntime(s, harness) {
			return nil, omniFail("invalid_request")
		}
	}
	agent, f = s.presence(agent, sessionID, now)
	if f != nil {
		return nil, f
	}
	agent.Set("project", omniArgString(args, "project_id"))
	if target := omniArgString(args, "directory_spawn_target"); target != "" {
		agent.Set("directory_spawn_target", target)
	}
	agent.Set("harness", harness)
	// Feature omission on a fresh hello is an explicit downgrade.
	agent.Set("desktop_features", args["features"])
	agent.Set("desktop_projects", args["mapped_projects"])
	agent.Set("label", omniArgString(args, "label"))
	for _, k := range []string{"note", "branch", "cwd"} {
		if _, ok := args[k]; ok {
			agent.Set(k, strings.TrimSpace(omniArgString(args, k)))
		}
	}
	var paths []string
	if _, ok := args["paths"]; ok {
		paths = omniCleanPaths(omniArgStrings(args, "paths"))
		agent.Set("paths", paths)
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
		prompt := omniTruncateRunes(redact.Text(strings.TrimSpace(omniArgString(args, "last_prompt"))), omniLastPromptRunes)
		agent.Set("last_prompt", prompt)
		if prompt == "" {
			agent.Set("last_prompt_at", "")
		} else {
			agent.Set("last_prompt_at", now)
		}
	}
	agent.Set("agent_protocol", protocol)
	agent.Set("repo_key", repo)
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
	} else if spaceSessionsEnabled(s.app) && !isNew {
		// Membership is re-checked on every hello; a revoked member's work goes.
		spaceRevalidate(s, agent)
	}
	// The session is back, whatever `bye` said; a close in flight keeps it closed.
	closing, err := omniPendingClose(s.app, sessionID, now)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	agent.Set("closed", closing != nil && !isNew)
	// A heartbeat may have loaded this row before a concurrent Space join
	// or work update. Do not write back a stale link or snapshot.
	if !isNew && spaceSessionsEnabled(s.app) {
		agent.IgnoreUnchangedFields(true)
	}
	if err := omniSavePersonPresence(s.app, agent, now); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if !omniChatIsDesktop(agent) {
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
		if paths == nil {
			paths = omniStringList(agent, "paths")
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
	item := omniAgentItem(agent, now, s.user.Id)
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
	if spaceSessionsEnabled(s.app) {
		if space := agent.GetString("space"); space != "" {
			item["space_id"] = space
			if spaceWarning != "" {
				item["space_warning"] = spaceWarning
			}
		}
	}
	return item, nil
}

// omniPersonalCaller prepares a personal identity when a call carries one,
// before any tool resolves its caller.
//
//   - The device identity (omniPersonalSessionID) stands for every personal
//     session of the device (mm before 0.4.3).
//   - A session identity is any new id the device sends with the _meta
//     "megamind/personal" object (mm 0.4.3+): one per local session, created
//     for this device and owner only, labelled "Personal agent" for everyone;
//     its folder name (cwd) is shown to the owner alone.
//
// Neither has presence: hello and set_space_work are
// refused. bye closes a session identity (replies then follow the ended
// session rule). A non-nil result is the whole answer.
func omniPersonalCaller(s omniScope, name string, meta map[string]any) (any, *omniFailure) {
	id := s.session
	personal := asMap(meta[omniPersonalMeta])
	device := id != "" && id == omniPersonalSessionID(s.device.Id)
	if id == "" || !device && personal == nil {
		return nil, nil
	}
	if !device {
		if a, err := sessionFind(s.app, id); err == nil && a.GetString("client") != omniPersonalSessionClient {
			return nil, omniFail("forbidden") // an id of another kind of session
		}
	}
	switch name {
	case "hello", "set_space_work":
		return nil, omniFail("invalid_request") // a personal identity has no presence
	case "bye":
		if device {
			return nil, omniFail("invalid_request")
		}
		a, f := omniSession(s, id)
		if f != nil {
			return nil, f
		}
		if omniMarkSessionClosed(s.app, a, time.Now()) != nil {
			return nil, omniFail("upstream_unavailable")
		}
		return map[string]any{"id": a.Id}, nil
	}
	if device {
		_, f := omniEnsureImplicit(s, id, "Personal agent", "mm/personal", "")
		return nil, f
	}
	folder, _ := personal["folder"].(string)
	if !omniLabel(folder) {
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
	return omniImplicit(a) && a.GetString("client") == omniPersonalSessionClient
}

// omniOwnPersonalThread: the owner answers, from another session or the
// personal agent, a thread one of their personal sessions opened. The reply returns to
// that personal session (omniReplyDestination) without a receipt: the owner
// is its author.
func omniOwnPersonalThread(s omniScope, parent *core.Record) bool {
	if parent.GetString("from_person") != s.user.Id {
		return false
	}
	a, err := sessionFind(s.app, parent.GetString("from_session"))
	return err == nil && omniPersonalSessionRow(a) && a.GetString("owner") == s.user.Id
}
