package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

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
	if !ok || method != "tools/call" {
		return nil, mcp.ErrSessionClosed
	}
	id := callerSession(p)
	if id == "" {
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
		// company hub: it calls with the device's personal identity, which
		// the hub labels as the owner's agent (never the person at the
		// desktop), never lists and never routes to. Presence tools are
		// refused instead of rewritten.
		if presenceTool[p.Name] || p.Name == "command_result" || lease.dev == nil || lease.dev.DeviceID == "" {
			lease.Close()
			return nil, &remote.ToolError{Code: "personal_session", Result: personalSessionRefusal(slug)}
		}
		// One identity per personal session: replies in the threads it opens
		// come back to it (read, acknowledge and await are its own inbox).
		lease.asDevice = remote.PersonalSessionIDFor(lease.dev.DeviceID, s.in.ID)
		lease.personalFolder = personalFolder(s.in.Cwd)
		if s.personalHubs == nil {
			s.personalHubs = map[string]bool{}
		}
		s.personalHubs[slug] = true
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
var presenceTool = map[string]bool{"hello": true, "bye": true, "set_space_work": true}

// callerSession is the session a hub call acts for: _meta for the catalog
// tools, the session_id argument of the runtime tools (hello, bye,
// command_result).
func callerSession(p mcp.CallParams) string {
	var meta map[string]any
	_ = json.Unmarshal(p.Meta, &meta)
	if id, _ := meta[mcp.SessionMeta].(string); id != "" {
		return id
	}
	var id string
	_ = json.Unmarshal(p.Arguments["session_id"], &id)
	return id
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
	if _, ok := out.Arguments["session_id"]; ok {
		out.Arguments["session_id"], _ = json.Marshal(p.asDevice)
	}
	meta := map[string]any{}
	_ = json.Unmarshal(out.Meta, &meta)
	if meta == nil {
		meta = map[string]any{}
	}
	meta[mcp.SessionMeta] = p.asDevice
	meta[remote.PersonalMeta] = map[string]string{"folder": p.personalFolder}
	out.Meta, _ = json.Marshal(meta)
	return out
}

// personalFolder is the last element of cwd, the only part of a personal
// session's path the hub sees (shown to the owner alone).
func personalFolder(cwd string) string {
	name := filepath.Base(filepath.Clean(cwd))
	if name == "." || name == string(filepath.Separator) || !plainSessionField(name, 60) || localSecret(name) {
		return ""
	}
	return name
}

// personalBye closes the session's personal identities on the hubs it used.
// The caller holds s.op.
func (e *Engine) personalBye(ctx context.Context, s *localSessionState) {
	for slug := range s.personalHubs {
		lease, err := e.OpenHubProxy(ctx, s.account, slug)
		if err != nil {
			continue
		}
		if lease.dev != nil && lease.dev.DeviceID != "" {
			lease.asDevice = remote.PersonalSessionIDFor(lease.dev.DeviceID, s.in.ID)
			lease.personalFolder = personalFolder(s.in.Cwd)
			call := mcp.CallParams{Name: "bye", Arguments: map[string]json.RawMessage{"session_id": json.RawMessage(`""`), "summary": json.RawMessage(`"Local session ended."`)}}
			byeCtx, cancel := context.WithTimeout(lease.ctx, 1500*time.Millisecond)
			_, _ = mcp.CallHub(byeCtx, e.hub.HTTP, lease.Company.MCPURL, lease.bearer, "tools/call", lease.callParams(call))
			cancel()
		}
		lease.Close()
	}
}

// personalHubsOf lists the hubs a personal session has called.
func (e *Engine) personalHubsOf(ctx context.Context, id string) []string {
	s, err := e.findSession(ctx, id)
	if err != nil {
		return nil
	}
	s.op.Lock()
	defer s.op.Unlock()
	out := make([]string, 0, len(s.personalHubs))
	for slug := range s.personalHubs {
		out = append(out, slug)
	}
	return out
}
