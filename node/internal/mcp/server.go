// Package mcp implements mm's stateless Streamable HTTP MCP server and its
// stdio-to-daemon transport. MCP session binding uses the local sessions API,
// not a separate MCP transport session or a client-supplied credential.
package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"
)

type Server struct {
	Local          Endpoint
	Companies      func() []string
	Hub            func(context.Context, string, string, any) (Reply, error)
	VerifyApproval func(planID, token string) error
	RecordApproval func(planID string) error
	// Audit records security-relevant calls (no message content).
	Audit func(event string, fields map[string]any)

	listMu    sync.Mutex
	listKey   string
	listAt    time.Time
	listReply Reply
}

// ServeHTTP is mounted behind the local API's Host, Origin and bearer guard.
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
	if problem.Error == nil && len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if problem.Error == nil {
		ctx, cancel := context.WithTimeout(r.Context(), 65*time.Second)
		defer cancel()
		problem = s.dispatch(ctx, req)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(problem.wire(req.ID))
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

func (s *Server) dispatch(ctx context.Context, req request) Reply {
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
		return success(map[string]any{"protocolVersion": p.Protocol, "capabilities": mcpCapabilities(), "serverInfo": map[string]string{"name": "mm", "version": "1"}})
	case "server/discover":
		return success(object{"supportedVersions": []string{protocolCurrent, protocolLegacy}, "capabilities": mcpCapabilities(), "resultType": "complete", "ttlMs": 0, "cacheScope": "private", "_meta": skillIdentity()})
	case "skills/list", "skills/get", "resources/list", "resources/read":
		return s.skills(ctx, req)
	case "ping":
		return success(map[string]any{})
	case "tools/list":
		return s.list(ctx)
	case "tools/call":
		var p CallParams
		if json.Unmarshal(req.Params, &p) != nil || p.Name == "" {
			return rpcError(-32602, "Invalid params")
		}
		if reply, ok := s.callLocal(ctx, p); ok {
			return reply
		}
		return s.callHub(ctx, p)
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
