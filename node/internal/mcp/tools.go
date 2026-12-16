package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrSessionClosed rejects a caller whose account or credential has changed.
var ErrSessionClosed = errors.New("session closed")

type object = map[string]any

func toolResult(v any) Reply {
	return success(object{"content": []object{{"type": "text", "text": string(raw(v))}}})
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

func str(desc string) object { return object{"type": "string", "description": desc} }
func integer(max int) object { return object{"type": "integer", "minimum": 0, "maximum": max} }
func stringList() object     { return object{"type": "array", "items": object{"type": "string"}} }
func schema(props object, required []string) object {
	return object{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}
func tool(name, desc string, props object, required ...string) object {
	if required == nil {
		required = []string{}
	}
	return object{"name": name, "description": desc, "inputSchema": schema(props, required)}
}
func localTools() []object {
	id := str("UUID of your session opened with mm")
	target := str("UUID of the receiving local session")
	return []object{
		tool("onboard_plan", "Preview project onboarding", object{"company": str("Company slug")}),
		tool("onboard_apply", "Apply an onboarding plan after the user approves it in a terminal with "+ApproveCommand, object{"plan_id": str("Plan ID"), "accept": stringList(), "layout": object{"type": "object", "additionalProperties": object{"enum": []string{"keep", "organize"}}}, "clone": stringList(), "approval_token": str("Single-use approval token for this plan_id, printed by " + ApproveCommand + " when the user runs it")}, "plan_id", "approval_token"),
		tool("onboard_undo", "Undo an onboarding plan's moves", object{"plan_id": str("Plan ID")}, "plan_id"),
		tool("session_info", "Read your local session identity and hub mirroring state", object{"session_id": id}, "session_id"),
		tool("context_static", "Read the fixed context for your session", object{"session_id": id}, "session_id"),
		tool("context_delta", "Read changes to your session context since a hash", object{"session_id": id, "since": str("Previous delta hash")}, "session_id"),
		tool("local_list", "List all local agent sessions running on this computer (including projects outside company hubs): who opened each one (origin_session_id, opened_by), whether the person sees it (visibility desktop) or it runs in the background, its activity (working, idle, done) and when mm closes an idle child (auto_close_at)", object{}),
		tool("local_close", "Close a session you opened (session_start) once you have its result. Its history stays resumable with pi --session <id>.", object{"session_id": id, "target_session_id": target}, "session_id", "target_session_id"),
		tool("local_send", "Send a message to a local session", object{"from_session_id": id, "to_session_id": target, "body": object{"type": "string", "maxLength": 8192}, "reply_to": str("Message ID"), "ask": object{"type": "boolean"}, "steer": schema(object{"mode": object{"type": "string", "enum": []string{"queue", "interrupt"}}}, []string{"mode"})}, "from_session_id", "to_session_id", "body"),
		tool("local_read", "Read your local inbox. Pass the preceding cursor to acknowledge those items before reading.", object{"session_id": id, "cursor": str("Cursor returned by the preceding read"), "wait_s": integer(25)}, "session_id"),
		tool("local_transcript", "Request an excerpt from a local session", object{"from_session_id": id, "to_session_id": target, "max_chars": integer(24000)}, "from_session_id", "to_session_id"),
		tool("spaces_list", "List Spaces on a company hub or joined guest Space Pass", object{"company": str("Company or guest pass slug (see status/companies)"), "project": str("Optional project key filter")}, "company"),
		tool("space_read", "Read messages in a Space on a company hub or joined guest Space Pass", object{"company": str("Company or guest pass slug"), "space_id": str("Space ID"), "since": str("Optional message ID or RFC3339 timestamp cursor")}, "company", "space_id"),
	}
}

var hubTools = []string{"status", "delegate", "await", "search", "session_start", "session_read", "session_steer", "session_stop", "board", "send", "read", "who", "task", "fetch", "projects", "inbox", "reply", "handoff", "acknowledge", "space_work", "space_work_list"}

// connectionBoundTools act only for the session of the MCP connection itself.
var connectionBoundTools = []string{"space_work", "space_work_list"}

const toolsListCacheTTL = 60 * time.Second

func (s *Server) list(ctx context.Context) Reply {
	type catalog []object
	companies := s.companies()
	cacheKey := strings.Join(companies, ",")
	if len(companies) > 0 {
		s.listMu.Lock()
		if s.listKey == cacheKey && !s.listAt.IsZero() && time.Since(s.listAt) < toolsListCacheTTL && len(s.listReply.Result) > 0 {
			cached := s.listReply
			s.listMu.Unlock()
			return cached
		}
		s.listMu.Unlock()
	}
	lists := make([]chan catalog, len(companies))
	for i, slug := range companies {
		ch := make(chan catalog, 1)
		lists[i] = ch
		go func() {
			var v8, legacy struct{ Tools catalog }
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				if reply, err := s.Hub(ctx, slug, "tools/list", object{}); err == nil {
					_ = json.Unmarshal(reply.Result, &v8)
				}
			}()
			go func() {
				defer wg.Done()
				if reply, err := s.Hub(ctx, slug, "tools/list", nil); err == nil {
					_ = json.Unmarshal(reply.Result, &legacy)
				}
			}()
			wg.Wait()
			out := v8.Tools
			if len(out) > 0 {
				for _, t := range legacy.Tools {
					if name, _ := t["name"].(string); slices.Contains([]string{"read", "who", "board", "fetch", "acknowledge", "space_work", "space_work_list"}, name) {
						out = append(out, t)
					}
				}
			}
			ch <- out
		}()
	}
	tools := localTools()
	if len(companies) == 0 {
		tools = withLocalSessionStart(tools, false)
	}
	if len(companies) > 0 {
		tools = append(tools, tool("acknowledge", "Commit delivery of a hub inbox page", object{"session_id": str("UUID of your opened session"), "company": str("Company slug"), "cursor": str("Cursor returned by read or inbox")}, "session_id", "cursor"))
	}
	seen := map[string]bool{"acknowledge": true}
	for _, ch := range lists {
		select {
		case catalog := <-ch:
			for _, t := range catalog {
				name, _ := t["name"].(string)
				input, _ := t["inputSchema"].(map[string]any)
				if !slices.Contains(hubTools, name) || seen[name] || input == nil {
					continue
				}
				props, _ := input["properties"].(map[string]any)
				if props == nil {
					props = object{}
					input["properties"] = props
				}
				props["company"] = str("Company slug; defaults to your session's company")
				if crossCompanyWrite(name) {
					props["cross_company"] = str("Only after the user confirmed sending to another company than your session's: that company's slug")
				}
				props["session_id"] = str("UUID of your session opened with mm")
				required, _ := input["required"].([]any)
				if !slices.Contains(required, any("session_id")) {
					input["required"] = append(required, "session_id")
				}
				tools = append(tools, t)
				seen[name] = true
			}
		case <-ctx.Done():
			return success(object{"tools": tools})
		}
	}
	tools = withLocalSessionStart(tools, seen["session_start"])
	if seen["task"] && !seen["board"] {
		board := tool("board", "Read the project board and active claims", object{
			"company":    str("Company slug; defaults to your session's company"),
			"session_id": str("UUID of your session opened with mm"),
			"project_id": str("Project ID; defaults to your session's project"),
			"limit":      object{"type": "integer", "minimum": 1, "maximum": 100},
		}, "session_id")
		tools = append(tools, board)
	}
	reply := success(object{"tools": tools})
	if len(companies) > 0 && len(seen) > 1 {
		s.listMu.Lock()
		s.listKey = cacheKey
		s.listAt = time.Now()
		s.listReply = reply
		s.listMu.Unlock()
	}
	return reply
}

var uuid = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func arg(args map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(args[key], &value)
	return value
}
func sessionPath(id string) string { return "/v1/sessions/" + id } // validated UUID
func (s *Server) session(ctx context.Context, id string) (company string, ok bool) {
	if !uuid.MatchString(id) {
		return "", false
	}
	b, err := s.Local.do(ctx, http.MethodGet, sessionPath(id), nil, "")
	var v struct {
		ID      string `json:"session_id"`
		Company string `json:"company"`
	}
	if err != nil || json.Unmarshal(b, &v) != nil || v.ID != strings.ToLower(id) {
		return "", false
	}
	return v.Company, true
}
func unknownSession() Reply {
	return toolError("session_closed", "Open your session through this mm and pass its UUID.", nil)
}

func (s *Server) callHub(ctx context.Context, p CallParams) Reply {
	if !slices.Contains(hubTools, p.Name) {
		return rpcError(-32602, "Tool not allowed; call tools/list")
	}
	company, ok := s.session(ctx, arg(p.Arguments, "session_id"))
	if !ok {
		return unknownSession()
	}
	own := company
	if value, exists := p.Arguments["company"]; exists {
		if v := arg(p.Arguments, "company"); v != "" {
			company = v
		} else if string(value) != `""` {
			return toolError("invalid_request", "company must be a slug.", nil)
		}
	}
	candidates := s.companies()
	if company == "" {
		switch len(candidates) {
		case 0:
			return toolError("no_company", "Connect a company before calling a hub tool.", nil)
		case 1:
			company = candidates[0]
		default:
			return toolError("ambiguous_company", "Pass the company argument with one of: "+strings.Join(candidates, ", ")+".", object{"candidates": candidates})
		}
	}
	if !slices.Contains(candidates, company) {
		return toolError("unknown_company", "The selected company is not connected.", nil)
	}
	// Crossing companies (§10 protections): a write from a session of one
	// company into another company's hub needs the user's say-so, echoed as
	// cross_company:"<slug>". mm enforces it for every client.
	confirmed := arg(p.Arguments, "cross_company")
	delete(p.Arguments, "cross_company")
	if own != "" && company != own && crossCompanyWrite(p.Name) {
		if confirmed != company {
			return toolError("cross_company_unconfirmed", "This session works for "+own+"; writing to "+company+" crosses companies. Ask the user to confirm that this goes to "+company+", then call again with cross_company:\""+company+"\".", object{"session_company": own, "target_company": company})
		}
		if s.Audit != nil {
			s.Audit("cross_company", object{"tool": p.Name, "from_company": own, "to_company": company, "session_id": arg(p.Arguments, "session_id")})
		}
	}
	delete(p.Arguments, "company")
	p.Arguments["session_id"] = raw(strings.ToLower(arg(p.Arguments, "session_id")))
	if p.Name == "acknowledge" && arg(p.Arguments, "cursor") == "" {
		return toolError("invalid_request", "Pass the cursor returned by hub inbox delivery.", nil)
	}
	if p.Name == "read" && p.Arguments["cursor"] == nil && p.Arguments["with"] == nil && p.Arguments["v7"] == nil {
		p.Arguments["cursor"] = raw("")
	}

	// _meta from clients is not forwarded: mm chooses the hub wire protocol.
	p.Meta = nil
	reply, err := s.Hub(ctx, company, "tools/call", p)
	if errors.Is(err, ErrSessionClosed) {
		return unknownSession()
	}
	if err != nil {
		return toolError("hub_unavailable", "The selected company's hub did not answer successfully.", nil)
	}
	if p.Name == "read" || p.Name == "inbox" {
		reply = withLabels(reply, company)
	}
	// Older v8 hubs implement board as task(op=board), not as a tool.
	if p.Name == "board" && unknownHubTool(reply.Error) {
		p.Name = "task"
		p.Arguments["op"] = raw("board")
		reply, err = s.Hub(ctx, company, "tools/call", p)
		if err != nil {
			return toolError("hub_unavailable", "The selected company's hub did not answer successfully.", nil)
		}
	}
	return reply
}

func unknownHubTool(b json.RawMessage) bool {
	var e struct {
		Code int
		Data struct{ Code string }
	}
	return json.Unmarshal(b, &e) == nil && e.Code == -32602 && e.Data.Code == "unknown_tool"
}

func (s *Server) callLocal(ctx context.Context, p CallParams) (Reply, bool) {
	a := p.Arguments
	if p.Name == "session_start" {
		// A folder on this computer starts here, without the hub; a project or
		// another device goes through the company hub.
		if arg(a, "cwd") == "" || arg(a, "device") != "" || arg(a, "project_id") != "" {
			return Reply{}, false
		}
		return s.startLocal(ctx, a), true
	}
	var path string
	if isLocalSessionTool(p.Name) {
		id := arg(a, sessionArgument(p.Name))
		if _, ok := s.session(ctx, id); !ok {
			return unknownSession(), true
		}
		path = sessionPath(id)
	}
	method := http.MethodGet
	var body json.RawMessage
	switch p.Name {
	case "onboard_plan":
		path = "/v1/onboard/plan?company=" + url.QueryEscape(arg(a, "company"))
	case "onboard_apply":
		planID := arg(a, "plan_id")
		token := arg(a, "approval_token")
		var verified error = ErrApprovalRejected
		if s.VerifyApproval != nil && token != "" {
			verified = s.VerifyApproval(planID, token)
		}
		if errors.Is(verified, ErrApprovalRejected) {
			return toolError("approval_required", "Applying an onboarding plan requires a single-use approval_token for this plan_id. Ask the user to run "+ApproveCommand+" in a terminal and pass the token it prints.", nil), true
		}
		if verified != nil {
			return toolError("approval_record_failed", "mm could not record the approval; no apply was attempted.", nil), true
		}
		if s.RecordApproval == nil || s.RecordApproval(planID) != nil {
			return toolError("approval_record_failed", "mm could not record the approval; no apply was attempted.", nil), true
		}
		delete(a, "approved_by_user")
		delete(a, "approval_token")
		method, path, body = http.MethodPost, "/v1/onboard/apply", raw(a)
	case "onboard_undo":
		method, path, body = http.MethodPost, "/v1/onboard/undo", raw(a)
	case "session_info":
		// The session lookup above set the request path.
	case "context_static":
		path += "/context/static"
	case "context_delta":
		path += "/context/delta?since=" + url.QueryEscape(arg(a, "since"))
	case "local_list":
		path = "/v1/local/sessions"
	case "local_close":
		target := strings.ToLower(arg(a, "target_session_id"))
		if !uuidPattern.MatchString(target) {
			return toolError("invalid_request", "target_session_id must be a session UUID.", nil), true
		}
		method, path, body = http.MethodPost, "/v1/local/sessions/"+target+"/close", raw(object{"from_session_id": arg(a, "session_id")})
	case "spaces_list":
		company := arg(a, "company")
		if company == "" || strings.ContainsAny(company, "/\\") {
			return toolError("invalid_request", "company slug is required.", nil), true
		}
		path = "/v1/companies/" + url.PathEscape(company) + "/spaces"
		if project := arg(a, "project"); project != "" {
			path += "?project=" + url.QueryEscape(project)
		}
	case "space_read":
		company, spaceID := arg(a, "company"), arg(a, "space_id")
		if company == "" || spaceID == "" || strings.ContainsAny(company+spaceID, "/\\") {
			return toolError("invalid_request", "company and space_id are required.", nil), true
		}
		path = "/v1/companies/" + url.PathEscape(company) + "/conversations/" + url.PathEscape("space:"+spaceID) + "/messages"
		if since := arg(a, "since"); since != "" {
			path += "?since=" + url.QueryEscape(since)
		}
	case "local_send":
		method, path, body = http.MethodPost, "/v1/local/messages", raw(a)
	case "local_transcript":
		if _, ok := a["max_chars"]; !ok {
			a["max_chars"] = raw(24000)
		}
		method, path, body = http.MethodPost, "/v1/local/transcript", raw(a)
	case "local_read":
		path += "/inbox"
		if wait, exists := a["wait_s"]; exists {
			var seconds int
			if json.Unmarshal(wait, &seconds) != nil || string(wait) == "null" || seconds < 0 || seconds > 25 {
				return toolError("invalid_request", "wait_s must be an integer from 0 to 25.", nil), true
			}
			path += "?wait_s=" + string(raw(seconds))
		}
		if cursor := arg(a, "cursor"); cursor != "" {
			if _, err := s.Local.do(ctx, http.MethodPost, sessionPath(arg(a, "session_id"))+"/inbox/ack", raw(object{"cursor": cursor}), ""); err != nil {
				return localFailure(err), true
			}
		}
	default:
		return Reply{}, false
	}
	result, err := s.Local.do(ctx, method, path, body, "")
	if err != nil {
		return localFailure(err), true
	}
	if len(result) == 0 {
		return toolResult(nil), true
	}
	return toolResult(result), true
}

func localFailure(err error) Reply {
	var failure *localError
	if errors.As(err, &failure) && failure.Code != "" {
		return toolError(failure.Code, failure.Message, nil)
	}
	return toolError("local_api_error", "The local API did not answer successfully.", nil)
}
func isLocalSessionTool(name string) bool {
	return slices.Contains([]string{"session_info", "context_static", "context_delta", "local_read", "local_send", "local_transcript", "local_close"}, name)
}
func sessionArgument(name string) string {
	if name == "local_send" || name == "local_transcript" {
		return "from_session_id"
	}
	if isLocalSessionTool(name) || slices.Contains(hubTools, name) {
		return "session_id"
	}
	return ""
}

func crossCompanyWrite(name string) bool {
	return slices.Contains([]string{"send", "delegate", "reply", "task", "session_start", "session_steer", "handoff"}, name)
}
