package megamind

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The v8 MCP surface (docs/directory-contract.md §8.2): fewer, composed tools
// with argument descriptions, enums, annotations and output schemas, served
// beside the legacy names. A client sees it when it negotiates a protocol
// newer than 2025-03-26 (or asks for it per request); every legacy name stays
// callable with its frozen response shape.

// Protocol revisions this gateway serves, newest first. 2025-03-26 is the
// legacy revision every existing Megamind client pins.
var omniProtocolVersions = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"}

const omniProtocolLegacy = "2025-03-26"
const omniProtocolStateless = "2026-07-28"

// omniV8Surface reports whether a request gets the v8 listing and wire
// formatting: a modern protocol, unless the hub pins MEGAMIND_MCP_SURFACE=v6;
// or an explicit opt-in (header or _meta) on any protocol.
func omniV8Surface(protocol string, optIn bool) bool {
	if optIn {
		return true
	}
	return protocol != omniProtocolLegacy && os.Getenv("MEGAMIND_MCP_SURFACE") != "v6"
}

type omniV8Arg struct {
	name     string
	required bool
	schema   map[string]any
	ok       func(any) bool
	expected string
}

// Accepted but not advertised, to keep tools/list small: the hub derives
// session_id and request_id; the rest are rare refinements a runtime may pass.
var omniV8Unlisted = map[string]bool{"session_id": true, "request_id": true,
	"inbox.kinds": true, "inbox.since": true, "inbox.response_format": true, "session_read.cursor": true, "session_read.response_format": true,
	"delegate.ttl_hours": true, "delegate.project_id": true, "session_start.device": true, "session_start.title": true,
	"handoff.task": true, "search.since": true, "task.repo_key": true, "task.limit": true, "projects.cursor": true, "projects.response_format": true}

func omniV8Hidden(tool, arg string) bool { return omniV8Unlisted[arg] || omniV8Unlisted[tool+"."+arg] }

type omniV8Tool struct {
	title       string
	desc        string
	write       bool
	readOnly    bool
	destructive bool
	idempotent  bool
	args        []omniV8Arg
	output      map[string]any
	run         func(s omniScope, a map[string]any) (any, *omniFailure)
	// follow runs after run committed, outside any transaction: the waiting
	// part of a call (await, wait_s). It re-reads with short queries.
	follow func(s omniScope, a map[string]any, payload any) any
	text   func(p map[string]any) string
	// waits names the argument that may hold the request open (seconds).
	waits string
	// runtime tools are listed only to clients that declare a runtime.
	runtime bool
}

// Schema helpers: each argument carries a short description and, where the
// set is closed, an enum.
func v8str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func v8enum(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": values}
}
func v8int(desc string, min, max int) map[string]any {
	return map[string]any{"type": "integer", "description": desc, "minimum": min, "maximum": max}
}
func v8bool(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func v8list(desc string) map[string]any {
	return map[string]any{"type": "array", "description": desc, "items": map[string]any{"type": "string"}}
}

// v8out is a compact output schema: the top-level keys and their types.
func v8out(props ...string) map[string]any {
	p := map[string]any{}
	for i := 0; i+1 < len(props); i += 2 {
		p[props[i]] = map[string]any{"type": props[i+1]}
	}
	return map[string]any{"type": "object", "properties": p}
}

var (
	v8ArgSession = omniAll(omniText(1, 200), omniStringIs(omniNote))
	v8ArgFormat  = omniEnum("concise", "detailed")
	v8ArgWait    = omniInt(0, 50)
	v8ArgQuery   = omniAll(omniText(2, 200), omniStringIs(omniNoNUL))
	v8ArgIDList  = func(v any) bool { return omniValidIDs(v) }
	v8ArgAreas   = omniValidAreas
	v8FormatArg  = omniV8Arg{"response_format", false, v8enum("detailed adds ids", "concise", "detailed"), v8ArgFormat, "concise or detailed"}
	v8LimitArg   = omniV8Arg{"limit", false, v8int("Default 20", 1, 100), omniArgLimit, "integer 1 to 100"}
	v8CursorArg  = omniV8Arg{"cursor", false, v8str("From the last page"), omniArgCursor, "cursor from a previous answer"}
	v8SessionArg = omniV8Arg{"session_id", false, v8str("Your session UUID"), omniArgUUID, "UUID of one of your sessions, or omit"}
	v8ProjectArg = omniV8Arg{"project_id", false, v8str("Project id"), omniArgID, "project id (see projects)"}
	v8TargetArg  = func(desc string) omniV8Arg {
		return omniV8Arg{"session", true, v8str(desc), v8ArgSession, "session id, 6+ hex ref or label"}
	}
	v8WaitArg     = omniV8Arg{"wait_s", false, v8int("Seconds to wait", 0, 50), v8ArgWait, "integer 0 to 50"}
	v8HarnessArgs = []string{"pi", "claude", "codex"}
)

// omniV8Tools: the target set. send, reply, handoff and inbox share a name
// with a legacy tool; a call that validates as the legacy tool keeps the
// legacy path (omniV8Route).
var omniV8Tools map[string]*omniV8Tool

func init() {
	omniV8Tools = map[string]*omniV8Tool{
		"status": {title: "Status", readOnly: true, idempotent: true,
			desc: `One-call overview. me: your sessions, inbox, asks for you, delegations. project: priority, blockers, people, board, claims. company: everyone working. E.g. {"scope":"project","project_id":"mainframe"}`,
			args: []omniV8Arg{
				{"scope", false, v8enum("Default me", "me", "project", "company"), omniEnum("me", "project", "company"), "me, project or company"},
				v8ProjectArg, v8SessionArg, v8FormatArg},
			output: v8out("company", "string", "me", "object", "sessions", "array", "inbox", "object", "delegations", "array", "project", "object", "people", "array", "board", "array", "claims", "array"),
			run:    omniV8Status, text: omniV8StatusText},
		"projects": {title: "Projects", readOnly: true, idempotent: true,
			desc:   `Projects with priority and blockers; project_id for detail.`,
			args:   []omniV8Arg{v8ProjectArg, v8LimitArg, v8CursorArg, v8FormatArg, v8SessionArg},
			output: v8out("items", "array", "project", "object", "next_cursor", "string"),
			run:    omniV8Projects, text: omniV8ProjectsText},
		"inbox": {title: "Inbox", idempotent: true,
			desc: `What arrived for you, or one conversation (with). Pass cursor back to acknowledge.`,
			args: []omniV8Arg{
				{"with", false, v8str("#channel, @handle or session"), omniArgAddress6, "#channel, @handle, session id, ref or label"},
				v8CursorArg, {"since", false, v8str("Conversation only: message id or RFC3339 instant to continue from"), omniArgChatSince, "record id or RFC3339"},
				v8LimitArg, {"kinds", false, v8list(`["channel"] marks channel items`), omniArgReadKinds, `["channel"]`}, v8SessionArg, v8FormatArg},
			output: v8out("items", "array", "cursor", "string"),
			run:    omniV8Inbox, text: omniV8ItemsText},
		"send": {title: "Send message", write: true,
			desc: `Message #channel, @person or a session; ask makes it a tracked question. E.g. {"to":"@ana","body":"PR is up"}`,
			args: []omniV8Arg{
				{"to", true, v8str("#channel, @handle, session ref or label"), omniArgAddress6, "#channel, @handle, session id, ref or label"},
				{"body", true, v8str("Text"), omniArgBody, "text, 1 to 8192 bytes"},
				{"reply_to", false, v8str("Message id"), omniArgRecordID, "15-character record id"},
				{"ask", false, map[string]any{"type": "object", "description": "Question {title}", "properties": map[string]any{"title": map[string]any{"type": "string"}}, "required": []string{"title"}}, omniValidAsk, "{title}"},
				{"project_id", false, v8str(`Project of a message to @person (default: your session's). "home" for work on their machine outside any project`), omniArgID, "project id, or home"},
				v8SessionArg, {"request_id", false, v8str("Idempotency UUID"), omniArgUUID, "UUID"}},
			output: v8out("id", "string", "to", "object", "status", "string"),
			run:    omniV8Send, text: omniV8SentText},
		"reply": {title: "Reply to an ask", write: true, idempotent: true,
			desc: `Answer an ask or delegation you received, or cancel one you sent.`,
			args: []omniV8Arg{
				{"id", true, v8str("Ask id"), omniArgRecordID, "15-character record id"},
				{"status", true, v8enum("State", "accepted", "declined", "in_progress", "done", "failed", "cancelled"), omniEnum("accepted", "declined", "in_progress", "done", "failed", "cancelled"), "accepted, declined, in_progress, done, failed or cancelled"},
				{"result", false, v8str("Answer"), omniArgResult, "text up to 8192 bytes"}, v8SessionArg},
			output: v8out("id", "string", "status", "string"),
			run:    omniV8Reply, text: omniV8StateText},
		"delegate": {title: "Delegate a task", write: true, waits: "wait_s",
			desc: `Give a task to a session, @person or project:<id> and track it; wait_s waits for the result. E.g. {"to":"project:mainframe","title":"Fix login","body":"...","wait_s":30}`,
			args: []omniV8Arg{
				{"to", true, v8str("Session, @handle or project:<id>"), omniAll(omniText(1, 200), omniStringIs(omniNote)), "session ref, @handle or project:<id>"},
				{"title", true, v8str("Title"), omniArgTitle, "text, 1 to 200 characters"},
				{"body", true, v8str("What to do"), omniArgBody, "text, 1 to 8192 bytes"},
				v8ProjectArg, {"ttl_hours", false, v8int("Expiry in hours (default 24)", 1, 168), omniInt(1, 168), "integer 1 to 168"},
				v8WaitArg, v8SessionArg},
			output: v8out("id", "string", "state", "string", "result", "string"),
			run:    omniV8Delegate, follow: omniV8DelegateFollow, text: omniV8StateText},
		"await": {title: "Await outcomes", readOnly: true, waits: "timeout_s",
			desc: `Wait (max 50 s) for delegation, command or steer ids to finish, or for new inbox items.`,
			args: []omniV8Arg{
				{"ids", false, v8list("Ids to wait for"), v8ArgIDList, "array of 1 to 50 record ids"},
				{"inbox", false, v8bool("Also wake on new inbox items"), omniBool, "boolean"},
				{"since", false, v8str("With inbox: only items strictly after this instant (default: call time)"), omniArgInputAt, "RFC3339 timestamp"},
				{"timeout_s", false, v8int("Default 25", 0, 50), v8ArgWait, "integer 0 to 50"}, v8SessionArg},
			output: v8out("ready", "array", "pending", "array", "pending_steers", "array", "inbox", "integer", "inbox_new", "boolean"),
			run:    omniV8Await, follow: omniV8AwaitFollow, text: omniV8AwaitText},
		"session_read": {title: "Read a session", readOnly: true, waits: "wait_s",
			desc: `Read a session: summary, history, or transcript (your pi sessions). E.g. {"session":"af2b15d0","view":"transcript"}`,
			args: []omniV8Arg{v8TargetArg("Session ref or label"),
				{"view", false, v8enum("Default summary", "summary", "history", "transcript"), omniEnum("summary", "history", "transcript"), "summary, history or transcript"},
				v8LimitArg, v8CursorArg, v8WaitArg, v8FormatArg, v8SessionArg},
			output: v8out("session", "object", "items", "array", "next_cursor", "string", "pending", "object"),
			run:    omniV8SessionRead, follow: omniV8SessionReadFollow, text: omniV8SessionText},
		"session_start": {title: "Start a session", write: true, waits: "wait_s",
			desc: `Start an agent on your online computer in a project (or cwd), optionally in a fresh worktree with a prompt.`,
			args: []omniV8Arg{v8ProjectArg,
				{"cwd", false, v8str("Absolute folder"), omniStringIs(omniCwd), "absolute path"},
				{"harness", false, v8enum("Default pi", v8HarnessArgs...), omniEnum(v8HarnessArgs...), "pi, claude or codex"},
				{"device", false, v8str("Device id (default: any online desktop of yours)"), omniArgRecordID, "15-character device id"},
				{"prompt", false, v8str("First instruction"), omniArgResult, "text up to 8192 bytes"},
				{"title", false, v8str("Session title"), omniArgTitle, "text, 1 to 200 characters"},
				{"worktree", false, omniWorktreeSchema(), omniValidWorktree, "true or {branch?, base?} with safe Git refs"},
				{"origin_session_id", false, v8str("Your origin session UUID (defaults to the caller)"), omniArgUUID, "UUID of one of your sessions"},
				{"origin_session", false, v8str("Alias for origin_session_id (older Agents)"), omniArgUUID, "UUID of one of your sessions"},
				{"request_id", false, v8str("UUID to reuse on retries"), omniArgUUID, "UUID"},
				v8SessionArg, {"wait_s", false, v8int(fmt.Sprintf("Seconds to wait for the child (default %d; 0 skips waiting)", omniV8StartDefaultWait), 0, 50), v8ArgWait, "integer 0 to 50"}},
			output: v8out("command_id", "string", "await_id", "string", "state", "string", "session", "object"),
			run:    omniV8SessionStart, follow: omniV8SessionStartFollow, text: omniV8StateText},
		"session_steer": {title: "Steer a session", write: true,
			desc: `Instruct one of your sessions and await its acknowledgement by id. The item carries the requested queue or interrupt mode.`,
			args: []omniV8Arg{v8TargetArg("Your session ref or label"),
				{"input", true, v8str("Instruction"), omniArgBody, "text, 1 to 8192 bytes"},
				{"mode", false, v8enum("Default queue", "queue", "interrupt"), omniEnum("queue", "interrupt"), "queue or interrupt"}, v8SessionArg},
			output: v8out("delivered", "boolean", "id", "string", "state", "string"),
			run:    omniV8SessionSteer, text: omniV8StateText},
		"session_stop": {title: "Stop a session", write: true, destructive: true, idempotent: true,
			desc: `Close one of your sessions.`,
			args: []omniV8Arg{v8TargetArg("Your session ref or label"),
				{"summary", false, v8str("Recorded as a handoff"), omniAll(omniText(1, omniMessageBodyLimit), omniStringIs(omniNoNUL)), "text"}, v8SessionArg},
			output: v8out("closed", "boolean", "command_id", "string"),
			run:    omniV8SessionStop, text: omniV8StateText},
		"handoff": {title: "Hand off work", write: true,
			desc: `Record your work state (summary, branch, paths); with to, they get it as a tracked ask.`,
			args: []omniV8Arg{
				{"summary", true, v8str("State and next step"), omniAll(omniText(1, omniMessageBodyLimit), omniStringIs(omniNoNUL)), "text, 1 to 8192 bytes"},
				{"to", false, v8str("@handle or session"), omniAll(omniText(1, 200), omniStringIs(omniNote)), "@handle or session ref"},
				{"branch", false, v8str("Git branch"), omniStringIs(omniBranch), "branch name"},
				{"paths", false, v8list("Repo-relative paths"), omniValidPaths, "array of repo-relative paths"},
				{"task", false, v8str("Task reference"), omniAll(omniText(1, 64), omniStringIs(omniNote)), "short text"},
				{"close_me", false, v8bool("End this session"), omniBool, "boolean"}, v8SessionArg},
			output: v8out("id", "string", "ask_id", "string", "to", "object"),
			run:    omniV8Handoff, text: omniV8StateText},
		"search": {title: "Search", readOnly: true, idempotent: true,
			desc: `Find messages, tasks, handoffs, sessions or board entries by words.`,
			args: []omniV8Arg{
				{"query", true, v8str("Words"), v8ArgQuery, "text, 2 to 200 characters"},
				{"in", false, v8enum("Default all", "all", "messages", "tasks", "handoffs", "sessions", "board"), omniEnum("all", "messages", "tasks", "handoffs", "sessions", "board"), "all, messages, tasks, handoffs, sessions or board"},
				v8ProjectArg, {"since", false, v8str("RFC3339 lower bound"), omniArgInputAt, "RFC3339 timestamp"}, v8LimitArg, v8SessionArg},
			output: v8out("hits", "array"),
			run:    omniV8Search, text: omniV8SearchText},
		"task": {title: "Board and claims", write: true,
			desc: `Project board and area claims. claim reserves paths, globs or path#symbol (overlaps refused or shared; both sides told); release; note posts decision/blocker/note; done posts and releases; board reads. E.g. {"op":"claim","project_id":"mainframe","task":"login","areas":["server/auth/"]}`,
			args: []omniV8Arg{
				{"op", true, v8enum("Operation", "claim", "release", "note", "done", "board"), omniEnum("claim", "release", "note", "done", "board"), "claim, release, note, done or board"},
				v8ProjectArg,
				{"task", false, v8str("Task slug"), omniAll(omniText(1, 64), omniStringIs(omniNote)), "text, 1 to 64 characters"},
				{"areas", false, v8list(`e.g. "server/", "web/**/*.ts", "a.go#Fn"`), v8ArgAreas, "array of 1 to 20 repo-relative paths, globs or path#symbol"},
				{"mode", false, v8enum("Default exclusive", "exclusive", "shared"), omniEnum("exclusive", "shared"), "exclusive or shared"},
				{"takeover", false, v8bool("Take over stale claims"), omniBool, "boolean"},
				{"kind", false, v8enum("For note", "decision", "blocker", "note"), omniEnum("decision", "blocker", "note"), "decision, blocker or note"},
				{"text", false, v8str("Entry text"), omniAll(omniText(1, 4000), omniStringIs(omniNoNUL)), "text, 1 to 4000 characters"},
				{"repo_key", false, v8str("Repo key host/owner/name when the project has several"), omniMatch(omniRepoKey), "host/owner/name"},
				v8LimitArg, v8SessionArg},
			output: v8out("claims", "array", "overlaps", "array", "entry", "object", "board", "array"),
			run:    omniV8Task, text: omniV8TaskText},
	}
}

// The runtime tools (lifecycle and plumbing) stay listed only for runtimes.
var omniV8RuntimeTools = []string{"hello", "bye", "time_report", "command_result", "attachment_upload"}

// omniV8Order is the listing order: most used first.
var omniV8Order = []string{"status", "inbox", "send", "reply", "delegate", "await", "session_read", "session_start", "session_steer", "session_stop", "handoff", "search", "projects", "task"}

// omniV8ToolSchemas is the v8 tools/list. Every tool is listed for every
// client; omniCan decides at call time. A legacy client still finds every
// legacy name callable (hidden aliases).
func omniV8ToolSchemas(s omniScope, runtime, legacy bool) []map[string]any {
	tools := make([]map[string]any, 0, len(omniV8Order)+len(omniV8RuntimeTools))
	for _, name := range omniV8Order {
		tool := omniV8Tools[name]
		props := map[string]any{}
		required := []string{}
		for _, arg := range tool.args {
			if omniV8Hidden(name, arg.name) {
				continue
			}
			props[arg.name] = arg.schema
			if arg.required {
				required = append(required, arg.name)
			}
		}
		annotations := map[string]any{"title": tool.title, "readOnlyHint": tool.readOnly, "openWorldHint": false}
		if !tool.readOnly {
			annotations["destructiveHint"] = tool.destructive
			annotations["idempotentHint"] = tool.idempotent
		}
		tools = append(tools, map[string]any{"name": name, "title": tool.title, "description": tool.desc,
			"inputSchema":  map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false},
			"outputSchema": tool.output, "annotations": annotations})
	}
	if runtime || legacy {
		legacyTools := omniToolSchemas(true, s)
		for _, t := range legacyTools {
			name, _ := t["name"].(string)
			if _, shared := omniV8Tools[name]; shared {
				continue
			}
			if legacy || slices.Contains(omniV8RuntimeTools, name) {
				tools = append(tools, t)
			}
		}
	}
	return tools
}

// omniV8Check validates v8 arguments with the failing field, its accepted
// shape and a hint.
func omniV8Check(name string, a map[string]any) *omniFailure {
	tool := omniV8Tools[name]
	known := map[string]bool{}
	for _, arg := range tool.args {
		known[arg.name] = true
		v, ok := a[arg.name]
		if !ok {
			if arg.required {
				f := omniFailHint("invalid_request", "Add "+arg.name+".")
				f.Message = "Missing " + arg.name + "."
				f.Field, f.Expected = arg.name, arg.expected
				return f
			}
			continue
		}
		if !arg.ok(v) {
			f := omniFailHint("invalid_request", "Fix "+arg.name+".")
			f.Message = "Invalid " + arg.name + "."
			f.Field, f.Expected = arg.name, arg.expected
			return f
		}
	}
	for k := range a {
		if !known[k] {
			names := make([]string, 0, len(tool.args))
			for _, arg := range tool.args {
				names = append(names, arg.name)
			}
			f := omniFailHint("invalid_request", "Remove "+k+".")
			f.Message = "Unknown argument " + k + "."
			f.Field, f.Expected = k, "one of: "+strings.Join(names, ", ")
			if near := omniNearest(k, names, 1); len(near) > 0 {
				f.Hint = "Did you mean " + near[0] + "?"
				f.Candidates = near
			}
			return f
		}
	}
	return nil
}

// omniV8Route decides how one tools/call runs: through the legacy table
// (frozen shape) or the v8 handler. Legacy wins whenever the call validates
// as the legacy tool, so an old client never changes path.
func omniV8Route(name string, a map[string]any) (legacy bool, v8 *omniV8Tool) {
	tool, isV8 := omniV8Tools[name]
	_, isLegacy := omniTools[name]
	if isLegacy && (!isV8 || omniCheckArgs(name, a) == nil) {
		return true, nil
	}
	if isV8 {
		return false, tool
	}
	return false, nil
}

// --- implicit caller session and derived idempotency ---

const omniImplicitHarness = "mcp"
const omniImplicitProject = "mcp"

// omniImplicitSessionID is stable per device: a client that never calls
// hello still has one caller identity for sends, asks and its inbox.
func omniImplicitSessionID(device string) string {
	sum := sha256.Sum256([]byte("megamind-mcp-implicit:" + device))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// omniCallerSession returns the session_id the caller passed, or the
// device's implicit session, creating or refreshing its presence row. The
// implicit row is never listed, addressed by ref or label, or routed to.
func omniCallerSession(s omniScope, a map[string]any) (string, *omniFailure) {
	if id := omniArgString(a, "session_id"); id != "" {
		return id, nil
	}
	return omniEnsureImplicit(s, omniImplicitSessionID(s.device.Id), "MCP client", "mcp/implicit", "")
}

// omniPersonalSessionID is the stable caller identity of the device's
// personal sessions (folders outside company projects): mm sends it so that
// a personal session reaches the hub as the owner's agent without a
// presence of its own. Like the implicit session it is never listed,
// addressed or routed to; it is never the desktop (the person typing).
func omniPersonalSessionID(device string) string {
	sum := sha256.Sum256([]byte("megamind-mcp-personal:" + device))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// omniEnsureImplicit creates or refreshes an implicit caller row (harness
// mcp) of this device.
func omniEnsureImplicit(s omniScope, id, label, client, folder string) (string, *omniFailure) {
	now := time.Now()
	agent, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": id})
	if err != nil {
		col, err := s.app.FindCollectionByNameOrId("mm_agents")
		if err != nil {
			return "", omniFail("upstream_unavailable")
		}
		agent = core.NewRecord(col)
		agent.Set("session_id", id)
		agent.Set("registered_at", now)
		agent.Set("status_since", now)
	} else if agent.GetString("device") != s.device.Id || agent.GetString("owner") != s.user.Id {
		return "", omniFail("forbidden")
	} else if !agent.GetBool("closed") && now.Sub(agent.GetDateTime("last_seen").Time()) < 30*time.Second {
		return id, nil
	}
	agent.Set("device", s.device.Id)
	agent.Set("owner", s.user.Id)
	agent.Set("owner_name", omniOwnerName(s.user))
	agent.Set("device_label", s.device.GetString("label"))
	agent.Set("project", omniImplicitProject)
	agent.Set("harness", omniImplicitHarness)
	agent.Set("label", label)
	agent.Set("idle", true)
	agent.Set("closed", false)
	agent.Set("client", client)
	if folder != "" {
		agent.Set("cwd", folder)
	}
	agent.Set("last_seen", now)
	if err := s.app.Save(agent); err != nil {
		return "", omniFail("upstream_unavailable")
	}
	return id, nil
}

// omniImplicit reports a row that only stands for an MCP client without hello.
func omniImplicit(r *core.Record) bool {
	return r != nil && r.GetString("harness") == omniImplicitHarness
}

// omniDerivedRequestID makes a retried call idempotent without a client key:
// the same caller, tool and arguments inside one 60-second window share it.
func omniDerivedRequestID(device, tool string, a map[string]any, now time.Time) string {
	canonical, _ := json.Marshal(a) // map keys are sorted by encoding/json
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%s", device, tool, now.Unix()/60, canonical)))
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// --- failures ---

// omniNearest returns up to n candidates closest to value (case-insensitive
// edit distance, prefix and containment first).
func omniNearest(value string, options []string, n int) []string {
	v := strings.ToLower(strings.TrimLeft(value, "@#"))
	type scored struct {
		s string
		d int
	}
	list := []scored{}
	for _, o := range options {
		lo := strings.ToLower(strings.TrimLeft(o, "@#"))
		d := omniEditDistance(v, lo)
		if strings.HasPrefix(lo, v) || strings.Contains(lo, v) || strings.Contains(v, lo) {
			d = 0
		}
		if d <= max(2, len(v)/2) {
			list = append(list, scored{o, d})
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].d < list[j].d })
	out := []string{}
	for i := 0; i < len(list) && i < n; i++ {
		out = append(out, list[i].s)
	}
	return out
}

func omniEditDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

// omniV8Wire serializes a failure for the v8 wire: the guidance at top level.
// On the legacy wire the pure v8 tools keep their codes but carry guidance
// in detail; legacy names map v8 codes back (omniLegacyCode).
func omniV8WireFailure(f *omniFailure, v8wire, pureV8 bool) *omniFailure {
	if f == nil {
		return nil
	}
	if v8wire {
		if f.Hint == "" {
			f.Hint = omniDefaultHints[f.Code]
		}
		return f
	}
	if !pureV8 {
		return omniLegacyCode(f)
	}
	if f.Hint == "" && f.Field == "" && f.Expected == "" && f.Candidates == nil {
		return f
	}
	legacy := omniLegacyCode(&omniFailure{Code: "_", Message: f.Message, Detail: f.Detail, Field: f.Field, Expected: f.Expected, Hint: f.Hint, Candidates: f.Candidates})
	legacy.Code = f.Code
	return legacy
}

var omniDefaultHints = map[string]string{
	"invalid_request":      "Check the tool's input schema.",
	"not_found":            "Call status or search to find the right id.",
	"forbidden":            "This needs a permission you do not have.",
	"conflict":             "Read the current state and retry.",
	"rate_limited":         "Wait a minute and retry.",
	"no_active_session":    "Start one with session_start.",
	"upstream_unavailable": "Retry shortly.",
	"secret_detected":      "Remove the credential from the text.",
}

// --- concise text ---

const omniV8TextCap = 24000 // about 6,000 tokens

func omniV8Text(tool *omniV8Tool, payload any, format string) string {
	m, _ := payload.(map[string]any)
	if format == "detailed" || tool == nil || tool.text == nil || m == nil {
		raw, _ := json.Marshal(payload)
		return omniV8Cap(string(raw))
	}
	text := tool.text(m)
	if hint := v8get(m, "hint"); hint != "" {
		text += "\nhint: " + hint
	}
	return omniV8Cap(text)
}

func omniV8Cap(text string) string {
	if len(text) <= omniV8TextCap {
		return text
	}
	cut := strings.LastIndex(text[:omniV8TextCap], "\n")
	if cut < 0 {
		cut = omniV8TextCap
	}
	return text[:cut] + "\n[truncated: narrow with limit, project_id or a cursor]"
}

// --- wake bus for await and wait_s ---

// omniWake is closed and replaced on every write a waiter may care about.
// Waiters also re-check on a short tick, so a missed wake only costs latency.
var omniWake = struct {
	sync.Mutex
	ch chan struct{}
}{ch: make(chan struct{})}

func omniWakeAll() {
	omniWake.Lock()
	close(omniWake.ch)
	omniWake.ch = make(chan struct{})
	omniWake.Unlock()
}

func omniWakeChan() <-chan struct{} {
	omniWake.Lock()
	defer omniWake.Unlock()
	return omniWake.ch
}

func omniWakeBind(app core.App) {
	wake := func(e *core.RecordEvent) error { omniWakeAll(); return e.Next() }
	for _, c := range []string{"mm_messages", "mm_requests", omniCommands, "mm_chat_messages", "mm_board", "mm_claims"} {
		app.OnRecordAfterCreateSuccess(c).BindFunc(wake)
		app.OnRecordAfterUpdateSuccess(c).BindFunc(wake)
	}
	// Session creation (e.g. open completing) and closing wake awaiters, but
	// routine last_seen heartbeats on mm_agents must not storm all waiters.
	app.OnRecordAfterCreateSuccess("mm_agents").BindFunc(wake)
	app.OnRecordAfterUpdateSuccess("mm_agents").BindFunc(func(e *core.RecordEvent) error {
		if e.Record != nil && e.Record.GetBool("closed") != e.Record.Original().GetBool("closed") {
			omniWakeAll()
		}
		return e.Next()
	})
}

const (
	omniHeldPerDevice = 4
	omniHeldGlobal    = 256
)

var omniHeld = struct {
	sync.Mutex
	total   int
	devices map[string]int
}{devices: make(map[string]int)}

func omniAcquireHold(device string) (release func()) {
	omniHeld.Lock()
	defer omniHeld.Unlock()
	if omniHeld.total >= omniHeldGlobal || omniHeld.devices[device] >= omniHeldPerDevice {
		return nil
	}
	omniHeld.total++
	omniHeld.devices[device]++
	return func() {
		omniHeld.Lock()
		defer omniHeld.Unlock()
		omniHeld.total--
		omniHeld.devices[device]--
		if omniHeld.devices[device] == 0 {
			delete(omniHeld.devices, device)
		}
	}
}

const (
	// A wake is probed after a short debounce so one burst of writes costs one
	// probe; further wake-driven probes of the same waiter keep a minimum gap.
	omniWakeDebounce = 25 * time.Millisecond
	omniWakeMinGap   = 250 * time.Millisecond
	// Without a wake, waiters re-check only for time-based transitions.
	omniIdlePollStep = 5 * time.Second
)

func (s omniScope) waitUntil(seconds int, check func() bool) bool {
	if seconds <= 0 {
		return check()
	}
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	// Take the wake channel before probing: a write that lands after the probe
	// read its rows still closes this channel.
	wake := omniWakeChan()
	// The immediate probe is needed for every call, even if the hold is refused.
	if check() {
		return true
	}
	release := omniAcquireHold(s.device.Id)
	if release == nil {
		if s.waitLimited != nil {
			*s.waitLimited = true
		}
		return false
	}
	defer release()
	return omniWaitWake(wake, time.Now().Add(omniIdlePollStep), deadline, s.done, check)
}

// omniWaitBetweenProbes waits for check to pass, probing after wakes and at
// next (then every omniIdlePollStep) until the deadline.
func omniWaitBetweenProbes(next, deadline time.Time, done <-chan struct{}, check func() bool) bool {
	return omniWaitWake(omniWakeChan(), next, deadline, done, check)
}

// omniWaitWake probes soon after a wake (omniWakeDebounce) instead of on a
// fixed one-second tick. Under a steady stream of writes one waiter probes at
// most once per omniWakeMinGap; wakes that arrive meanwhile are kept, not lost.
func omniWaitWake(wake <-chan struct{}, next, deadline time.Time, done <-chan struct{}, check func() bool) bool {
	var lastWakeProbe time.Time
	for {
		if !time.Now().Before(deadline) {
			return false
		}
		timer := time.NewTimer(time.Until(minTime(next, deadline)))
		select {
		case <-wake:
			timer.Stop()
			at := time.Now().Add(omniWakeDebounce)
			if floor := lastWakeProbe.Add(omniWakeMinGap); floor.After(at) {
				at = floor
			}
			hold := time.NewTimer(time.Until(minTime(at, deadline)))
			select {
			case <-hold.C:
			case <-done:
				hold.Stop()
				return false
			}
			lastWakeProbe = time.Now()
		case <-timer.C:
		case <-done:
			timer.Stop()
			return false
		}
		wake = omniWakeChan()
		if check() {
			return true
		}
		next = time.Now().Add(omniIdlePollStep)
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
