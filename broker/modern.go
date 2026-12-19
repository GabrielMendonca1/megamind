package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Protocol 2026-07-28 ("modern"): no initialize, every request carries its
// version, identity and capabilities in _meta, and the transport mirrors the
// method and name into headers. The broker is dual-era: initialize and the
// 2025 revisions stay exactly as they were for the Duet and older clients;
// a request with a modern version is served statelessly here. MCP Events
// exists only in this era.

var modernVersions = []string{modernProtocol, newProtocol, oldProtocol}

type modernMeta struct {
	Meta map[string]any `json:"_meta"`
	Name *string        `json:"name"`
	URI  *string        `json:"uri"`
}

func modernVersion(rpc rpcRequest) string {
	var p modernMeta
	if len(rpc.Params) > 0 && json.Unmarshal(rpc.Params, &p) == nil {
		v, _ := p.Meta["io.modelcontextprotocol/protocolVersion"].(string)
		return v
	}
	return ""
}

// modernRequest: the version header or _meta names a modern revision (or
// any version in _meta, which legacy requests never carry).
func modernRequest(r *http.Request, rpc rpcRequest) bool {
	return r.Header.Get("MCP-Protocol-Version") == modernProtocol || modernVersion(rpc) != ""
}

func decodeHeaderValue(v string) (string, bool) {
	if strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?=") && len(v) >= len("=?base64??=") {
		raw, err := base64.StdEncoding.DecodeString(v[len("=?base64?") : len(v)-2])
		return string(raw), err == nil
	}
	return v, true
}

func modernFailure(w http.ResponseWriter, status int, id json.RawMessage, code int, message string, data any) {
	body := map[string]any{"code": code, "message": message}
	if data != nil {
		body["data"] = data
	}
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	sendJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": id, "error": body})
}

func serverMeta(conn connector) map[string]any {
	info := map[string]string{"name": "Megamind", "version": "1.1.0"}
	if conn.personal {
		info["name"], info["title"] = "Pessoal (Mac + WhatsApp)", "Pessoal (Mac + WhatsApp)"
	}
	return map[string]any{"io.modelcontextprotocol/serverInfo": info}
}

// completeWriter adds resultType and the server identity to a result
// written by the legacy handlers.
type completeWriter struct {
	http.ResponseWriter
	buf    bytes.Buffer
	status int
}

func (c *completeWriter) WriteHeader(status int)      { c.status = status }
func (c *completeWriter) Write(p []byte) (int, error) { return c.buf.Write(p) }
func (c *completeWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *completeWriter) finish(conn connector, method string) {
	var msg map[string]any
	if c.status == 0 {
		c.status = 200
	}
	if json.Unmarshal(c.buf.Bytes(), &msg) == nil {
		if result, ok := msg["result"].(map[string]any); ok {
			result["resultType"] = "complete"
			if method == "tools/list" {
				// Cacheable result: the catalog follows the grant's links.
				result["ttlMs"], result["cacheScope"] = 60000, "private"
			}
			meta, _ := result["_meta"].(map[string]any)
			if meta == nil {
				meta = map[string]any{}
			}
			for k, v := range serverMeta(conn) {
				meta[k] = v
			}
			result["_meta"] = meta
			sendJSON(c.ResponseWriter, c.status, msg)
			return
		}
	}
	c.ResponseWriter.WriteHeader(c.status)
	_, _ = c.ResponseWriter.Write(c.buf.Bytes())
}

func (b *broker) mcpModern(w http.ResponseWriter, r *http.Request, rpc rpcRequest, grant string, conn connector) {
	header := r.Header.Get("MCP-Protocol-Version")
	version := modernVersion(rpc)
	if version == "" || header == "" {
		modernFailure(w, 400, rpc.ID, codeHeaderMismatch, "Header mismatch: MCP-Protocol-Version and _meta io.modelcontextprotocol/protocolVersion are both required", nil)
		return
	}
	if version != modernProtocol {
		modernFailure(w, 400, rpc.ID, codeUnsupportedVer, "Unsupported protocol version", map[string]any{"supported": modernVersions, "requested": version})
		return
	}
	if header != version {
		modernFailure(w, 400, rpc.ID, codeHeaderMismatch, "Header mismatch: MCP-Protocol-Version does not match _meta", nil)
		return
	}
	if r.Header.Get("Mcp-Method") != rpc.Method {
		modernFailure(w, 400, rpc.ID, codeHeaderMismatch, "Header mismatch: Mcp-Method does not match method", nil)
		return
	}
	var p modernMeta
	_ = json.Unmarshal(rpc.Params, &p)
	switch rpc.Method {
	case "tools/call", "events/poll", "events/stream", "events/subscribe", "events/unsubscribe", "prompts/get", "resources/read":
		want := ""
		if p.Name != nil {
			want = *p.Name
		} else if p.URI != nil {
			want = *p.URI
		}
		got, ok := decodeHeaderValue(r.Header.Get("Mcp-Name"))
		if r.Header.Get("Mcp-Name") == "" || !ok || got != want {
			modernFailure(w, 400, rpc.ID, codeHeaderMismatch, "Header mismatch: Mcp-Name does not match params.name", nil)
			return
		}
	}
	complete := func(result map[string]any) map[string]any {
		result["resultType"] = "complete"
		meta, _ := result["_meta"].(map[string]any)
		if meta == nil {
			meta = map[string]any{}
		}
		for k, v := range serverMeta(conn) {
			meta[k] = v
		}
		result["_meta"] = meta
		return result
	}
	events := !conn.personal
	switch rpc.Method {
	case "server/discover":
		capabilities := map[string]any{"tools": map[string]any{}}
		if events {
			capabilities["extensions"] = map[string]any{eventsExtension: map[string]any{"listChanged": true}}
		}
		result := map[string]any{"supportedVersions": modernVersions, "capabilities": capabilities, "ttlMs": 300000, "cacheScope": "private"}
		if !conn.personal {
			result["instructions"] = b.instructionsFor(r.Context(), grant, nil)
		}
		rpcResult(w, rpc.ID, complete(result))
	case "ping":
		rpcResult(w, rpc.ID, complete(map[string]any{}))
	case "tools/list", "tools/call":
		cw := &completeWriter{ResponseWriter: w}
		b.mcpTools(cw, r, rpc, grant, conn)
		cw.finish(conn, rpc.Method)
	case "subscriptions/listen":
		b.listen(w, r, rpc, conn)
	case "events/list":
		if !events {
			modernFailure(w, 404, rpc.ID, -32601, "Method not found", nil)
			return
		}
		rpcResult(w, rpc.ID, complete(map[string]any{"events": eventDescriptors()}))
	case "events/poll", "events/stream", "events/subscribe", "events/unsubscribe":
		if !events {
			modernFailure(w, 404, rpc.ID, -32601, "Method not found", nil)
			return
		}
		var req eventRequest
		if json.Unmarshal(rpc.Params, &req) != nil || req.Name == "" {
			rpcError(w, rpc.ID, -32602, "Invalid params")
			return
		}
		switch rpc.Method {
		case "events/poll":
			ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
			defer cancel()
			result, e := b.eventsPoll(ctx, grant, req)
			if e != nil {
				rpcFailure(w, rpc.ID, e.body())
				return
			}
			rpcResult(w, rpc.ID, complete(result))
		case "events/stream":
			b.eventsStream(w, r, rpc.ID, grant, req)
		case "events/subscribe":
			// The challenge round trip happens inside this call.
			ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
			defer cancel()
			result, e := b.eventsSubscribe(ctx, grant, rpc.Params)
			if e != nil {
				rpcFailure(w, rpc.ID, e.body())
				return
			}
			rpcResult(w, rpc.ID, complete(result))
		default:
			if e := b.eventsUnsubscribe(r.Context(), grant, rpc.Params); e != nil {
				rpcFailure(w, rpc.ID, e.body())
				return
			}
			rpcResult(w, rpc.ID, complete(map[string]any{}))
		}
	default:
		modernFailure(w, 404, rpc.ID, -32601, "Method not found", nil)
	}
}

// listen serves subscriptions/listen: the only notification this broker can
// send there is notifications/events/list_changed. The event list is static
// within a release, so the stream acknowledges and stays quiet until the
// client leaves.
func (b *broker) listen(w http.ResponseWriter, r *http.Request, rpc rpcRequest, conn connector) {
	var p struct {
		Notifications map[string]any `json:"notifications"`
	}
	_ = json.Unmarshal(rpc.Params, &p)
	agreed := map[string]any{}
	if v, _ := p.Notifications["eventsListChanged"].(bool); v && !conn.personal {
		agreed["eventsListChanged"] = true
	}
	sse := newSSE(w)
	if sse.send(notification("notifications/subscriptions/acknowledged", rpc.ID, map[string]any{"notifications": agreed})) != nil {
		return
	}
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if sse.comment() != nil {
				return
			}
		}
	}
}
