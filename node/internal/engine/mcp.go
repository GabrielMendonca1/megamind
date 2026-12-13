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

	reply, err := mcp.CallHub(lease.ctx, e.hub.HTTP, lease.Company.MCPURL, lease.bearer, method, params)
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
