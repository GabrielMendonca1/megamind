package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

// MCPHub enlists the current account's device without exposing its bearer to
// the local API. Use the same HTTP transport and denial handling as the engine.
// The call holds a hub proxy lease, so device removal, bearer replacement,
// sign-out or an account switch cancels it like a proxied request.
func (e *Engine) MCPHub(ctx context.Context, slug, method string, params any) (mcp.Reply, error) {
	lease, err := e.mcpLease(ctx, slug, method, params)
	if err != nil {
		var upstream *remote.ToolError
		if errors.As(err, &upstream) && (len(upstream.Result) > 0 || len(upstream.RPCError) > 0) {
			return mcp.Reply{Result: upstream.Result, Error: upstream.RPCError}, nil
		}
		var status *remote.StatusError
		if errors.As(err, &status) {
			return mcp.HubHTTPFailure(status.Status, status.Code), nil
		}
		return mcp.Reply{}, err
	}
	defer lease.Close()

	if method == "tools/call" {
		if p, ok := params.(mcp.CallParams); ok {
			if held, ok := e.maybeHoldOutbox(ctx, slug, lease, p); ok {
				return held, nil
			}
		}
	}

	reply, err := mcp.CallHub(lease.ctx, e.hub.HTTP, lease.Company.MCPURL, lease.bearer, method, lease.callParams(params))
	var status mcp.HubHTTPError
	if errors.As(err, &status) && (int(status) == http.StatusUnauthorized || int(status) == http.StatusForbidden) {
		e.hubDenied(lease.account, slug, lease.bearer)
	}
	return reply, err
}

func (e *Engine) mcpLease(ctx context.Context, slug, method string, params any) (*HubProxy, error) {
	switch method {
	case "initialize", "tools/list", "skills/list", "skills/get", "resources/read":
		e.mu.Lock()
		account := e.st.Active
		e.mu.Unlock()
		return e.OpenHubProxy(ctx, account, slug)
	}
	p, ok := params.(mcp.CallParams)
	var id string
	if !ok || method != "tools/call" || json.Unmarshal(p.Arguments["session_id"], &id) != nil {
		return nil, mcp.ErrSessionClosed
	}
	s, err := e.findSession(ctx, strings.ToLower(id))
	if err != nil {
		return nil, mcp.ErrSessionClosed
	}
	lease, ok := e.sessionLease(ctx, s, slug)
	if !ok {
		return nil, mcp.ErrSessionClosed
	}
	cred := lease.credential()
	s.op.Lock()
	defer s.op.Unlock()
	e.sessions.mu.Lock()
	live := e.sessions.all[s.in.ID] == s
	e.sessions.mu.Unlock()
	if !live {
		lease.Close()
		return nil, mcp.ErrSessionClosed
	}
	if s.personal() {
		// A personal session (no company project) never registers on a
		// company hub, not even hidden: it calls as this device's own hub
		// identity (its desktop presence session) and leaves no trace of
		// itself there. Presence tools are refused instead of rewritten.
		if presenceTool[p.Name] || inboxTool(p) || lease.dev == nil || lease.dev.Session == "" {
			lease.Close()
			return nil, &remote.ToolError{Code: "personal_session", Result: personalSessionRefusal(slug)}
		}
		// The device presence is normally kept by its inbox runner; make
		// sure the hub knows it before the first call.
		if _, seen := e.features.get(s.account, slug); !seen {
			payload, err := e.hub.CallTool(lease.ctx, lease.Company, lease.bearer, "hello", e.desktopHelloArgs(s.account, slug, lease.dev.Session))
			if err != nil {
				lease.Close()
				return nil, err
			}
			e.features.set(s.account, slug, payload)
		}
		lease.asDevice = lease.dev.Session
		return lease, nil
	}
	if !s.selfPresence() && s.hubs[slug].state.State != "mirrored" {
		err := e.sendSessionPresence(lease.ctx, s, slug, cred, false, s.hubs[slug].registered)
		s.recordHello(slug, err)
		if err != nil {
			lease.Close()
			return nil, err
		}
	}
	return lease, nil
}

// presenceTool are hub tools that register, describe or end the calling
// session itself. A personal session has no presence on a company hub.
var presenceTool = map[string]bool{"hello": true, "bye": true, "register_agent": true, "space_work": true, "handoff": true}

// inboxTool reports calls that would read or confirm the device's own inbox
// if they ran under its identity. A personal session has no company inbox.
func inboxTool(p mcp.CallParams) bool {
	switch p.Name {
	case "acknowledge", "await", "inbox", "command_result":
		return true
	case "read":
		return len(p.Arguments["with"]) == 0 && len(p.Arguments["view"]) == 0 && len(p.Arguments["id"]) == 0
	}
	return false
}

// personal reports whether the session belongs to no company: its folder is
// not a company project. The caller holds s.op or reads immutable fields.
func (s *localSessionState) personal() bool {
	return s.company == "" && !s.selfPresence()
}

func personalSessionRefusal(slug string) json.RawMessage {
	text := "This is a personal session: it has no presence on the " + slug + " hub. Start a session in a " + slug + " project folder to work there as a session."
	out, _ := json.Marshal(map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": text}}, "structuredContent": map[string]string{"code": "personal_session", "message": text}})
	return out
}

// callParams substitutes the device identity for the caller's session id
// when the lease acts as the device (see mcpLease). Other params pass as is.
func (p *HubProxy) callParams(params any) any {
	if p == nil || p.asDevice == "" {
		return params
	}
	call, ok := params.(mcp.CallParams)
	if !ok {
		return params
	}
	out := cloneCallParams(call)
	if out.Arguments == nil {
		out.Arguments = map[string]json.RawMessage{}
	}
	id, _ := json.Marshal(p.asDevice)
	out.Arguments["session_id"] = id
	return out
}
