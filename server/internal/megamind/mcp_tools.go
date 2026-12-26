package megamind

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/pocketbase/core"
)

// The MCP tools of a hub: the company subset of the one Megamind catalog
// (contract/mcp-tools.json, copied here as mcp_catalog.json). mm serves the
// same tools with the same names, schemas and annotations; it adds only the
// local routing arguments (mm_props). The list is filtered per caller, so
// every listed tool is callable by that caller.

//go:embed mcp_catalog.json
var omniMCPCatalogJSON []byte

type omniMCPDef struct {
	Name         string         `json:"name"`
	Group        string         `json:"group"`
	Toolsets     []string       `json:"toolsets"`
	Serves       []string       `json:"serves"`
	CompanyProps []string       `json:"company_props"`
	MMProps      []string       `json:"mm_props"`
	AttachProps  []string       `json:"attach_props"`
	Feature      string         `json:"feature"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"inputSchema"`
	Annotations  map[string]any `json:"annotations"`
}

// omniMCPDefs is the hub subset, in catalog order, without mm-only props.
var omniMCPDefs = func() []*omniMCPDef {
	var catalog struct {
		Tools []*omniMCPDef `json:"tools"`
	}
	if err := json.Unmarshal(omniMCPCatalogJSON, &catalog); err != nil {
		panic("mcp_catalog.json: " + err.Error())
	}
	out := []*omniMCPDef{}
	for _, def := range catalog.Tools {
		if !slices.Contains(def.Serves, "company") {
			continue
		}
		props, _ := def.InputSchema["properties"].(map[string]any)
		for _, p := range def.MMProps {
			delete(props, p)
		}
		out = append(out, def)
	}
	return out
}()

func omniMCPDefByName(name string) *omniMCPDef {
	for _, def := range omniMCPDefs {
		if def.Name == name {
			return def
		}
	}
	return nil
}

// omniRuntimeTools are called by runtimes (mm, the desktop app) and never
// listed to models. They keep their own argument table (omniTools).
var omniRuntimeTools = []string{"hello", "bye", "time_report", "command_result", "attachment_upload"}

// omniMCPTool runs one catalog tool: in turns the public arguments into the
// internal arguments of run; follow is the waiting part (outside any
// transaction); waits names the internal argument with the seconds it holds.
type omniMCPTool struct {
	in     func(a map[string]any) map[string]any
	run    func(s omniScope, a map[string]any) (any, *omniFailure)
	follow func(s omniScope, a map[string]any, payload any) any
	waits  string
	// scope is the session control the caller needs to see the tool.
	scope string
}

func omniMCPRename(a map[string]any, pairs ...string) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		if v, ok := out[pairs[i]]; ok {
			delete(out, pairs[i])
			out[pairs[i+1]] = v
		}
	}
	return out
}

func omniMCPProject(a map[string]any) map[string]any {
	return omniMCPRename(a, "project", "project_id")
}

func omniMCPTaskOp(op string) func(a map[string]any) map[string]any {
	return func(a map[string]any) map[string]any {
		out := omniMCPProject(a)
		out["op"] = op
		return out
	}
}

var omniMCPTools map[string]*omniMCPTool

func init() {
	omniMCPTools = map[string]*omniMCPTool{
		"get_status": {in: func(a map[string]any) map[string]any {
			out := omniMCPProject(a)
			out["response_format"] = "detailed"
			return out
		}, run: omniV8Status},
		"list_sessions":    {in: omniMCPProject, run: omniToolWho},
		"read_session":     {in: omniMCPReadSessionArgs, run: omniV8SessionRead, follow: omniV8SessionReadFollow, waits: "wait_s"},
		"read_inbox":       {in: func(a map[string]any) map[string]any { return a }, run: omniMCPReadInbox, follow: omniMCPReadInboxFollow, waits: "wait_s"},
		"wait_for":         {in: func(a map[string]any) map[string]any { return a }, run: omniV8Await, follow: omniV8AwaitFollow, waits: "timeout_s"},
		"search_workspace": {in: omniMCPProject, run: omniV8Search},
		"list_projects":    {in: omniMCPProject, run: omniMCPListProjects},
		"read_board":       {in: omniMCPTaskOp("board"), run: boardToolRead},
		"send_message":     {in: omniMCPSendArgs, run: omniSendTool},
		"reply_request":    {in: func(a map[string]any) map[string]any { return a }, run: omniV8Reply},
		"delegate_task":    {in: omniMCPProject, run: omniV8Delegate, follow: omniV8DelegateFollow, waits: "wait_s"},
		"start_session":    {in: omniMCPStartArgs, run: omniV8SessionStart, follow: omniV8SessionStartFollow, waits: "wait_s", scope: "open"},
		"steer_session":    {in: func(a map[string]any) map[string]any { return a }, run: omniV8SessionSteer, scope: "speak"},
		"stop_session":     {in: func(a map[string]any) map[string]any { return a }, run: omniV8SessionStop, scope: "close"},
		"claim_area":       {in: omniMCPTaskOp("claim"), run: omniV8Task},
		"release_area":     {in: omniMCPReleaseArgs, run: omniV8Task},
		"post_note":        {in: omniMCPTaskOp("note"), run: omniV8Task},
		"list_spaces": {in: omniMCPProject, run: func(s omniScope, a map[string]any) (any, *omniFailure) {
			if f := omniCan(s, omniOwnerScope, nil); f != nil {
				return nil, f
			}
			return spaceView(s, "", omniArgString(a, "project_id"))
		}, scope: omniOwnerScope},
		"read_space":     {in: func(a map[string]any) map[string]any { return omniMCPRename(a, "space", "space_id") }, run: omniMCPReadSpace, scope: omniOwnerScope},
		"set_space_work": {in: func(a map[string]any) map[string]any { return a }, run: omniToolSpaceWork},
		// Served by the runtime path (omniRuntimeTools) with its own checks;
		// listed here only for a client that may attach (omniMCPAttach).
		"attachment_upload": {in: func(a map[string]any) map[string]any { return a }, run: omniOperatorUpload},
	}
	for _, def := range omniMCPDefs {
		if omniMCPTools[def.Name] == nil {
			panic("mcp_catalog.json: no hub handler for " + def.Name)
		}
	}
}

func omniMCPReadSessionArgs(a map[string]any) map[string]any {
	out := omniMCPRename(a)
	delete(out, "max_chars") // applied to the answer
	return out
}

func omniMCPSendArgs(a map[string]any) map[string]any {
	out := omniMCPRename(a, "project", "project_id")
	delete(out, "ask")
	if a["ask"] == true {
		out["ask"] = map[string]any{"title": omniMCPTitle(omniArgString(a, "body"))}
	}
	return out
}

// omniMCPTitle is the first line of a question, cut to a title.
func omniMCPTitle(body string) string {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(body), "\n", 2)[0])
	if utf8.RuneCountInString(line) > 120 {
		line = string([]rune(line)[:117]) + "..."
	}
	if line == "" {
		line = "Question"
	}
	return line
}

func omniMCPStartArgs(a map[string]any) map[string]any {
	out := omniMCPRename(a, "project", "project_id")
	delete(out, "branch")
	delete(out, "worktree")
	if a["worktree"] == true {
		if branch := omniArgString(a, "branch"); branch != "" {
			out["worktree"] = map[string]any{"branch": branch}
		} else {
			out["worktree"] = true
		}
	}
	return out
}

func omniMCPReleaseArgs(a map[string]any) map[string]any {
	out := omniMCPRename(a, "project", "project_id", "note", "text")
	delete(out, "done")
	out["op"] = "release"
	if a["done"] == true {
		out["op"] = "done"
	}
	return out
}

// read_inbox: the caller's inbox page, or one conversation. A cursor is the
// receipt of the page it came with: that page is marked delivered (for every
// kind of session, intake ones included), then the next page is read. The
// receipt's own answer (acknowledged, intake) rides along. A page is cut by
// limit, never by dropping items behind its cursor, so it fits the cap.
func omniMCPReadInbox(s omniScope, a map[string]any) (any, *omniFailure) {
	read := map[string]any{"session_id": a["session_id"]}
	for _, k := range []string{"with", "cursor", "kinds", "since", "limit"} {
		if v, ok := a[k]; ok {
			read[k] = v
		}
	}
	var receipt map[string]any
	if cursor := omniArgString(a, "cursor"); cursor != "" && a["with"] == nil {
		session, f := omniCallerSession(s, a)
		if f != nil {
			return nil, f
		}
		out, f := omniToolAcknowledge(s, map[string]any{"session_id": session, "cursor": cursor})
		if f != nil {
			return nil, f
		}
		receipt, _ = out.(map[string]any)
		read["cursor"] = ""
	}
	page := func(out any, f *omniFailure) (any, *omniFailure) {
		if m, ok := out.(map[string]any); ok && f == nil {
			for k, v := range receipt {
				if _, taken := m[k]; !taken {
					m[k] = v
				}
			}
		}
		return out, f
	}
	if a["limit"] != nil {
		return page(omniV8Inbox(s, read))
	}
	// A page too long for the caller is read again, shorter. What an OAuth
	// client is given counts as read, so only the page it gets may count.
	sizing := s
	sizing.sizing = true
	limit := 20
	for {
		read["limit"] = float64(limit)
		out, f := omniV8Inbox(sizing, read)
		if f != nil {
			return page(out, f)
		}
		got := out.(map[string]any)
		n := omniMCPItems(got["items"])
		if b, _ := json.Marshal(omniMCPStrip(out)); s.full || limit == 1 || len(b) <= omniMCPOutputCap || n <= 1 {
			if cursor := omniArgString(got, "cursor"); cursor != "" && a["with"] == nil && s.device.GetString("source") == "oauth" {
				if session, f := omniCallerSession(s, a); f == nil {
					if _, f := omniToolAcknowledge(s, map[string]any{"session_id": session, "cursor": cursor}); f != nil {
						s.app.Logger().Warn("omni oauth read ack failed", "session_id", session, "error", f.Code)
					}
				}
			}
			return page(out, nil)
		}
		limit = max(1, n/2)
	}
}

func omniMCPReadInboxFollow(s omniScope, a map[string]any, payload any) any {
	page, _ := payload.(map[string]any)
	wait := omniArgInt(a, "wait_s", 0)
	if page == nil || wait <= 0 || a["with"] != nil || omniMCPItems(page["items"]) > 0 {
		return payload
	}
	id, f := omniCallerSession(s, a)
	if f != nil {
		return payload
	}
	agent, f := omniSession(s, id)
	if f != nil {
		return payload
	}
	if !s.waitUntil(wait, omniV8InboxProbe(s, agent, omniDate(time.Now().Add(-time.Second)))) {
		return payload
	}
	next := map[string]any{"session_id": a["session_id"], "cursor": page["cursor"]}
	if out, f := omniMCPReadInbox(s, next); f == nil {
		return out
	}
	return payload
}

func omniMCPItems(v any) int {
	switch list := v.(type) {
	case []map[string]any:
		return len(list)
	case []any:
		return len(list)
	}
	return 0
}

// list_projects: every visible project (one page), or one project's detail.
// Full-format callers (mm) also get the repos to map folders.
func omniMCPListProjects(s omniScope, a map[string]any) (any, *omniFailure) {
	if a["project_id"] != nil {
		return omniV8Projects(s, a)
	}
	args := map[string]any{"limit": float64(500)}
	if s.full {
		args["response_format"] = "detailed"
		out, f := omniToolProjectsList(s, args)
		if page, ok := out.(map[string]any); ok {
			delete(page, "next_cursor")
		}
		return out, f
	}
	out, f := omniV8Projects(s, args)
	if page, ok := out.(map[string]any); ok {
		delete(page, "next_cursor")
	}
	return out, f
}

// read_space: one Space's members and live work, and its messages.
func omniMCPReadSpace(s omniScope, a map[string]any) (any, *omniFailure) {
	if f := omniCan(s, omniOwnerScope, nil); f != nil {
		return nil, f
	}
	id := omniArgString(a, "space_id")
	space, f := spaceView(s, id, "")
	if f != nil {
		return nil, f
	}
	messages, f := personConversation(s, "space:"+id, omniArgString(a, "since"))
	if f != nil {
		return nil, f
	}
	return map[string]any{"space": space, "messages": messages}, nil
}

// --- listing ---

// omniMCPCallable reports whether caller s can use the tool, so that the
// list shows only what the caller can call.
func omniMCPCallable(s omniScope, def *omniMCPDef) bool {
	if def.Group != "read" && (s.readOnly || s.user != nil && s.user.GetString("role") == "readonly") {
		return false
	}
	if s.toolsets != nil && !slices.ContainsFunc(def.Toolsets, func(t string) bool { return slices.Contains(s.toolsets, t) }) {
		return false
	}
	if def.Feature == "spaces" && !spaceSessionsEnabled(s.app) {
		return false
	}
	if def.Feature == "attach" && !omniMCPAttach(s) {
		return false
	}
	if scope := omniMCPTools[def.Name].scope; scope != "" && !omniCanControl(s, scope) {
		return false
	}
	return true
}

// omniMCPAttach reports a client that may send files to its owner's own
// sessions: an OAuth client granted attach (a personal agent). Only it lists
// attachment_upload and send_message's attachment_ids.
func omniMCPAttach(s omniScope) bool {
	return s.device != nil && s.device.GetString("source") == "oauth" && omniCan(s, "attach", nil) == nil
}

func omniMCPList(s omniScope) []map[string]any {
	tools := []map[string]any{}
	attach := omniMCPAttach(s)
	for _, def := range omniMCPDefs {
		if !omniMCPCallable(s, def) {
			continue
		}
		schema := def.InputSchema
		if len(def.AttachProps) > 0 && !attach {
			schema = omniMCPWithout(schema, def.AttachProps)
		}
		tools = append(tools, map[string]any{"name": def.Name, "description": def.Description, "inputSchema": schema, "annotations": def.Annotations})
	}
	return tools
}

// omniMCPWithout is a copy of schema without the given properties.
func omniMCPWithout(schema map[string]any, drop []string) map[string]any {
	out := map[string]any{}
	for k, v := range schema {
		out[k] = v
	}
	props := map[string]any{}
	for k, v := range schema["properties"].(map[string]any) {
		if !slices.Contains(drop, k) {
			props[k] = v
		}
	}
	out["properties"] = props
	return out
}

// omniMCPInstructions describe the listed tools only (under 600 characters).
func omniMCPInstructions(s omniScope) string {
	listed := map[string]bool{}
	for _, def := range omniMCPDefs {
		if omniMCPCallable(s, def) {
			listed[def.Name] = true
		}
	}
	return omniMCPInstructionText(s.app, listed)
}

func omniMCPInstructionText(app core.App, listed map[string]bool) string {
	parts := []string{"Megamind connects you with your colleagues and their agent sessions in " + Name(app) + ". Your session comes from this connection: never pass session ids."}
	if listed["get_status"] {
		parts = append(parts, "Start with get_status.")
	}
	if listed["send_message"] {
		parts = append(parts, "Address a session id or label, @person, #channel or board (the company board; see read_board) with send_message.")
	}
	if listed["read_inbox"] {
		parts = append(parts, "read_inbox returns what was sent to you; pass its cursor back to mark the page delivered.")
	}
	if listed["reply_request"] {
		parts = append(parts, "Answer an ask with reply_request (done in one call).")
	}
	if listed["claim_area"] {
		parts = append(parts, "Claim shared paths with claim_area before editing and release_area when done.")
	}
	if !listed["send_message"] {
		parts = append(parts, "This connection is read-only.")
	}
	return strings.Join(parts, " ")
}

// --- validation (before any database access) ---

// omniMCPChecks are the value rules a JSON Schema cannot say, by tool.prop or
// by prop for every tool.
var omniMCPChecks = map[string]struct {
	ok       func(any) bool
	expected string
}{
	"project":                {omniArgID, "project id (letters, digits, - and _; max 64)"},
	"session":                {v8ArgSession, "session id, 6+ hex prefix or label"},
	"to":                     {omniArgAddress6, "session id, 6+ hex prefix or label, @person, #channel or board"},
	"with":                   {omniArgAddress6, "@person, #channel or session"},
	"body":                   {omniArgBody, "text, 1 to 8192 bytes"},
	"reply_to":               {omniArgRecordID, "15-character message id"},
	"post":                   {omniArgRecordID, "15-character post id"},
	"cursor":                 {omniArgCursor, "cursor from the previous read_inbox"},
	"id":                     {omniArgRecordID, "15-character id"},
	"result":                 {omniArgResult, "text up to 8192 bytes"},
	"title":                  {omniArgTitle, "text, 1 to 200 characters"},
	"query":                  {v8ArgQuery, "text, 2 to 200 characters"},
	"ids":                    {v8ArgIDList, "array of 1 to 50 ids"},
	"input":                  {omniArgBody, "text, 1 to 8192 bytes"},
	"summary":                {omniAll(omniText(1, omniMessageBodyLimit), omniStringIs(omniNoNUL)), "text, 1 to 8192 bytes"},
	"prompt":                 {omniArgResult, "text up to 8192 bytes"},
	"cwd":                    {omniStringIs(omniCwd), "absolute path"},
	"branch":                 {omniStringIs(omniBranch), "git branch name"},
	"task":                   {omniAll(omniText(1, 64), omniStringIs(omniNote)), "text, 1 to 64 characters"},
	"areas":                  {v8ArgAreas, "array of 1 to 20 repo-relative paths, globs or path#symbol"},
	"text":                   {omniAll(omniText(1, 4000), omniStringIs(omniNoNUL)), "text, 1 to 4000 characters"},
	"note":                   {omniAll(omniText(1, 4000), omniStringIs(omniNoNUL)), "text, 1 to 4000 characters"},
	"space":                  {omniArgSpaceID, "Space id from list_spaces"},
	"since":                  {omniArgChatSince, "message id or RFC3339 time"},
	"goal":                   {spaceWorkText(spaceWorkGoalRunes), "text up to 280 characters"},
	"tasks":                  {spaceWorkTasks, "up to 10 {title, state}"},
	"delegate_task.to":       {omniAll(omniText(1, 200), omniStringIs(omniNote)), "session, @person, project:<id> or board"},
	"start_session.branch":   {omniValidWorktreeBranch, "safe git branch name (no .., no leading dot, no .lock)"},
	"search_workspace.query": {v8ArgQuery, "text, 2 to 200 characters"},
}

func omniMCPInvalid(field, message, expected, hint string) *omniFailure {
	f := omniFailHint("invalid_request", hint)
	f.Message, f.Field, f.Expected = message, field, expected
	return f
}

// omniMCPValidate checks arguments against the catalog schema and the value
// rules: unknown keys, missing keys and wrong types fail naming the key.
func omniMCPValidate(def *omniMCPDef, a map[string]any) *omniFailure {
	props, _ := def.InputSchema["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for k := range props {
		names = append(names, k)
	}
	sort.Strings(names)
	keys := make([]string, 0, len(a))
	for k := range a {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if props[k] == nil {
			f := omniMCPInvalid(k, "Unknown argument "+k+".", "one of: "+strings.Join(names, ", "), "Remove "+k+".")
			if near := omniNearest(k, names, 1); len(near) > 0 {
				f.Hint, f.Candidates = "Remove "+k+"; did you mean "+near[0]+"?", near
			}
			return f
		}
	}
	required, _ := def.InputSchema["required"].([]any)
	for _, r := range required {
		if k, _ := r.(string); a[k] == nil {
			return omniMCPInvalid(k, "Missing "+k+".", omniMCPExpected(props[k]), "Add "+k+".")
		}
	}
	for _, k := range keys {
		schema, _ := props[k].(map[string]any)
		if problem := omniMCPSchemaProblem(schema, a[k]); problem != "" {
			return omniMCPInvalid(k, "Invalid "+k+": "+problem+".", omniMCPExpected(schema), "Fix "+k+".")
		}
		check, ok := omniMCPChecks[def.Name+"."+k]
		if !ok {
			check, ok = omniMCPChecks[k]
		}
		if ok && !check.ok(a[k]) {
			return omniMCPInvalid(k, "Invalid "+k+".", check.expected, "Fix "+k+".")
		}
	}
	return nil
}

func omniMCPExpected(v any) string {
	schema, _ := v.(map[string]any)
	if enum, ok := schema["enum"].([]any); ok {
		values := []string{}
		for _, e := range enum {
			values = append(values, fmt.Sprint(e))
		}
		return "one of: " + strings.Join(values, ", ")
	}
	t, _ := schema["type"].(string)
	if t == "integer" {
		return fmt.Sprintf("integer %v to %v", schema["minimum"], schema["maximum"])
	}
	return t
}

// omniMCPSchemaProblem validates the JSON Schema subset the catalog uses.
func omniMCPSchemaProblem(schema map[string]any, v any) string {
	if schema == nil {
		return "not allowed"
	}
	num := func(k string) (float64, bool) { f, ok := schema[k].(float64); return f, ok }
	switch schema["type"] {
	case "string":
		s, ok := v.(string)
		if !ok {
			return "expected a string"
		}
		if n, ok := num("maxLength"); ok && float64(utf8.RuneCountInString(s)) > n {
			return fmt.Sprintf("longer than %v characters", n)
		}
		if n, ok := num("minLength"); ok && float64(utf8.RuneCountInString(s)) < n {
			return fmt.Sprintf("shorter than %v characters", n)
		}
	case "integer":
		f, ok := v.(float64)
		if !ok || f != math.Trunc(f) {
			return "expected an integer"
		}
		if n, ok := num("minimum"); ok && f < n {
			return fmt.Sprintf("below %v", n)
		}
		if n, ok := num("maximum"); ok && f > n {
			return fmt.Sprintf("above %v", n)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return "expected true or false"
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return "expected an array"
		}
		if n, ok := num("minItems"); ok && float64(len(list)) < n {
			return fmt.Sprintf("fewer than %v items", n)
		}
		if n, ok := num("maxItems"); ok && float64(len(list)) > n {
			return fmt.Sprintf("more than %v items", n)
		}
		items, _ := schema["items"].(map[string]any)
		for _, item := range list {
			if p := omniMCPSchemaProblem(items, item); p != "" {
				return "item " + p
			}
		}
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return "expected an object"
		}
		props, _ := schema["properties"].(map[string]any)
		for k, value := range m {
			if p := omniMCPSchemaProblem(asMap(props[k]), value); p != "" {
				return k + " " + p
			}
		}
		required, _ := schema["required"].([]any)
		for _, r := range required {
			if k, _ := r.(string); m[k] == nil {
				return "missing " + k
			}
		}
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, v) {
		return "not one of the allowed values"
	}
	return ""
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

// --- answers ---

// omniMCPOutputCap bounds every model-facing answer (characters of JSON).
const omniMCPOutputCap = 16000

// omniMCPInternal are record fields no model needs.
var omniMCPInternal = map[string]bool{"collectionId": true, "collectionName": true, "expand": true, "request_id": true, "notified_status": true, "notified_at": true, "previous_request_id": true}

// omniMCPStrip drops nulls, empty strings, lists and objects and internal
// fields, recursively.
func omniMCPStrip(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, value := range t {
			if omniMCPInternal[k] {
				continue
			}
			if s := omniMCPStrip(value); !omniMCPEmpty(s) {
				out[k] = s
			}
		}
		return out
	case []map[string]any:
		out := []any{}
		for _, value := range t {
			if s := omniMCPStrip(value); !omniMCPEmpty(s) {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := []any{}
		for _, value := range t {
			if s := omniMCPStrip(value); !omniMCPEmpty(s) {
				out = append(out, s)
			}
		}
		return out
	case nil, string, bool, float64, int, int64:
		return t
	}
	// Other types (string lists, records projected by helpers): through JSON.
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var generic any
	if json.Unmarshal(b, &generic) != nil {
		return nil
	}
	return omniMCPStrip(generic)
}

func omniMCPEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

// omniMCPFit renders a payload for a model: stripped and within limit
// characters. Long texts are cut first, then the longest list loses its tail
// with a note; nothing is cut silently.
func omniMCPFit(payload any, limit int) string {
	v := omniMCPStrip(payload)
	// An empty top-level list says that nothing is there: keep it.
	if m, ok := v.(map[string]any); ok {
		if top, ok := payload.(map[string]any); ok {
			for k, value := range top {
				if omniMCPInternal[k] {
					continue
				}
				switch l := value.(type) {
				case []any:
					if len(l) == 0 {
						m[k] = []any{}
					}
				case []map[string]any:
					if len(l) == 0 {
						m[k] = []any{}
					}
				}
			}
		}
	}
	b, _ := json.Marshal(v)
	if len(b) <= limit {
		return string(b)
	}
	for _, keep := range []int{2000, 500} {
		v = omniMCPCutStrings(v, keep)
		if b, _ = json.Marshal(v); len(b) <= limit {
			return string(b)
		}
	}
	if m, ok := v.(map[string]any); ok {
		totals := map[string]int{}
		for len(b) > limit {
			key := omniMCPLongestKey(m)
			list, _ := m[key].([]any)
			if len(list) <= 1 {
				break
			}
			if totals[key] == 0 {
				totals[key] = len(list)
			}
			m[key] = list[:max(1, len(list)*3/4)]
			m["truncated"] = fmt.Sprintf("showing %d of %d %s; narrow the request or page with its cursor", len(m[key].([]any)), totals[key], key)
			b, _ = json.Marshal(m)
		}
	}
	if len(b) <= limit {
		return string(b)
	}
	marker := fmt.Sprintf("\n[truncated: %d of %d characters shown; narrow the request]", limit, len(b))
	cut := string(b[:limit])
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + marker
}

func omniMCPLongestKey(m map[string]any) string {
	key, n := "", -1
	for k, v := range m {
		if l, ok := v.([]any); ok && len(l) > n {
			key, n = k, len(l)
		}
	}
	return key
}

func omniMCPCutStrings(v any, keep int) any {
	switch t := v.(type) {
	case map[string]any:
		for k, value := range t {
			t[k] = omniMCPCutStrings(value, keep)
		}
		return t
	case []any:
		for i, value := range t {
			t[i] = omniMCPCutStrings(value, keep)
		}
		return t
	case string:
		if r := []rune(t); len(r) > keep {
			return string(r[:keep]) + fmt.Sprintf("…[+%d characters]", len(r)-keep)
		}
	}
	return v
}

// --- the single alias table of earlier tool names ---

// omniMCPAlias turns a call by an earlier name (v6, v8 and the hidden legacy
// names) into a call of a current tool: the current name and its public
// arguments, checked like any call. The old refinements a client in the field
// still sends (attachments, limit, kinds, ...) ride along as extras, checked
// by omniMCPExtraChecks; anything else is dropped.
type omniMCPAlias func(app core.App, a map[string]any) (name string, args map[string]any)

// omniMCPAliasExtras names, per old name, the old arguments that keep their
// meaning on the current tool.
var omniMCPAliasExtras = map[string][]string{
	"send":           {"human", "hold_when_offline", "attachments", "attachment_ids", "project_id", "ask"},
	"read":           {"limit", "kinds", "since"},
	"inbox":          {"limit", "kinds", "since"},
	"chat_read":      {"limit", "since"},
	"delegate":       {"project_id", "ttl_hours", "wait_s"},
	"request_create": {"project_id", "ttl_hours"},
	"session_start":  {"device", "title", "origin_session_id", "origin_session", "wait_s"},
	"session_open":   {"device", "title"},
	"session_read":   {"limit", "cursor", "wait_s"},
	"search":         {"since", "limit"},
	"task":           {"repo_key", "limit"},
	"board":          {"limit"},
}

var omniMCPExtraChecks = map[string]func(any) bool{
	"human": omniBool, "hold_when_offline": omniBool, "attachments": omniOperatorAttachmentShape, "attachment_ids": omniOperatorAttachmentIDs,
	"project_id": omniArgID, "ask": omniValidAsk, "limit": omniArgLimit, "kinds": omniArgReadKinds, "since": omniArgChatSince,
	"ttl_hours": omniInt(1, 168), "device": omniArgRecordID, "title": omniArgTitle, "origin_session_id": omniArgUUID,
	"origin_session": omniArgUUID, "wait_s": omniInt(0, 50), "cursor": omniArgCursor, "repo_key": omniMatch(omniRepoKey),
}

// omniMCPExtras are the extras of one old call, each checked.
func omniMCPExtras(old string, a map[string]any) (map[string]any, *omniFailure) {
	out := map[string]any{}
	for _, k := range omniMCPAliasExtras[old] {
		v, ok := a[k]
		if !ok {
			continue
		}
		if !omniMCPExtraChecks[k](v) {
			return nil, omniMCPInvalid(k, "Invalid "+k+".", "the value "+old+" accepted", "Fix "+k+".")
		}
		out[k] = v
	}
	return out, nil
}

func omniMCPPick(a map[string]any, pairs ...string) map[string]any {
	out := map[string]any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if v, ok := a[pairs[i]]; ok && v != nil {
			out[pairs[i+1]] = v
		}
	}
	return out
}

func omniMCPTo(name string, pairs ...string) omniMCPAlias {
	return func(_ core.App, a map[string]any) (string, map[string]any) { return name, omniMCPPick(a, pairs...) }
}

// omniMCPAliases is the ONE table of old names (alias=zero30: delete an entry
// after 30 days with zero hits in /api/health). tools/call only, never listed.
var omniMCPAliases = map[string]omniMCPAlias{
	// v8 names (mm before this catalog)
	"status": omniMCPTo("get_status", "scope", "scope", "project_id", "project"),
	"inbox":  omniMCPTo("read_inbox", "with", "with", "cursor", "cursor"),
	"read":   omniMCPTo("read_inbox", "with", "with", "cursor", "cursor"),
	"chat_read": func(app core.App, a map[string]any) (string, map[string]any) {
		out := omniMCPPick(a, "channel", "with")
		with, _ := out["with"].(string)
		if with == "" {
			with = Tenant(app)
		}
		out["with"] = omniMCPChannel(app, with)
		return "read_inbox", out
	},
	"acknowledge": omniMCPTo("read_inbox", "cursor", "cursor"),
	"send":        omniMCPAliasSend,
	"chat_post": func(app core.App, a map[string]any) (string, map[string]any) {
		out := omniMCPPick(a, "to", "to", "body", "body", "reply_to", "reply_to")
		out["to"] = omniMCPChannel(app, omniArgString(a, "to"))
		if to := omniArgString(a, "to_session"); to != "" {
			out["to"] = to
		}
		return "send_message", out
	},
	"reply":          omniMCPTo("reply_request", "id", "id", "status", "status", "result", "result"),
	"request_update": omniMCPTo("reply_request", "id", "id", "status", "status", "result", "result"),
	"delegate":       omniMCPTo("delegate_task", "to", "to", "title", "title", "body", "body"),
	"request_create": omniMCPTo("delegate_task", "to", "to", "title", "title", "body", "body"),
	"await": func(app core.App, a map[string]any) (string, map[string]any) {
		if a["ids"] == nil {
			return "read_inbox", omniMCPPick(a, "timeout_s", "wait_s")
		}
		return "wait_for", omniMCPPick(a, "ids", "ids", "timeout_s", "timeout_s")
	},
	"operator_command_status": func(app core.App, a map[string]any) (string, map[string]any) {
		return "wait_for", map[string]any{"ids": []any{a["command_id"]}, "timeout_s": float64(0)}
	},
	"session_read": omniMCPTo("read_session", "session", "session", "view", "view"),
	"session_transcript": func(app core.App, a map[string]any) (string, map[string]any) {
		return "read_session", map[string]any{"session": a["session_id"], "view": "transcript"}
	},
	"session_start": omniMCPAliasStart,
	"session_open":  omniMCPAliasStart,
	"session_steer": omniMCPTo("steer_session", "session", "session", "input", "input", "mode", "mode"),
	"session_stop":  omniMCPTo("stop_session", "session", "session", "summary", "summary"),
	"session_close": func(app core.App, a map[string]any) (string, map[string]any) {
		return "stop_session", map[string]any{"session": a["session_id"]}
	},
	"search":          omniMCPTo("search_workspace", "query", "query", "in", "in", "project_id", "project"),
	"projects":        omniMCPTo("list_projects", "project_id", "project"),
	"projects_list":   omniMCPTo("list_projects"),
	"priorities_list": omniMCPTo("list_projects"),
	"requests_list": func(core.App, map[string]any) (string, map[string]any) {
		return "get_status", map[string]any{"scope": "me"}
	},
	"who":          omniMCPTo("list_sessions", "project_id", "project"),
	"list_agents":  omniMCPTo("list_sessions", "project_id", "project"),
	"chat_members": omniMCPTo("list_sessions"),
	"board":        omniMCPTo("read_board", "project_id", "project"),
	"task": func(app core.App, a map[string]any) (string, map[string]any) {
		switch omniArgString(a, "op") {
		case "claim":
			return "claim_area", omniMCPPick(a, "task", "task", "areas", "areas", "mode", "mode", "takeover", "takeover", "project_id", "project")
		case "release":
			return "release_area", omniMCPPick(a, "task", "task", "project_id", "project")
		case "done":
			out := omniMCPPick(a, "task", "task", "text", "note", "project_id", "project")
			out["done"] = true
			return "release_area", out
		case "note":
			return "post_note", omniMCPPick(a, "kind", "kind", "text", "text", "task", "task", "project_id", "project")
		}
		return "read_board", omniMCPPick(a, "project_id", "project")
	},
	"spaces": func(app core.App, a map[string]any) (string, map[string]any) {
		if a["space_id"] != nil {
			return "read_space", omniMCPPick(a, "space_id", "space")
		}
		return "list_spaces", omniMCPPick(a, "project_id", "project")
	},
	"space_read": omniMCPTo("read_space", "space_id", "space", "since", "since"),
	// The old name takes either field alone and clears the other
	// (docs/space-sessions.md); the new one asks for both.
	"space_work": func(_ core.App, a map[string]any) (string, map[string]any) {
		out := map[string]any{"goal": "", "tasks": []any{}}
		maps.Copy(out, omniMCPPick(a, "goal", "goal", "tasks", "tasks"))
		return "set_space_work", out
	},
	"space_work_list": omniMCPTo("read_space", "space_id", "space"),
	"register_agent":  func(app core.App, a map[string]any) (string, map[string]any) { return "hello", a },
}

// omniMCPChannel spells a bare chat address (chat_post, chat_read: the
// company channel's name or a person's handle) as #channel or @handle.
func omniMCPChannel(app core.App, to string) string {
	if to == "" || strings.HasPrefix(to, "#") || strings.HasPrefix(to, "@") || strings.Contains(to, ":") || omniUUID.MatchString(to) {
		return to
	}
	if to == Tenant(app) {
		return "#" + to
	}
	return "@" + to
}

func omniMCPAliasSend(app core.App, a map[string]any) (string, map[string]any) {
	out := omniMCPPick(a, "to", "to", "body", "body", "reply_to", "reply_to")
	if _, ok := a["ask"].(map[string]any); ok {
		out["ask"] = true
	}
	if to := omniArgString(a, "to_session"); to != "" {
		out["to"] = to
	}
	return "send_message", out
}

func omniMCPAliasStart(app core.App, a map[string]any) (string, map[string]any) {
	out := omniMCPPick(a, "cwd", "cwd", "project_id", "project", "prompt", "prompt", "harness", "harness")
	switch w := a["worktree"].(type) {
	case bool:
		out["worktree"] = w
	case map[string]any:
		out["worktree"] = true
		if b := omniArgString(w, "branch"); b != "" {
			out["branch"] = b
		}
	}
	return "start_session", out
}

// omniMCPAliasCaller is the caller session an old call named in its
// arguments (session tools named their target there instead).
func omniMCPAliasCaller(old string, a map[string]any) string {
	switch old {
	case "session_close", "session_transcript", "register_agent":
		return ""
	case "request_create":
		return omniArgString(a, "from_session")
	}
	return omniArgString(a, "session_id")
}
