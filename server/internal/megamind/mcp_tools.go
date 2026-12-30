package megamind

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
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

// omniMCPTool runs one tool with the arguments as its caller wrote them;
// follow is the waiting part (outside any transaction); waits names the
// argument with the seconds it holds.
type omniMCPTool struct {
	// before is the slow part of run that needs no transaction.
	before func(s omniScope, a map[string]any) omniScope
	run    func(s omniScope, a map[string]any) (any, *omniFailure)
	follow func(s omniScope, a map[string]any, payload any) any
	waits  string
	// scope is the session control the caller needs to see the tool.
	scope string
}

var omniMCPTools map[string]omniMCPTool

func init() {
	omniMCPTools = map[string]omniMCPTool{
		"get_status":       {run: omniToolStatus},
		"list_sessions":    {run: omniToolWho},
		"read_session":     {run: omniToolReadSession, follow: omniFollowReadSession, waits: "wait_s"},
		"read_inbox":       {run: omniToolReadInbox, follow: omniFollowReadInbox, waits: "wait_s"},
		"wait_for":         {run: omniToolWaitFor, follow: omniFollowWaitFor, waits: "timeout_s"},
		"search_workspace": {run: omniToolSearch},
		"list_projects":    {run: omniToolProjects},
		"read_board":       {run: boardToolRead},
		"send_message":     {run: omniToolSend},
		"reply_request":    {run: omniToolReply},
		"delegate_task":    {run: omniToolDelegate, follow: omniFollowDelegate, waits: "wait_s"},
		"start_session":    {run: omniToolStartSession, follow: omniFollowStartSession, waits: "wait_s", scope: "open"},
		"steer_session":    {run: omniToolSteerSession, scope: "speak"},
		"stop_session":     {run: omniToolStopSession, scope: "close"},
		"read_workers":     {run: workToolRead},
		"start_workers":    {run: workToolStart, scope: "open"},
		"correct_workers":  {run: workToolCorrect, scope: "speak"},
		"end_workers":      {run: workToolEnd, scope: "close"},
		"claim_area":       {run: omniToolClaim},
		"release_area":     {run: omniToolRelease},
		"post_note":        {run: omniToolNote},
		"list_spaces":      {run: omniToolSpaces, scope: omniOwnerScope},
		"read_space":       {run: omniToolReadSpace, scope: omniOwnerScope},
		"set_space_work":   {run: omniToolSpaceWork},
		// Those of the runtimes (omniRuntimeArgs). attachment_upload is also in
		// the catalog, for a client that may attach (omniMCPAttach).
		"attachment_upload": {before: omniScanUpload, run: omniOperatorUpload},
		"hello":             {run: omniToolHello},
		"bye":               {run: omniToolBye},
		"time_report":       {run: omniToolTimeReport},
		"command_result":    {run: omniToolCommandResult},
		// Those of the hive, which mm offers to its sessions alone.
		"hive_look":   {run: hiveToolLook},
		"hive_steer":  {run: hiveToolSteer},
		"hive_land":   {run: hiveToolLand},
		"hive_check":  {run: hiveToolCheck},
		"hive_settle": {run: hiveToolSettle},
	}
	for _, def := range omniMCPDefs {
		if omniMCPTools[def.Name].run == nil {
			panic("mcp_catalog.json: no hub handler for " + def.Name)
		}
	}
}

// omniMCPTitle is the first line of a question, cut to a title.
func omniMCPTitle(body string) string {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(body), "\n", 2)[0])
	if utf8.RuneCountInString(line) > 120 {
		line = string([]rune(line)[:117]) + "..."
	}
	return cmp.Or(line, "Question")
}

// omniToolReadInbox: the caller's inbox page, or one conversation. A cursor is
// the receipt of the page it came with: that page is marked delivered (for every
// kind of session, intake ones included), then the next page is read. The
// receipt's own answer (acknowledged, intake) rides along. A page is cut by
// limit, never by dropping items behind its cursor, so it fits the cap.
func omniToolReadInbox(s omniScope, a map[string]any) (any, *omniFailure) {
	session, f := omniCallerSession(s)
	if f != nil {
		return nil, f
	}
	with := omniArgString(a, "with")
	if with != "" {
		if _, f := omniResolveToRead(s, with); f != nil {
			return nil, omniV8AddressMiss(s, "with", with, f)
		}
	}
	agent, f := omniSession(s, session)
	if f != nil {
		return nil, f
	}
	var receipt map[string]any
	if cursor, given := a["cursor"].(string); given && with != "" {
		return nil, omniFail("invalid_request")
	} else if cursor != "" {
		if receipt, f = omniAcknowledge(s, agent, cursor); f != nil {
			return nil, f
		}
	}
	// A page too long for the caller is read again, shorter. What an OAuth
	// client is given counts as read: only the page it gets.
	limit := omniArgInt(a, "limit", 20)
	for {
		var page map[string]any
		var offered []omniReceiptEntry
		if with != "" {
			page, f = omniReadConversation(s, agent, with, omniArgString(a, "since"), limit)
		} else {
			page, offered, f = omniReadPage(s, agent, min(limit, omniAckBatch))
		}
		if f != nil {
			return nil, f
		}
		n := len(page["items"].([]map[string]any))
		if b, _ := json.Marshal(omniMCPStrip(page)); a["limit"] == nil && !s.full && n > 1 && len(b) > omniMCPOutputCap {
			limit = max(1, n/2)
			continue
		}
		if len(offered) > 0 && s.device.GetString("source") == "oauth" {
			// A personal agent reads through the server, which only returns the
			// cursor to the client: what it was given counts as read.
			if _, f := omniAckReceipt(s, agent, offered); f != nil {
				s.app.Logger().Warn("omni oauth read ack failed", "session_id", session, "error", f.Code)
			}
		}
		maps.Copy(page, receipt)
		return page, nil
	}
}

func omniFollowReadInbox(s omniScope, a map[string]any, payload any) any {
	page, _ := payload.(map[string]any)
	wait := omniArgInt(a, "wait_s", 0)
	if page == nil || wait <= 0 || a["with"] != nil || len(page["items"].([]map[string]any)) > 0 {
		return payload
	}
	id, f := omniCallerSession(s)
	if f != nil {
		return payload
	}
	agent, f := omniSession(s, id)
	if f != nil {
		return payload
	}
	if !s.waitUntil(wait, omniInboxProbe(s, agent, omniDate(time.Now().Add(-time.Second)))) {
		return payload
	}
	if out, f := omniToolReadInbox(s, map[string]any{}); f == nil {
		return out
	}
	return payload
}

// omniToolSpaces is list_spaces.
func omniToolSpaces(s omniScope, a map[string]any) (any, *omniFailure) {
	check(omniCan(s, omniOwnerScope, nil))
	return spaceView(s, "", omniArgString(a, "project"))
}

// omniToolReadSpace: one Space's members and live work, and its messages.
func omniToolReadSpace(s omniScope, a map[string]any) (any, *omniFailure) {
	check(omniCan(s, omniOwnerScope, nil))
	id := omniArgString(a, "space")
	space := must(spaceView(s, id, ""))
	messages := must(personConversation(s, "space:"+id, omniArgString(a, "since")))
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
	if scope := omniMCPTools[def.Name].scope; scope != "" && omniCan(s, scope, nil) != nil {
		return false
	}
	return true
}

// omniMCPRefusal says why a tool the caller does not see is refused.
func omniMCPRefusal(s omniScope, def *omniMCPDef) *omniFailure {
	switch scope := omniMCPTools[def.Name].scope; {
	case omniMCPCallable(s, def):
		return nil
	case def.Group != "read" && s.user.GetString("role") == "readonly":
		return omniFailHint("forbidden", "Your role is read-only.")
	case scope != "" && omniCan(s, scope, nil) != nil:
		return omniCan(s, scope, nil)
	case s.readOnly || s.toolsets != nil:
		return omniFailHint("unsupported_feature", "This connection does not list "+def.Name+".")
	}
	return omniFailHint("unsupported_feature", "This tool is off for this company.")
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
	out, props := maps.Clone(schema), maps.Clone(schema["properties"].(map[string]any))
	maps.DeleteFunc(props, func(k string, _ any) bool { return slices.Contains(drop, k) })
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
	parts := []string{"Megamind connects you with your colleagues and their agent sessions in " + Name(s.app) + ". Your session comes from this connection: never pass session ids."}
	if listed["get_status"] {
		parts = append(parts, "Start with get_status.")
	}
	if listed["send_message"] {
		parts = append(parts, "Address a session id or label, @person, @team, #channel or board (the company board and its teams; see read_board) with send_message.")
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
	"project":              {omniArgID, "project id (letters, digits, - and _; max 64)"},
	"session":              {omniArgAddress6, "session id, 6+ hex prefix or label"},
	"to":                   {omniArgAddress6, "session id, 6+ hex prefix or label, @person, #channel or board"},
	"with":                 {omniArgAddress6, "@person, #channel or session"},
	"body":                 {omniArgBody, "text, 1 to 8192 bytes"},
	"reply_to":             {omniArgRecordID, "15-character message id"},
	"post":                 {omniArgRecordID, "15-character post id"},
	"cursor":               {omniArgCursor, "cursor from the previous read_inbox"},
	"id":                   {omniArgRecordID, "15-character id"},
	"result":               {omniArgResult, "text up to 8192 bytes"},
	"title":                {omniArgTitle, "text, 1 to 200 characters"},
	"query":                {omniAll(omniText(2, 200), omniStringIs(omniNoNUL)), "text, 2 to 200 characters"},
	"ids":                  {omniList(1, 50, omniArgRecordID), "array of 1 to 50 ids"},
	"input":                {omniArgBody, "text, 1 to 8192 bytes"},
	"summary":              {omniAll(omniText(1, omniMessageBodyLimit), omniStringIs(omniNoNUL)), "text, 1 to 8192 bytes"},
	"prompt":               {omniArgResult, "text up to 8192 bytes"},
	"cwd":                  {omniStringIs(omniCwd), "absolute path"},
	"branch":               {omniStringIs(omniBranch), "git branch name"},
	"task":                 {omniAll(omniText(1, 64), omniStringIs(omniNote)), "text, 1 to 64 characters"},
	"areas":                {omniValidAreas, "array of 1 to 20 repo-relative paths, globs or path#symbol"},
	"text":                 {omniAll(omniText(1, 4000), omniStringIs(omniNoNUL)), "text, 1 to 4000 characters"},
	"note":                 {omniAll(omniText(1, 4000), omniStringIs(omniNoNUL)), "text, 1 to 4000 characters"},
	"space":                {omniArgSpaceID, "Space id from list_spaces"},
	"since":                {omniArgChatSince, "message id or RFC3339 time"},
	"goal":                 {spaceWorkText(spaceWorkGoalRunes), "text up to 280 characters"},
	"tasks":                {spaceWorkTasks, "up to 10 {title, state}"},
	"delegate_task.to":     {omniAll(omniText(1, 200), omniStringIs(omniNote)), "session, @person, project:<id> or board"},
	"start_workers.goal":   {omniAll(omniText(1, workerGoalMax), omniStringIs(omniNoNUL)), "text, 1 to 3000 characters"},
	"start_session.branch": {omniValidWorktreeBranch, "safe git branch name (no .., no leading dot, no .lock)"},
}

func omniMCPInvalid(field, message, expected, hint string) *omniFailure {
	f := omniFailField("invalid_request", field, expected, hint)
	f.Message = message
	return f
}

// omniMCPValidate checks arguments against the catalog schema and the value
// rules: unknown keys, missing keys and wrong types fail naming the key.
func omniMCPValidate(def *omniMCPDef, a map[string]any) *omniFailure {
	props, _ := def.InputSchema["properties"].(map[string]any)
	names, keys := slices.Sorted(maps.Keys(props)), slices.Sorted(maps.Keys(a))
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
	if t == "integer" || t == "number" {
		return fmt.Sprintf(t+" %v to %v", schema["minimum"], schema["maximum"])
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
		if form, ok := schema["pattern"].(string); ok && !regexp.MustCompile(form).MatchString(s) {
			return "not of the form " + form
		}
	case "integer", "number":
		f, ok := v.(float64)
		if !ok || schema["type"] == "integer" && f != math.Trunc(f) {
			return fmt.Sprintf("expected %v", map[any]string{"integer": "an integer", "number": "a number"}[schema["type"]])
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
		list := make([]any, len(t))
		for i, value := range t {
			list[i] = value
		}
		return omniMCPStrip(list)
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
				list, isList := value.([]any)
				rows, isRows := value.([]map[string]any)
				if !omniMCPInternal[k] && (isList || isRows) && len(list)+len(rows) == 0 {
					m[k] = []any{}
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
		if k == "project_id" {
			k = "project"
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
