package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"megamind/node/internal/labels"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrSessionClosed rejects a caller whose account or credential has changed.
var ErrSessionClosed = errors.New("session closed")

type object = map[string]any

func toolResult(text string) Reply {
	return success(object{"content": []object{{"type": "text", "text": text}}})
}
func toolError(code, message string, extra object) Reply {
	if extra == nil {
		extra = object{}
	}
	extra["code"], extra["message"] = code, message
	return success(object{"isError": true, "content": []object{{"type": "text", "text": string(raw(object{"error": extra}))}}})
}

// HubHTTPFailure exposes a hub rejection without forwarding headers or an
// arbitrary upstream HTTP body.
func HubHTTPFailure(status int, code string) Reply {
	if !hubErrorCode.MatchString(code) {
		code = "hub_unavailable"
	}
	return toolError(code, "Hub registration failed: "+http.StatusText(status)+".", object{"status": status})
}

var hubErrorCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// SessionMeta is the _meta key that carries the caller's session to a hub:
// a session is never a tool argument.
const SessionMeta = "megamind/session_id"

var uuid = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

// Local message ids (mm) and hub record ids look different, so wait_for
// and reply_to know where an id lives.
var localMessageID = regexp.MustCompile(`^[A-Z2-7]{26}$`)

func arg(args map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(args[key], &value)
	return value
}
func sessionPath(id string) string { return "/v1/sessions/" + id } // validated UUID

func unbound() Reply {
	return toolError("session_unbound", "This MCP connection is not bound to a session. Connect with mm mcp (stdio), add ?session=<your session UUID> to mm's /mcp URL, or pass session_id.", nil)
}

// identity is the bound session as mm knows it.
type identity struct {
	ID      string `json:"session_id"`
	Company string `json:"company"`
}

func (s *Server) identity(ctx context.Context, id string) (identity, Reply) {
	if !uuid.MatchString(id) {
		return identity{}, unbound()
	}
	b, err := s.Local.do(ctx, http.MethodGet, sessionPath(strings.ToLower(id)), nil, "")
	var v identity
	if err != nil || json.Unmarshal(b, &v) != nil || v.ID != strings.ToLower(id) {
		return identity{}, toolError("session_closed", "mm has no open session "+id+". Reconnect: mm mcp opens one, or open it in mm and bind it with ?session=.", nil)
	}
	return v, Reply{}
}

// localItems reads one of mm's own lists.
func (s *Server) localItems(ctx context.Context, path string) ([]object, error) {
	b, err := s.Local.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	var list struct{ Items []object }
	if json.Unmarshal(b, &list) != nil {
		return nil, errors.New("invalid local list")
	}
	return list.Items, nil
}

// localSessions lists this computer's sessions as the session me sees them:
// those of another account carry other_account.
func (s *Server) localSessions(ctx context.Context, me string) ([]object, error) {
	return s.localItems(ctx, "/v1/local/sessions?from_session_id="+url.QueryEscape(me))
}

// findLocal resolves a session reference among the sessions on this computer:
// a UUID, a unique 6+ hex prefix or a unique label. A prefix or a label only
// matches sessions of the caller's account (me); a full UUID matches any
// session, and mm refuses what another account's session may not receive
// (steer, stop, transcript: not_your_session).
func (s *Server) findLocal(ctx context.Context, me, ref string) (object, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "@") || strings.HasPrefix(ref, "#") || strings.Contains(ref, ":") {
		return nil, false
	}
	list, err := s.localSessions(ctx, me)
	if err != nil {
		return nil, false
	}
	lower := strings.ToLower(ref)
	var match []object
	for _, it := range list {
		id, _ := it["session_id"].(string)
		label, _ := it["label"].(string)
		other, _ := it["other_account"].(bool)
		switch {
		case id == lower:
			return it, true
		case other:
		case len(lower) >= 6 && strings.HasPrefix(id, lower), label != "" && strings.EqualFold(label, ref):
			match = append(match, it)
		}
	}
	if len(match) == 1 {
		return match[0], true
	}
	return nil, false
}

// call runs one tools/call for c after validation and binding.
func (s *Server) call(ctx context.Context, c caller, v view, p CallParams) Reply {
	d := definition(p.Name)
	if d == nil || !v.listed(p.Name) {
		if d != nil {
			return toolError("not_available", p.Name+" is not available on this connection.", object{"hint": "Call tools/list."})
		}
		return rpcError(-32602, "Unknown tool; call tools/list")
	}
	if p.Arguments == nil {
		p.Arguments = map[string]json.RawMessage{}
	}
	if v.unbound && arg(p.Arguments, "session_id") == "" {
		return unbound()
	}
	// With one company no tool lists the company argument, but a session
	// outside it names it to reach the board.
	named, company := p.Arguments["company"]
	if company = company && len(v.companies) == 1 && slices.Contains(d.MMProps, "company"); company {
		delete(p.Arguments, "company")
	}
	// Arguments are checked before mm or a hub does anything.
	if r := validate(v.schemas[p.Name], p.Arguments); r.Result != nil {
		return r
	}
	if company {
		p.Arguments["company"] = named
	}
	if v.unbound {
		// The old Agent extension: its session comes with each call.
		s.aliasHit(unboundSessionHit)
		c.session = strings.ToLower(arg(p.Arguments, "session_id"))
		delete(p.Arguments, "session_id")
	}
	if c.session == "" {
		return unbound()
	}
	me, r := s.identity(ctx, c.session)
	if r.Result != nil {
		return r
	}
	return newTurn(s, me, v, p.Name, p.Arguments).run(ctx)
}

// turn is one call: the bound session, the caller's view and the arguments.
type turn struct {
	s     *Server
	me    identity
	v     view
	args  map[string]json.RawMessage
	name  string
	limit int
}

func newTurn(s *Server, me identity, v view, name string, args map[string]json.RawMessage) *turn {
	t := &turn{s: s, me: me, v: v, args: args, name: name, limit: outputCap}
	if n, err := strconv.Atoi(string(args["max_chars"])); err == nil {
		t.limit = n
	}
	return t
}

func (t *turn) arg(k string) string { return arg(t.args, k) }

func (t *turn) answer(payload any) Reply { return toolResult(fit(payload, t.limit)) }

func (t *turn) local(ctx context.Context, method, path string, body any) Reply {
	var in json.RawMessage
	if body != nil {
		in = raw(body)
	}
	b, err := t.s.Local.do(ctx, method, path, in, "")
	if err != nil {
		return localFailure(err)
	}
	var out any
	if len(b) > 0 {
		_ = json.Unmarshal(b, &out)
	}
	return t.answer(out)
}

// target is the session on this computer that argument k names.
func (t *turn) target(ctx context.Context, k string) (object, bool) {
	return t.s.findLocal(ctx, t.me.ID, t.arg(k))
}

func (t *turn) run(ctx context.Context) Reply {
	switch t.name {
	case "get_status":
		return t.status(ctx)
	case "list_sessions":
		return t.listSessions(ctx)
	case "read_session":
		if target, ok := t.target(ctx, "session"); ok {
			if view := t.arg("view"); view == "" || view == "summary" {
				return t.answer(object{"session": target})
			}
			return t.local(ctx, http.MethodPost, "/v1/local/transcript", object{"from_session_id": t.me.ID, "to_session_id": target["session_id"], "max_chars": min(t.limit, 24000)})
		}
	case "read_inbox":
		if t.arg("with") == "" {
			return t.inbox(ctx)
		}
	case "wait_for":
		return t.waitFor(ctx)
	case "send_message":
		if boardAddress(t.arg("to")) {
			return t.board(ctx)
		}
		if t.arg("company") == "" {
			if target, ok := t.target(ctx, "to"); ok {
				ask := string(t.args["ask"]) == "true"
				return t.local(ctx, http.MethodPost, "/v1/local/messages", object{"from_session_id": t.me.ID, "to_session_id": target["session_id"], "body": t.arg("body"), "reply_to": t.arg("reply_to"), "ask": ask})
			}
		}
		return t.company(ctx, addressed)
	case "start_session":
		if t.arg("project") == "" {
			return t.startLocal(ctx)
		}
	case "steer_session":
		if target, ok := t.target(ctx, "session"); ok {
			mode := t.arg("mode")
			if mode == "" {
				mode = "queue"
			}
			return t.local(ctx, http.MethodPost, "/v1/local/messages", object{"from_session_id": t.me.ID, "to_session_id": target["session_id"], "body": t.arg("input"), "steer": object{"mode": mode}})
		}
	case "stop_session":
		if target, ok := t.target(ctx, "session"); ok {
			return t.local(ctx, http.MethodPost, "/v1/local/sessions/"+target["session_id"].(string)+"/close", object{"from_session_id": t.me.ID})
		}
	case "search_workspace", "list_projects", "list_spaces":
		return t.company(ctx, fanOut)
	case "reply_request":
		if id := t.arg("id"); localMessageID.MatchString(id) {
			return t.reportTask(ctx, id)
		}
		// Listed for this computer's tasks even when no company offers it to
		// this device (read-only role): then a company id goes nowhere.
		if !t.v.hub["reply_request"] {
			return toolError("not_available", "Here reply_request answers only a task from start_session.", object{"hint": "Answer a message with send_message and reply_to."})
		}
	case "delegate_task":
		if boardAddress(t.arg("to")) {
			return t.board(ctx)
		}
		return t.company(ctx, addressed)
	case "read_board":
		// A project or a post id names its company; the board does not.
		if t.arg("project") == "" && t.arg("post") == "" {
			return t.board(ctx)
		}
	}
	return t.company(ctx, firstMatch)
}

// startLocal opens a session in a folder of this computer.
func (t *turn) startLocal(ctx context.Context) Reply {
	if t.arg("cwd") == "" {
		return invalid("cwd", "Pass cwd (a folder on this computer) or project.", "absolute path", "Add cwd.")
	}
	body := object{"from_session_id": t.me.ID, "cwd": t.arg("cwd")}
	for _, k := range []string{"harness", "prompt"} {
		if v := t.arg(k); v != "" {
			body[k] = v
		}
	}
	if string(t.args["worktree"]) == "true" {
		body["worktree"] = true
		if b := t.arg("branch"); b != "" {
			body["worktree"] = object{"branch": b}
		}
	}
	return t.local(ctx, http.MethodPost, "/v1/local/sessions/start", body)
}

// status: the bound session on this computer and, per company, the hub's
// overview. project and company scopes are the hub's alone.
func (t *turn) status(ctx context.Context) Reply {
	if scope := t.arg("scope"); scope == "project" || scope == "company" {
		return t.company(ctx, firstMatch)
	}
	b, err := t.s.Local.do(ctx, http.MethodGet, sessionPath(t.me.ID), nil, "")
	if err != nil {
		return localFailure(err)
	}
	var me any
	_ = json.Unmarshal(b, &me)
	out := object{"session": me}
	if items, err := t.s.localItems(ctx, sessionPath(t.me.ID)+"/inbox"); err == nil {
		out["local_unread"] = len(withoutControls(items))
	}
	if t.v.hub["get_status"] {
		t.fan(ctx, out, t.candidates(), t.publicArgs(), len(t.v.companies))
	}
	return t.answer(out)
}

func (t *turn) listSessions(ctx context.Context) Reply {
	where := t.arg("where")
	out := object{}
	if where != "company" {
		list, err := t.s.localSessions(ctx, t.me.ID)
		if err != nil {
			return localFailure(err)
		}
		if project := t.arg("project"); project != "" {
			list = slices.DeleteFunc(list, func(it object) bool { return it["project_id"] != project })
		}
		// Two lists: the person's Desktop shows only the first, and one
		// total would count sessions they do not see.
		inDesk, outside := []object{}, []object{}
		for _, it := range list {
			if it["visibility"] == "desktop" {
				inDesk = append(inDesk, it)
			} else {
				outside = append(outside, it)
			}
		}
		out["local_desktop"], out["local_outside_desktop"] = inDesk, outside
	}
	if where != "local" && t.v.hub["list_sessions"] {
		args := object{}
		if p := t.arg("project"); p != "" {
			args["project"] = p
		}
		t.fan(ctx, out, t.v.companies, args, len(t.v.companies))
	}
	return t.answer(out)
}

func withoutControls(items []object) []object {
	return slices.DeleteFunc(items, func(it object) bool { return it["control"] != nil })
}

// --- inbox: local and every company, one cursor ---

type inboxCursor struct {
	Local string            `json:"l,omitempty"`
	Hubs  map[string]string `json:"h,omitempty"`
}

func encodeCursor(c inboxCursor) string {
	if c.Local == "" && len(c.Hubs) == 0 {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw(c))
}

func decodeCursor(s string) (inboxCursor, bool) {
	c := inboxCursor{Hubs: map[string]string{}}
	if s == "" {
		return c, true
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	ok := err == nil && json.Unmarshal(b, &c) == nil
	if c.Hubs == nil { // "h": null
		c.Hubs = map[string]string{}
	}
	return c, ok
}

func (t *turn) inbox(ctx context.Context) Reply {
	cursor, ok := decodeCursor(t.arg("cursor"))
	if !ok {
		return invalid("cursor", "Invalid cursor.", "the cursor from the previous read_inbox", "Pass it unchanged, or omit it.")
	}
	wait := 0
	_ = json.Unmarshal(t.args["wait_s"], &wait)
	if cursor.Local != "" {
		if _, err := t.s.Local.do(ctx, http.MethodPost, sessionPath(t.me.ID)+"/inbox/ack", raw(object{"cursor": cursor.Local}), ""); err != nil {
			return localFailure(err)
		}
	}
	companies := []string{}
	if t.v.hub["read_inbox"] {
		companies = t.candidates()
	}
	type page struct {
		items  []any
		cursor string
		err    Reply
	}
	read := func(ctx context.Context, wait int) (page, map[string]page) {
		var mu sync.Mutex
		hubs := map[string]page{}
		var local page
		var wg sync.WaitGroup
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		found := func(p page) {
			// A held read ends when any source has items; a plain read
			// waits for every source, so no page is cut short.
			if wait > 0 && len(p.items) > 0 {
				cancel()
			}
		}
		wg.Go(func() {
			path := sessionPath(t.me.ID) + "/inbox"
			if wait > 0 {
				path += "?wait_s=" + strconv.Itoa(min(wait, 25))
			}
			b, err := t.s.Local.do(ctx, http.MethodGet, path, nil, "")
			var p struct {
				Items  []object
				Cursor string
			}
			if err == nil && json.Unmarshal(b, &p) == nil {
				for _, it := range withoutControls(p.Items) {
					local.items = append(local.items, it)
				}
				local.cursor = p.Cursor
			}
			found(local)
		})
		for _, slug := range companies {
			wg.Go(func() {
				args := object{"cursor": cursor.Hubs[slug]}
				if wait > 0 {
					args["wait_s"] = wait
				}
				result, r := t.hub(ctx, slug, "read_inbox", args)
				var p page
				if r.Result != nil {
					p.err = r
				} else if m, ok := result.(map[string]any); ok {
					p.items, _ = m["items"].([]any)
					p.cursor, _ = m["cursor"].(string)
					labelItems(p.items, slug)
				}
				mu.Lock()
				hubs[slug] = p
				mu.Unlock()
				found(p)
			})
		}
		wg.Wait()
		return local, hubs
	}
	local, hubs := read(ctx, 0)
	total := len(local.items)
	for _, p := range hubs {
		total += len(p.items)
	}
	if total == 0 && wait > 0 {
		// Hub pages already acknowledged by this call keep their new cursor.
		for slug, p := range hubs {
			if p.cursor != "" {
				cursor.Hubs[slug] = p.cursor
			}
		}
		local, hubs = read(ctx, wait)
	}
	next := inboxCursor{Local: local.cursor, Hubs: map[string]string{}}
	items := local.items
	errs := object{}
	for _, slug := range companies {
		p := hubs[slug]
		if p.err.Result != nil {
			errs[slug] = hubErrorObject(p.err)
		}
		if p.cursor != "" {
			next.Hubs[slug] = p.cursor
		} else if c := cursor.Hubs[slug]; c != "" && len(p.items) == 0 {
			next.Hubs[slug] = c
		}
		items = append(items, p.items...)
	}
	out := object{"items": items, "cursor": encodeCursor(next)}
	if len(errs) > 0 {
		out["errors"] = errs
	}
	return t.answer(out)
}

func labelItems(items []any, company string) {
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			if l, _, ok := labels.Hub(m, company); ok {
				m["label"] = l
			}
		}
	}
}

// --- wait_for ---

func (t *turn) waitFor(ctx context.Context) Reply {
	var ids []string
	_ = json.Unmarshal(t.args["ids"], &ids)
	timeout := 25
	_ = json.Unmarshal(t.args["timeout_s"], &timeout)
	var localIDs, hubIDs []string
	for _, id := range ids {
		if localMessageID.MatchString(id) || uuid.MatchString(id) {
			localIDs = append(localIDs, id)
		} else {
			hubIDs = append(hubIDs, id)
		}
	}
	out := object{}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ready, pending := []any{}, []any{}
	if len(hubIDs) > 0 {
		wg.Go(func() {
			_, result, r := t.firstHub(ctx, t.candidates(), "wait_for", object{"ids": hubIDs, "timeout_s": timeout})
			mu.Lock()
			defer mu.Unlock()
			if r.Result != nil {
				out["error"] = hubErrorObject(r)
				pending = append(pending, stringsToAny(hubIDs)...)
				return
			}
			m, _ := result.(map[string]any)
			maps.Copy(out, m)
			done, _ := m["ready"].([]any)
			left, _ := m["pending"].([]any)
			ready, pending = append(ready, done...), append(pending, left...)
		})
	}
	if len(localIDs) > 0 {
		wg.Go(func() {
			done, left := t.waitLocal(ctx, localIDs, time.Duration(timeout)*time.Second)
			mu.Lock()
			defer mu.Unlock()
			ready = append(ready, done...)
			pending = append(pending, stringsToAny(left)...)
		})
	}
	wg.Wait()
	out["ready"], out["pending"] = ready, pending
	return t.answer(out)
}

func stringsToAny(list []string) []any {
	out := make([]any, len(list))
	for i, s := range list {
		out[i] = s
	}
	return out
}

// reportTask answers a task another session on this computer gave this one
// with start_session.
func (t *turn) reportTask(ctx context.Context, id string) Reply {
	outcome := t.arg("status")
	switch outcome {
	case "declined":
		outcome = "failed"
	case "cancelled":
		return invalid("status", "Only the session that gave the task can end it.", "done or failed", "Use stop_session to stop a session you started.")
	}
	if (outcome == "done" || outcome == "failed") && strings.TrimSpace(t.arg("result")) == "" {
		return invalid("result", "done and failed need a result.", "the answer or the reason", "Add result.")
	}
	_, err := t.s.Local.do(ctx, http.MethodPost, sessionPath(t.me.ID)+"/result", raw(object{"task_id": id, "outcome": outcome, "text": t.arg("result")}), "")
	var failure *localError
	if errors.As(err, &failure) && failure.Code == "not_found" {
		return toolError("not_found", "You have no task "+id+".", object{"hint": "Answer a message with send_message and reply_to."})
	}
	if err != nil {
		return localFailure(err)
	}
	return t.answer(object{"id": id, "status": t.arg("status")})
}

// waitLocal waits for answers to local messages (an inbox item replying to
// the id), for the tasks this session gave with start_session (by task or
// session id) and for other local sessions to finish their turn.
func (t *turn) waitLocal(ctx context.Context, ids []string, timeout time.Duration) ([]any, []string) {
	deadline := time.Now().Add(timeout)
	var ready []any
	left := slices.Clone(ids)
	done := func(id string, entry object) {
		entry["id"] = id
		ready = append(ready, entry)
		left = slices.DeleteFunc(left, func(v string) bool { return v == id })
	}
	// A list that cannot be read now is read again in the next round.
	for {
		inbox, _ := t.s.localItems(ctx, sessionPath(t.me.ID)+"/inbox")
		for _, it := range inbox {
			if r, _ := it["reply_to"].(string); slices.Contains(left, r) {
				done(r, object{"state": "answered", "reply": it})
			}
		}
		working := map[string]bool{}
		tasks, _ := t.s.localItems(ctx, sessionPath(t.me.ID)+"/tasks")
		for _, task := range tasks {
			endedBy, _ := task["ended_by"].(string)
			for _, key := range []string{"task_id", "session_id"} {
				id, _ := task[key].(string)
				if !slices.Contains(left, id) {
					continue
				}
				if endedBy == "" {
					working[id] = true
					continue
				}
				done(id, object{"state": task["state"], "ended_by": endedBy, "task": task})
			}
		}
		list, _ := t.s.localSessions(ctx, t.me.ID)
		for _, it := range list {
			id, _ := it["session_id"].(string)
			activity, _ := it["activity"].(string)
			if slices.Contains(left, id) && !working[id] && (activity == "idle" || activity == "done") {
				done(id, object{"state": activity, "session": it})
			}
		}
		if len(left) == 0 || !time.Now().Before(deadline) {
			return ready, left
		}
		select {
		case <-ctx.Done():
			return ready, left
		case <-time.After(min(time.Second, time.Until(deadline))):
		}
	}
}

// --- company routing ---

type strategy int

const (
	firstMatch strategy = iota // try the candidate companies until one knows the target
	fanOut                     // ask every candidate, answer by company
	addressed                  // @person and #channel need one company
)

// candidates: the explicit company, else the session's company, else every
// connected company.
func (t *turn) candidates() []string {
	if c := t.arg("company"); c != "" {
		return []string{c}
	}
	if t.me.Company != "" && slices.Contains(t.v.companies, t.me.Company) {
		return []string{t.me.Company}
	}
	return t.v.companies
}

// publicArgs are the arguments a hub takes for this tool: mm's routing
// arguments (company, where) stay here.
func (t *turn) publicArgs() object {
	out := object{}
	for k, v := range t.args {
		if k == "company" || k == "where" {
			continue
		}
		var value any
		_ = json.Unmarshal(v, &value)
		out[k] = value
	}
	return out
}

// boardAddress is the address of the company board.
func boardAddress(to string) bool { return strings.EqualFold(strings.TrimSpace(to), "board") }

// board runs a call on the board of the session's own company, or of the one
// it names. Outside a company mm never guesses which, not even the only one:
// what a personal session writes would be read by colleagues.
func (t *turn) board(ctx context.Context) Reply {
	if t.arg("company") == "" && !slices.Contains(t.v.companies, t.me.Company) {
		if len(t.v.companies) == 0 {
			return t.company(ctx, firstMatch) // no_company
		}
		return toolError("ambiguous_company", "This session belongs to no company; pass company with one of: "+strings.Join(t.v.companies, ", ")+".", object{"field": "company", "candidates": t.v.companies})
	}
	r := t.company(ctx, firstMatch)
	// A server older than the board looks for a session with that name.
	if miss := failureOf(r); miss.Code == "not_found" && miss.Field == "to" {
		return toolError("unsupported_feature", "This company's server has no board yet; it needs an update.", object{"hint": "Use post_note for a project's board, or send_message to a person."})
	}
	return r
}

func (t *turn) company(ctx context.Context, how strategy) Reply {
	candidates := t.candidates()
	if len(candidates) == 0 {
		return toolError("no_company", "No company is connected; this works only on this computer's sessions.", object{"hint": "Use a session from list_sessions."})
	}
	if c := t.arg("company"); c != "" && !slices.Contains(t.v.companies, c) {
		return toolError("unknown_company", "The company "+c+" is not connected.", object{"candidates": t.v.companies})
	}
	args := t.publicArgs()
	switch how {
	case fanOut:
		if len(candidates) == 1 {
			break // its answer alone
		}
		out := object{}
		t.fan(ctx, out, candidates, args, len(candidates))
		return t.answer(out)
	case addressed:
		to := t.arg("to")
		if len(candidates) > 1 && (strings.HasPrefix(to, "@") || strings.HasPrefix(to, "#") || strings.HasPrefix(to, "project:")) {
			return toolError("ambiguous_company", "This session belongs to no company; pass company with one of: "+strings.Join(candidates, ", ")+".", object{"field": "company", "candidates": candidates})
		}
	}
	slug, result, r := t.firstHub(ctx, candidates, t.name, args)
	if r.Result != nil {
		return r
	}
	if m, ok := result.(map[string]any); ok && t.name == "read_inbox" {
		items, _ := m["items"].([]any)
		labelItems(items, slug)
	}
	if t.me.Company != "" && slug != t.me.Company && definition(t.name).Group == "write" && t.s.Audit != nil {
		t.s.Audit("cross_company", object{"tool": t.name, "from_company": t.me.Company, "to_company": slug, "session_id": t.me.ID})
	}
	return t.answer(result)
}

// fan asks every company and puts the answers in out: under "company" when
// there is only one (of), under "companies" by slug with several.
func (t *turn) fan(ctx context.Context, out object, companies []string, args object, of int) {
	all := object{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, slug := range companies {
		wg.Go(func() {
			result, r := t.hub(ctx, slug, t.name, args)
			if r.Result != nil {
				result = object{"error": hubErrorObject(r)}
			}
			mu.Lock()
			defer mu.Unlock()
			all[slug] = result
		})
	}
	wg.Wait()
	if of != 1 {
		if len(all) > 0 {
			out["companies"] = all
		}
		return
	}
	for _, result := range all {
		out["company"] = result
	}
}

// firstHub asks the companies in turn until one knows the target, and says
// which.
func (t *turn) firstHub(ctx context.Context, companies []string, name string, args object) (string, any, Reply) {
	last := toolError("no_company", "No company is connected.", nil)
	for _, slug := range companies {
		result, r := t.hub(ctx, slug, name, args)
		if r.Result == nil {
			return slug, result, Reply{}
		}
		last = r
		if code := failureOf(r).Code; code != "not_found" && code != "unknown_session" {
			break
		}
	}
	return "", nil, last
}

// hub calls one tool on a company hub as the bound session. A failure is
// returned as the Reply to give the model.
func (t *turn) hub(ctx context.Context, slug, name string, args object) (any, Reply) {
	p := CallParams{Name: name, Arguments: map[string]json.RawMessage{}, Meta: raw(object{SessionMeta: t.me.ID})}
	for k, v := range args {
		p.Arguments[k] = raw(v)
	}
	reply, err := t.s.Hub(ctx, slug, "tools/call", p)
	if errors.Is(err, ErrSessionClosed) {
		return nil, toolError("session_closed", "mm could not act for this session on "+slug+"; reconnect it.", nil)
	}
	if err != nil {
		return nil, toolError("hub_unavailable", "The "+slug+" hub did not answer.", nil)
	}
	if len(reply.Error) > 0 {
		return nil, toolError("hub_unavailable", "The "+slug+" hub refused the call; it may be older than this mm.", nil)
	}
	var result struct {
		IsError bool
		Content []struct{ Text string }
	}
	if json.Unmarshal(reply.Result, &result) != nil || len(result.Content) == 0 {
		return nil, toolError("hub_unavailable", "The "+slug+" hub answered nothing usable.", nil)
	}
	if result.IsError {
		return nil, reply
	}
	var payload any
	if json.Unmarshal([]byte(result.Content[0].Text), &payload) != nil {
		payload = result.Content[0].Text
	}
	return payload, Reply{}
}

type toolFailure struct{ Code, Field string }

func failureOf(r Reply) toolFailure {
	var e struct{ Error toolFailure }
	_ = json.Unmarshal([]byte(replyText(r)), &e)
	return e.Error
}

func hubErrorObject(r Reply) any {
	var e struct{ Error any }
	if json.Unmarshal([]byte(replyText(r)), &e) == nil && e.Error != nil {
		return e.Error
	}
	return replyText(r)
}

func replyText(r Reply) string {
	var result struct{ Content []struct{ Text string } }
	if json.Unmarshal(r.Result, &result) != nil || len(result.Content) == 0 {
		return ""
	}
	return result.Content[0].Text
}

func localFailure(err error) Reply {
	var failure *localError
	if errors.As(err, &failure) && failure.Code != "" {
		return toolError(failure.Code, failure.Message, nil)
	}
	return toolError("local_api_error", "The local API did not answer successfully.", nil)
}

// queryBool reads a ?read_only=true style flag.
func queryBool(q url.Values, key string) bool {
	v, _ := strconv.ParseBool(q.Get(key))
	return v
}
