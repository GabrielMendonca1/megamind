package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Compatibility with clients of mm 0.5.0 and older, while they are in the
// field: the Agent (Pi) extension registers /mcp with no ?session= and its
// models pass session_id; `mm mcp` processes started by an older binary keep
// posting the old names with the session in from_session_id or session_id.
//
// aliases is the ONE table of the names mm served before the one tool tree,
// mirroring the hub's (server/internal/megamind/mcp_tools.go omniMCPAliases):
// each maps an old call onto the current tool and its public arguments, which
// then run exactly like a call by the new name. tools/call only; an alias is
// never listed. Hits per old name are counted (mm status --json, mcp_aliases):
// delete an entry after 30 days with zero hits, and the whole file with the
// last one.
//
// An unbound connection (HTTP /mcp without ?session=) is how the old Agent
// extension connects. Its models see only listed tools (Pi's codemode cannot
// call an unlisted one), and its system prompt tells them to pass session_id:
// so that connection lists the current tools with a session_id argument and
// takes the session from it (counted as unboundSessionHit). A bound
// connection (stdio, ?session=) never sees session_id or an alias.

// legacyCall is one old call turned into a current one.
type legacyCall struct {
	name    string
	args    map[string]json.RawMessage
	company string // the old company argument: routing only
	// cursor names where an old raw cursor came from ("local" or "hub"),
	// so it can be wrapped in read_inbox's combined cursor.
	cursor string
	// local is set for an old name with no current tool whose local route
	// still exists: method and path on mm's local API, and the body.
	local func(session string) (method, path string, body any)
	// refusal answers an old name that has nothing to run.
	refusal Reply
}

type alias struct {
	// session is the old argument that named the caller session.
	session string
	to      func(a oldArgs) legacyCall
}

type oldArgs map[string]json.RawMessage

const unboundSessionHit = "session_id (unbound /mcp)"

// call is a call of the current tool name in the company the old call named.
func (a oldArgs) call(name string, args map[string]json.RawMessage) legacyCall {
	return legacyCall{name: name, args: args, company: arg(a, "company")}
}

// pick copies old arguments; "old:new" gives one its current name.
func (a oldArgs) pick(names ...string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, name := range names {
		old, now, moved := strings.Cut(name, ":")
		if !moved {
			now = old
		}
		if v, ok := a[old]; ok && string(v) != "null" {
			out[now] = v
		}
	}
	return out
}

func renamed(name string, args ...string) alias {
	return alias{to: func(a oldArgs) legacyCall { return a.call(name, a.pick(args...)) }}
}

func removed(hint string) alias {
	return alias{to: func(oldArgs) legacyCall {
		return legacyCall{refusal: toolError("removed", "This tool was removed. "+hint, object{"hint": hint})}
	}}
}

// localRoute is an old name with no current tool whose local route still exists.
func localRoute(method string, route func(a oldArgs, session string) (path string, body any)) alias {
	return alias{to: func(a oldArgs) legacyCall {
		return legacyCall{local: func(session string) (string, string, any) {
			path, body := route(a, session)
			return method, path, body
		}}
	}}
}

// inboxPage is an old inbox read by a hub's cursor.
func inboxPage(a oldArgs, args ...string) legacyCall {
	c := a.call("read_inbox", a.pick(args...))
	c.cursor = "hub"
	return c
}

var aliases = map[string]alias{
	// mm's own local tools (0.5.0 and older)
	"local_list":   renamed("list_sessions"),
	"session_info": renamed("get_status"),
	"local_send": {session: "from_session_id", to: func(a oldArgs) legacyCall {
		var steer struct{ Mode string }
		if json.Unmarshal(a["steer"], &steer) == nil && steer.Mode != "" {
			return legacyCall{name: "steer_session", args: map[string]json.RawMessage{"session": a["to_session_id"], "input": a["body"], "mode": raw(steer.Mode)}}
		}
		out := a.pick("to_session_id:to", "body", "reply_to")
		if string(a["ask"]) == "true" {
			out["ask"] = raw(true)
		}
		return legacyCall{name: "send_message", args: out}
	}},
	"local_read": {to: func(a oldArgs) legacyCall {
		return legacyCall{name: "read_inbox", args: a.pick("cursor", "wait_s"), cursor: "local"}
	}},
	"local_transcript": {session: "from_session_id", to: func(a oldArgs) legacyCall {
		out := map[string]json.RawMessage{"session": a["to_session_id"], "view": raw("transcript")}
		if n, err := jsonInt(a["max_chars"]); err == nil && n > 0 {
			out["max_chars"] = raw(min(max(n, 500), 24000))
		}
		return legacyCall{name: "read_session", args: out}
	}},
	"local_close":    renamed("stop_session", "target_session_id:session"),
	"context_static": localRoute(http.MethodGet, func(_ oldArgs, id string) (string, any) { return sessionPath(id) + "/context/static", nil }),
	"context_delta": localRoute(http.MethodGet, func(a oldArgs, id string) (string, any) {
		return sessionPath(id) + "/context/delta?since=" + url.QueryEscape(arg(a, "since")), nil
	}),
	"onboard_plan": localRoute(http.MethodGet, func(a oldArgs, _ string) (string, any) {
		return "/v1/onboard/plan?company=" + url.QueryEscape(arg(a, "company")), nil
	}),
	"onboard_undo": localRoute(http.MethodPost, func(a oldArgs, _ string) (string, any) {
		return "/v1/onboard/undo", object{"plan_id": arg(a, "plan_id")}
	}),
	"onboard_apply": removed("Run mm onboard in a terminal: the user reviews and applies the plan there."),
	"spaces_list":   renamed("list_spaces", "project"),
	"space_read":    renamed("read_space", "space_id:space", "since"),

	// The hub tools mm proxied (v8 names)
	"status": renamed("get_status", "scope", "project_id:project"),
	"who":    renamed("list_sessions", "project_id:project"),
	"send": {to: func(a oldArgs) legacyCall {
		out := a.pick("to", "body", "reply_to", "to_session:to", "project_id:project")
		if v := a["ask"]; len(v) > 0 && (v[0] == '{' || string(v) == "true") {
			out["ask"] = raw(true)
		}
		return a.call("send_message", out)
	}},
	"reply":    renamed("reply_request", "id", "status", "result"),
	"delegate": renamed("delegate_task", "to", "title", "body", "project_id:project"),
	"await": {to: func(a oldArgs) legacyCall {
		if a["ids"] == nil {
			return a.call("read_inbox", a.pick("timeout_s:wait_s"))
		}
		return a.call("wait_for", a.pick("ids", "timeout_s"))
	}},
	"search":        renamed("search_workspace", "query", "in", "project_id:project"),
	"session_read":  renamed("read_session", "session", "view"),
	"session_steer": renamed("steer_session", "session", "input", "mode"),
	"session_stop":  renamed("stop_session", "session", "summary"),
	"session_start": {to: func(a oldArgs) legacyCall {
		out := a.pick("cwd", "project_id:project", "prompt", "harness")
		var worktree struct{ Branch string }
		switch w := a["worktree"]; {
		case string(w) == "true":
			out["worktree"] = raw(true)
		case json.Unmarshal(w, &worktree) == nil && len(w) > 0 && w[0] == '{':
			out["worktree"] = raw(true)
			if worktree.Branch != "" {
				out["branch"] = raw(worktree.Branch)
			}
		}
		return a.call("start_session", out)
	}},
	"board":    renamed("read_board", "project_id:project"),
	"projects": renamed("list_projects", "project_id:project"),
	"task": {to: func(a oldArgs) legacyCall {
		op := arg(a, "op")
		switch op {
		case "claim":
			args := a.pick("task", "areas", "mode", "takeover", "project_id:project")
			if string(a["exclusive"]) == "true" && args["mode"] == nil {
				args["mode"] = raw("exclusive")
			}
			return a.call("claim_area", args)
		case "release":
			return a.call("release_area", a.pick("task", "project_id:project"))
		case "done":
			args := a.pick("task", "text:note", "project_id:project")
			args["done"] = raw(true)
			return a.call("release_area", args)
		case "note", "decision", "blocker":
			args := a.pick("kind", "text", "task", "project_id:project")
			if args["kind"] == nil {
				args["kind"] = raw(op)
			}
			return a.call("post_note", args)
		}
		return a.call("read_board", a.pick("project_id:project"))
	}},
	"inbox": {to: func(a oldArgs) legacyCall { return inboxPage(a, "cursor") }},
	"read":  {to: func(a oldArgs) legacyCall { return inboxPage(a, "with", "cursor") }},
	"acknowledge": {to: func(a oldArgs) legacyCall {
		if arg(a, "cursor") == "" {
			return legacyCall{refusal: invalid("cursor", "Missing cursor.", "the cursor of the page read", "Add cursor.")}
		}
		return inboxPage(a, "cursor")
	}},
	// The old name took either field alone and cleared the other
	// (docs/space-sessions.md); the current tool asks for both.
	"space_work": {to: func(a oldArgs) legacyCall {
		args := map[string]json.RawMessage{"goal": json.RawMessage(`""`), "tasks": json.RawMessage(`[]`)}
		maps.Copy(args, a.pick("goal", "tasks"))
		return a.call("set_space_work", args)
	}},
	"space_work_list": renamed("read_space", "space_id:space"),
	"fetch":           removed("Attachments arrive with their message; read it with read_inbox."),
}

// callAlias runs one call by an old name: the caller session comes from the
// binding, else (unbound) from the old session argument.
func (s *Server) callAlias(ctx context.Context, c caller, v view, old string, a alias, args map[string]json.RawMessage) Reply {
	s.aliasHit(old)
	if args == nil {
		args = map[string]json.RawMessage{}
	}
	key := a.session
	if key == "" {
		key = "session_id"
	}
	id := c.session
	if named := strings.ToLower(arg(args, key)); id == "" {
		id = named
	} else if named != "" && named != id {
		return toolError("not_your_session", "This connection can only act for its own session.", nil)
	}
	lc := a.to(args)
	if lc.refusal.Result != nil {
		return lc.refusal
	}
	if id == "" {
		return unbound()
	}
	me, r := s.identity(ctx, id)
	if r.Result != nil {
		return r
	}
	if lc.local != nil {
		method, path, body := lc.local(me.ID)
		return newTurn(s, me, v, "", nil).local(ctx, method, path, body)
	}
	if old == "space_work_list" && arg(lc.args, "space") == "" {
		// Without a Space the old call listed the session's own.
		b, err := s.Local.do(ctx, http.MethodGet, sessionPath(me.ID)+"/space", nil, "")
		var linked struct {
			Space struct {
				ID string `json:"space_id"`
			} `json:"space"`
			SpaceID string `json:"space_id"`
		}
		_ = json.Unmarshal(b, &linked)
		space := linked.SpaceID
		if space == "" {
			space = linked.Space.ID
		}
		if err != nil || space == "" {
			return toolError("not_linked", "This session is not linked to a Space.", nil)
		}
		lc.args["space"] = raw(space)
	}
	if !v.listed(lc.name) {
		return toolError("not_available", old+" is now "+lc.name+", which this connection does not offer.", object{"hint": "Call tools/list."})
	}
	if r := validate(v.schemas[lc.name], lc.args); r.Result != nil {
		return r
	}
	if lc.company != "" {
		lc.args["company"] = raw(lc.company)
	}
	t := newTurn(s, me, v, lc.name, lc.args)
	if cursor := arg(lc.args, "cursor"); cursor != "" && lc.cursor != "" {
		lc.args["cursor"] = raw(t.legacyCursor(cursor, lc.cursor))
	}
	reply := t.run(ctx)
	if wait, err := jsonInt(args["wait_s"]); old == "delegate" && err == nil && wait > 0 {
		return t.waitDelegated(ctx, reply, min(wait, 50))
	}
	return reply
}

// waitDelegated holds an old delegate call (wait_s) until its task is
// finished: delegate_task, then wait_for. Without an answer in time it
// returns what delegate_task said.
func (t *turn) waitDelegated(ctx context.Context, sent Reply, seconds int) Reply {
	var result struct {
		IsError bool `json:"isError"`
		Content []struct{ Text string }
	}
	var task struct{ ID string }
	if json.Unmarshal(sent.Result, &result) != nil || result.IsError || len(result.Content) == 0 ||
		json.Unmarshal([]byte(result.Content[0].Text), &task) != nil || task.ID == "" {
		return sent
	}
	_, waited, r := t.firstHub(ctx, t.candidates(), "wait_for", object{"ids": []string{task.ID}, "timeout_s": seconds})
	if r.Result != nil {
		return sent
	}
	if out, ok := waited.(map[string]any); ok {
		if ready, _ := out["ready"].([]any); len(ready) > 0 {
			return t.answer(ready[0])
		}
	}
	return sent
}

func jsonInt(b json.RawMessage) (int, error) {
	var n int
	err := json.Unmarshal(b, &n)
	return n, err
}

// legacyCursor wraps a raw cursor from an older mm (a local inbox cursor, or
// one company's hub cursor) in read_inbox's combined cursor; a combined one
// passes unchanged.
func (t *turn) legacyCursor(cursor, from string) string {
	if c, ok := decodeCursor(cursor); ok && (c.Local != "" || len(c.Hubs) > 0) {
		return cursor
	}
	if from == "local" {
		return encodeCursor(inboxCursor{Local: cursor})
	}
	if candidates := t.candidates(); len(candidates) > 0 {
		return encodeCursor(inboxCursor{Hubs: map[string]string{candidates[0]: cursor}})
	}
	return cursor
}

// withSessionArg is the unbound listing: every tool takes the caller's
// session_id, as the old Agent extension tells its models.
func withSessionArg(v view) view {
	for i, t := range v.tools {
		schema := cloneObject(t["inputSchema"].(object))
		props, _ := schema["properties"].(map[string]any)
		if props == nil {
			props = map[string]any{}
			schema["properties"] = props
		}
		props["session_id"] = object{"type": "string", "description": "Your session UUID (session_id in your instructions)."}
		required, _ := schema["required"].([]any)
		schema["required"] = append(required, "session_id")
		name := t["name"].(string)
		v.schemas[name] = schema
		tool := maps.Clone(t)
		tool["inputSchema"] = schema
		v.tools[i] = tool
	}
	v.unbound = true
	return v
}

// --- hits per old name ---

type aliasHit struct {
	Hits int64     `json:"hits"`
	Last time.Time `json:"last"`
}

type aliasHits struct {
	mu    sync.Mutex
	saved time.Time
	// aliasCounts is what the file holds; no names before the first load.
	aliasCounts
}

type aliasCounts struct {
	Since time.Time            `json:"since"`
	Names map[string]*aliasHit `json:"names"`
}

func (s *Server) loadHits() {
	h := &s.hits
	if h.Names != nil {
		return
	}
	b, err := os.ReadFile(s.AliasFile)
	if err != nil || json.Unmarshal(b, &h.aliasCounts) != nil || h.Names == nil {
		h.aliasCounts = aliasCounts{time.Now().UTC(), map[string]*aliasHit{}}
	}
}

// aliasHit counts one call by an old name; the file is written at most once
// a minute (and by AliasReport).
func (s *Server) aliasHit(name string) {
	h := &s.hits
	h.mu.Lock()
	defer h.mu.Unlock()
	s.loadHits()
	hit := h.Names[name]
	if hit == nil {
		hit = &aliasHit{}
		h.Names[name] = hit
	}
	hit.Hits++
	hit.Last = time.Now().UTC()
	if time.Since(h.saved) >= time.Minute {
		s.saveHitsLocked()
	}
}

func (s *Server) saveHitsLocked() {
	h := &s.hits
	h.saved = time.Now()
	if s.AliasFile == "" {
		return
	}
	b, _ := json.Marshal(object{"since": h.Since, "names": h.Names})
	_ = os.MkdirAll(filepath.Dir(s.AliasFile), 0o700)
	_ = os.WriteFile(s.AliasFile, b, 0o600)
}

// AliasNames lists every old name still served, sorted.
func AliasNames() []string {
	names := append(slices.Collect(maps.Keys(aliases)), unboundSessionHit)
	slices.Sort(names)
	return names
}

// AliasReport is mcp_aliases in mm status --json: hits per old name since
// the first count (zero for the unused ones). An entry with zero hits for 30
// days is deleted from the table.
func (s *Server) AliasReport() object {
	h := &s.hits
	h.mu.Lock()
	defer h.mu.Unlock()
	s.loadHits()
	s.saveHitsLocked()
	return h.report()
}

// ReadAliasReport reads the saved counts when the daemon is not running.
func ReadAliasReport(file string) object {
	s := &Server{AliasFile: file}
	s.loadHits()
	return s.hits.report()
}

func (h *aliasHits) report() object {
	names := object{}
	for _, name := range AliasNames() {
		entry := object{"hits": int64(0)}
		if hit := h.Names[name]; hit != nil {
			entry["hits"], entry["last"] = hit.Hits, hit.Last
		}
		names[name] = entry
	}
	return object{"since": h.Since, "names": names, "rule": "delete an old name after 30 days with zero hits"}
}
