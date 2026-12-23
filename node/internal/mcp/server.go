// Package mcp implements mm's stateless Streamable HTTP MCP server and its
// stdio-to-daemon transport. Every connection acts for one mm session: stdio
// binds the session it opens, HTTP names it with ?session=<uuid>. No tool
// takes a session argument.
package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type Server struct {
	Local     Endpoint
	Companies func() []string
	Hub       func(context.Context, string, string, any) (Reply, error)
	// Skills asks the server for a method of the skills extension.
	Skills func(ctx context.Context, method, uri string, companies []string) (Reply, error)
	// Audit records security-relevant calls (no message content).
	Audit func(event string, fields map[string]any)
	// AliasFile keeps the hits per old tool name (aliases.go).
	AliasFile string
	hits      aliasHits

	listMu  sync.Mutex
	listKey string
	listAt  time.Time
	listed  map[string]bool
}

// ServeHTTP is mounted behind the local API's Host, Origin and bearer guard.
// Query: session=<uuid> binds the connection; read_only=true and
// toolsets=read,write,sessions,board,spaces narrow the list.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequest))
	if err != nil {
		http.Error(w, "invalid or oversized MCP request", http.StatusBadRequest)
		return
	}
	req, problem := parseRequest(b)
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !supported(v) && !(v == skillsRevision && skillMethod(req.Method)) {
		http.Error(w, "unsupported MCP protocol version", http.StatusBadRequest)
		return
	}
	c, bad := parseCaller(r.URL.Query())
	if bad != "" {
		http.Error(w, bad, http.StatusBadRequest)
		return
	}
	if problem.Error == nil && len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if problem.Error == nil {
		ctx, cancel := context.WithTimeout(r.Context(), 65*time.Second)
		defer cancel()
		problem = s.dispatch(ctx, c, req)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(problem.wire(req.ID))
}

// parseCaller reads the binding and the narrowing of one HTTP connection.
func parseCaller(q url.Values) (caller, string) {
	c := caller{session: strings.ToLower(q.Get("session")), readOnly: queryBool(q, "read_only")}
	if c.session != "" && !uuid.MatchString(c.session) {
		return c, "session must be a session UUID"
	}
	if raw := q.Get("toolsets"); raw != "" {
		c.toolsets = map[string]bool{}
		for _, t := range strings.Split(raw, ",") {
			t = strings.TrimSpace(t)
			if !slices.Contains(toolsets, t) {
				return c, "unknown toolset " + t + "; use " + strings.Join(toolsets, ",")
			}
			c.toolsets[t] = true
		}
	}
	return c, ""
}

func parseRequest(b []byte) (request, Reply) {
	if !json.Valid(b) {
		return request{}, rpcError(-32700, "Parse error")
	}
	var req request
	if json.Unmarshal(b, &req) != nil || req.JSONRPC != "2.0" || req.Method == "" {
		return request{}, rpcError(-32600, "Invalid Request")
	}
	if len(req.ID) > 0 {
		switch req.ID[0] {
		case '"', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		default:
			return request{}, rpcError(-32600, "Invalid Request")
		}
	}
	return req, Reply{}
}

type CallParams struct {
	Name      string                     `json:"name"`
	Arguments map[string]json.RawMessage `json:"arguments,omitempty"`
	Meta      json.RawMessage            `json:"_meta,omitempty"`
}

func (s *Server) dispatch(ctx context.Context, c caller, req request) Reply {
	switch req.Method {
	case "initialize":
		var p struct {
			Protocol string `json:"protocolVersion"`
		}
		if len(req.Params) != 0 && json.Unmarshal(req.Params, &p) != nil {
			return rpcError(-32602, "Invalid params")
		}
		if !supported(p.Protocol) {
			p.Protocol = protocolLegacy
		}
		return success(map[string]any{"protocolVersion": p.Protocol, "capabilities": mcpCapabilities(), "serverInfo": map[string]string{"name": "mm", "version": "1"}, "instructions": s.view(ctx, c).instructions()})
	case "server/discover":
		return success(object{"supportedVersions": []string{protocolCurrent, protocolLegacy}, "capabilities": mcpCapabilities(), "resultType": "complete", "ttlMs": 0, "cacheScope": "private", "_meta": skillIdentity()})
	case "skills/list", "skills/get", "resources/list", "resources/read":
		return s.skills(ctx, req)
	case "ping":
		return success(map[string]any{})
	case "tools/list":
		return success(object{"tools": s.view(ctx, c).tools})
	case "tools/call":
		var p CallParams
		if json.Unmarshal(req.Params, &p) != nil || p.Name == "" {
			return rpcError(-32602, "Invalid params")
		}
		if a, ok := aliases[p.Name]; ok {
			return s.callAlias(ctx, c, s.view(ctx, caller{session: c.session, readOnly: c.readOnly, toolsets: c.toolsets, bound: true}), p.Name, a, p.Arguments)
		}
		return s.call(ctx, c, s.view(ctx, c), p)
	case "notifications/initialized":
		return rpcError(-32600, "Invalid Request")
	default:
		return rpcError(-32601, "Method not found")
	}
}

func (s *Server) companies() []string {
	companies := slices.Clone(s.Companies())
	slices.Sort(companies)
	return slices.Compact(companies)
}

const toolsListCacheTTL = 60 * time.Second

// view is the caller's tool list. The company tools are those the connected
// hubs list for this device (role, features, grants), cached for a minute.
// An unbound connection (the old Agent extension) also passes session_id.
func (s *Server) view(ctx context.Context, c caller) view {
	companies := s.companies()
	v := toolView(c, companies, s.hubListed(ctx, companies))
	if c.session == "" && !c.bound {
		v = withSessionArg(v)
	}
	return v
}

func (s *Server) hubListed(ctx context.Context, companies []string) map[string]bool {
	if len(companies) == 0 {
		return nil
	}
	key := strings.Join(companies, ",")
	s.listMu.Lock()
	if s.listKey == key && time.Since(s.listAt) < toolsListCacheTTL && s.listed != nil {
		listed := s.listed
		s.listMu.Unlock()
		return listed
	}
	s.listMu.Unlock()
	listed := map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	answered := false
	for _, slug := range companies {
		wg.Go(func() {
			reply, err := s.Hub(ctx, slug, "tools/list", object{})
			var list struct{ Tools []struct{ Name string } }
			if err != nil || json.Unmarshal(reply.Result, &list) != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			answered = true
			for _, t := range list.Tools {
				listed[t.Name] = true
			}
		})
	}
	wg.Wait()
	if answered {
		s.listMu.Lock()
		s.listKey, s.listAt, s.listed = key, time.Now(), listed
		s.listMu.Unlock()
	}
	return listed
}
