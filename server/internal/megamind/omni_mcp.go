package megamind

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

func omniRPCError(e *core.RequestEvent, id json.RawMessage, code int, message string) error {
	return omniRPCErrorData(e, id, code, message, nil)
}
func omniRPCErrorData(e *core.RequestEvent, id json.RawMessage, code int, message string, data any) error {
	if len(id) == 0 {
		id = json.RawMessage(`null`)
	}
	body := map[string]any{"code": code, "message": message}
	if data != nil {
		body["data"] = data
	}
	return e.JSON(http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": body})
}
func omniRPCResult(e *core.RequestEvent, id json.RawMessage, result any) error {
	return e.JSON(http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

// A contract failure of a tool is a JSON-RPC result with isError, never a
// JSON-RPC error (only reached from the tools/call branch).
func omniMCPFailure(e *core.RequestEvent, rpc omniRPC, f *omniFailure) error {
	return omniRPCResult(e, rpc.ID, omniMCPFailureResult(f))
}
func omniMCPFailureResult(f *omniFailure) map[string]any {
	payload, _ := json.Marshal(map[string]any{"error": f})
	return map[string]any{"content": []map[string]string{{"type": "text", "text": string(payload)}}, "isError": true}
}
func omniMCPGet(e *core.RequestEvent) error {
	// This stateless transport does not offer an SSE stream.
	e.Response.Header().Set("Allow", "POST")
	return e.NoContent(http.StatusMethodNotAllowed)
}

// omniMCPMeta is the request _meta of the 2026-07-28 stateless protocol plus
// the Megamind opt-ins.
type omniMCPMeta map[string]any

func (m omniMCPMeta) protocol() string {
	v, _ := m["io.modelcontextprotocol/protocolVersion"].(string)
	return v
}
func (m omniMCPMeta) flag(key string) bool {
	switch v := m[key].(type) {
	case bool:
		return v
	case string:
		return v == "1" || v == "true" || v == "v8"
	}
	return false
}

func omniServerInfo() map[string]any {
	return map[string]any{"name": companyMCPServerName(), "version": "6"}
}

func omniMCPCapabilities(s omniScope) map[string]any {
	// core tells a client which call set is served; an older client ignores
	// the rest. surface_v8 advertises the v8 tools (callable on every protocol).
	return map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "extensions": map[string]any{skillExtension: map[string]any{}}, omniChatChannel(): map[string]any{
		"core": 6, "surface_v8": true, "inbox_cursor": true, "attachments": true, "agent_last_prompt": true, "user_requests": true, "agent_cwd": true, "chat_last_message": true, "user_mentions": true, "session_history": true, "telemetry": true, "direct_delivery": true, "session_device": true, "features": omniFeatures(s.app)}}
}

func (d *omniDevices) mcp(e *core.RequestEvent) error {
	// Authentication is deliberately independent of PB browser authorization and
	// is repeated for every POST, not cached by an initialize/session response.
	urls, _ := omniOAuthEndpoints() // no configured audience means ordinary devices only
	user, device, f := omniDeviceUserForAudience(e, urls.resource)
	if f != nil {
		if f.Code == "unauthenticated" {
			omniOAuthChallenge(e)
		}
		return omniWriteError(e, f)
	}
	// Simple per-device window: generous for an agent that polls the inbox and
	// answers hints, closed for a device that floods the collections. A held
	// await is one request.
	if !d.rate(e, []string{"mcp:" + device.Id}, []int{omniMCPRequestsPerMin}) {
		return omniError(e, "rate_limited")
	}
	omniTouchDevice(e.App, device)
	header := e.Request.Header.Get("MCP-Protocol-Version")
	if header != "" && !slices.Contains(omniProtocolVersions, header) {
		return omniError(e, "invalid_request")
	}
	body, err := io.ReadAll(io.LimitReader(e.Request.Body, omniBodyLimit+1))
	if err != nil || len(body) > omniBodyLimit {
		return omniError(e, "invalid_request")
	}
	if !json.Valid(body) {
		return omniRPCError(e, nil, -32700, "Parse error")
	}
	var rpc omniRPC
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&rpc) != nil || rpc.JSONRPC != "2.0" || rpc.Method == "" {
		return omniRPCError(e, nil, -32600, "Invalid Request")
	}
	if len(rpc.ID) > 0 {
		var id any
		if json.Unmarshal(rpc.ID, &id) != nil {
			return omniRPCError(e, nil, -32600, "Invalid Request")
		}
		switch id.(type) {
		case string, float64:
		default:
			return omniRPCError(e, nil, -32600, "Invalid Request")
		}
	}
	// A notification (no id) has nothing to answer, whatever the method is.
	if len(rpc.ID) == 0 {
		return e.NoContent(http.StatusAccepted)
	}
	var common struct {
		Meta            omniMCPMeta `json:"_meta"`
		ProtocolVersion string      `json:"protocolVersion"`
	}
	if len(rpc.Params) > 0 {
		_ = json.Unmarshal(rpc.Params, &common)
	}
	protocol := header
	if v := common.Meta.protocol(); v != "" {
		if !slices.Contains(omniProtocolVersions, v) {
			return omniRPCErrorData(e, rpc.ID, -32022, "Unsupported protocol version", map[string]any{"supported": omniProtocolVersions, "requested": v})
		}
		protocol = v
	}
	if protocol == "" {
		protocol = omniProtocolLegacy
	}
	optIn := strings.EqualFold(e.Request.Header.Get("X-Megamind-Surface"), "v8") || common.Meta.flag("megamind/surface")
	runtime := e.Request.Header.Get("X-Megamind-Runtime") == "1" || common.Meta.flag("megamind/runtime")
	v8wire := omniV8Surface(protocol, optIn)
	guard := e.Request.Header.Get(omniV7GuardHeader) == "v7" && device.GetString("source") != "oauth" && user.GetString("role") != "readonly"
	s := omniScope{app: e.App, user: user, device: device, guard: guard, done: e.Request.Context().Done()}
	// Results of the stateless revision carry resultType and the server identity.
	finish := func(result map[string]any) map[string]any {
		if protocol == omniProtocolStateless {
			result["resultType"] = "complete"
			result["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": omniServerInfo()}
		}
		return result
	}
	switch rpc.Method {
	case "initialize":
		// This gateway is stateless. It answers the requested revision when it
		// serves it (the handshake is legacy-era; 2026-07-28 uses server/discover).
		version := omniProtocolLegacy
		if slices.Contains(omniProtocolVersions, common.ProtocolVersion) && common.ProtocolVersion != omniProtocolStateless {
			version = common.ProtocolVersion
		}
		return omniRPCResult(e, rpc.ID, map[string]any{
			"protocolVersion": version,
			"serverInfo":      omniServerInfo(),
			"capabilities":    omniMCPCapabilities(s),
		})
	case "server/discover":
		return omniRPCResult(e, rpc.ID, map[string]any{
			"resultType": "complete", "supportedVersions": omniProtocolVersions, "capabilities": omniMCPCapabilities(s),
			"ttlMs": 300000, "cacheScope": "private",
			"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": omniServerInfo()},
		})
	case "skills/list", "skills/get", "resources/list", "resources/read":
		result, err := skillRequest(skillDir(e.App.DataDir()), rpc.Method, rpc.Params)
		if errors.Is(err, errSkill) || errors.Is(err, os.ErrNotExist) {
			return omniRPCError(e, rpc.ID, -32602, "Invalid params")
		}
		if err != nil {
			return omniRPCError(e, rpc.ID, -32603, "Internal error")
		}
		return omniRPCResult(e, rpc.ID, finish(result))
	case "tools/list":
		legacy := os.Getenv("MEGAMIND_MCP_LEGACY_TOOLS") == "1"
		var tools []map[string]any
		if v8wire {
			tools = omniV8ToolSchemas(s, runtime, legacy)
		} else {
			tools = omniToolSchemas(legacy, s)
		}
		result := map[string]any{"tools": tools}
		if protocol == omniProtocolStateless {
			result["ttlMs"], result["cacheScope"] = 300000, "private"
		}
		return omniRPCResult(e, rpc.ID, finish(result))
	case "ping":
		if protocol == omniProtocolStateless {
			return omniRPCResult(e, rpc.ID, finish(map[string]any{}))
		}
		return omniRPCResult(e, rpc.ID, json.RawMessage(`{}`))
	case omniEventsMethod:
		// MCP Events source for the broker. Not an MCP method: the broker serves
		// io.modelcontextprotocol/events and reads the hub's log through it.
		_ = http.NewResponseController(e.Response).SetWriteDeadline(time.Now().Add(omniEventWaitMax + 10*time.Second))
		result, f := omniEventFeed(s, rpc.Params)
		if f != nil {
			return omniRPCErrorData(e, rpc.ID, -32603, "Event feed failed", map[string]any{"code": f.Code})
		}
		return omniRPCResult(e, rpc.ID, finish(result))
	case "notifications/initialized":
		return omniRPCError(e, rpc.ID, -32600, "Invalid Request") // a notification carries no id
	case "tools/call":
	default:
		return omniRPCError(e, rpc.ID, -32601, "Method not found")
	}

	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
		Meta      omniMCPMeta    `json:"_meta"`
	}
	paramsDecoder := json.NewDecoder(bytes.NewReader(rpc.Params))
	paramsDecoder.DisallowUnknownFields()
	if paramsDecoder.Decode(&params) != nil {
		return omniRPCError(e, rpc.ID, -32602, "Invalid params")
	}
	_, legacyName := omniTools[params.Name]
	_, v8Name := omniV8Tools[params.Name]
	if !legacyName && !v8Name {
		// The contract keeps this a JSON-RPC error; data names the nearest tools.
		names := append([]string{}, omniV8Order...)
		for name := range omniTools {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		near := omniNearest(params.Name, names, 3)
		data := map[string]any{"code": "unknown_tool", "hint": "Call tools/list for the tool names.", "candidates": near}
		if len(near) > 0 {
			data["hint"] = "Did you mean " + near[0] + "?"
		}
		return omniRPCErrorData(e, rpc.ID, -32602, "Tool not allowed", data)
	}
	if params.Arguments == nil {
		params.Arguments = map[string]any{} // MCP permits omitted arguments for no-argument tools.
	}
	s.tool = params.Name
	useLegacy, tool := omniV8Route(params.Name, params.Arguments)
	pureV8 := !legacyName
	// The v8 wire formats the v8 tools. A call that took the legacy path keeps
	// the legacy JSON text and codes on every revision, so a client that
	// negotiates a newer revision without knowing v8 parses what it always did.
	formatV8 := v8wire && v8Name && !useLegacy
	answer := func(payload any, f *omniFailure) error {
		// The audit records the code the caller receives.
		if f != nil {
			if formatV8 || pureV8 {
				f = omniV8WireFailure(f, formatV8, pureV8)
			} else {
				f = omniLegacyCode(f)
			}
		}
		if err := omniAuditCall(s, params.Name, params.Arguments, payload, f); err != nil {
			e.App.Logger().Error("operator audit write failed", "action", params.Name, "error", err)
			return omniMCPFailure(e, rpc, omniFail("upstream_unavailable"))
		}
		if f != nil {
			return omniRPCResult(e, rpc.ID, finish(omniMCPFailureResult(f)))
		}
		if formatV8 {
			var v8tool = omniV8Tools[params.Name]
			structured := payload
			if _, ok := payload.(map[string]any); !ok {
				structured = map[string]any{"result": payload}
			}
			text := omniV8Text(v8tool, payload, omniArgString(params.Arguments, "response_format"))
			return omniRPCResult(e, rpc.ID, finish(map[string]any{
				"content":           []map[string]string{{"type": "text", "text": text}},
				"structuredContent": structured,
			}))
		}
		text, err := json.Marshal(payload)
		if err != nil {
			return omniMCPFailure(e, rpc, omniFail("upstream_failure"))
		}
		return omniRPCResult(e, rpc.ID, finish(map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}}))
	}
	if useLegacy {
		if f := omniCheckArgs(params.Name, params.Arguments); f != nil {
			if (params.Name == "hello" || params.Name == "register_agent") && !omniEnum(omniHarnesses...)(params.Arguments["harness"]) {
				f.Message = "Field harness is required; accepted values: " + strings.Join(omniHarnesses, ", ") + "."
			}
			return answer(nil, f)
		}
		if omniTools[params.Name].write && user.GetString("role") == "readonly" {
			return answer(nil, omniFail("forbidden"))
		}
		if omniTools[params.Name].write && omniWriteCarriesSecret(params.Name, params.Arguments) {
			return answer(nil, omniFail("secret_detected"))
		}
		payload, f := directoryDeviceWork(s, func(work omniScope) (any, *omniFailure) {
			if out, f := omniPersonalCaller(work, params.Name, params.Arguments, params.Meta); out != nil || f != nil {
				return out, f
			}
			return omniDispatch(work, params.Name, params.Arguments)
		})
		if f != nil && (f.Code == "not_a_member" || f.Code == "unauthenticated") {
			return omniWriteError(e, f)
		}
		return answer(payload, f)
	}
	if f := omniV8Check(params.Name, params.Arguments); f != nil {
		return answer(nil, f)
	}
	if tool.write && user.GetString("role") == "readonly" {
		return answer(nil, omniFailHint("forbidden", "Your role is read-only."))
	}
	if tool.write && omniWriteCarriesSecret(params.Name, params.Arguments) {
		return answer(nil, omniFailHint("secret_detected", "Remove the credential from the text."))
	}
	if tool.waits != "" {
		// A held call replaces the server's fixed write deadline for its wait.
		wait := time.Duration(omniArgInt(params.Arguments, tool.waits, 25)+15) * time.Second
		_ = http.NewResponseController(e.Response).SetWriteDeadline(time.Now().Add(wait))
	}
	var after []func(core.App)
	s.after = &after
	payload, f := directoryDeviceWork(s, func(work omniScope) (any, *omniFailure) {
		if out, f := omniPersonalCaller(work, params.Name, params.Arguments, params.Meta); out != nil || f != nil {
			return out, f
		}
		return tool.run(work, params.Arguments)
	})
	s.after = nil
	for _, fn := range after {
		fn(e.App)
	}
	if f != nil && (f.Code == "not_a_member" || f.Code == "unauthenticated") {
		return omniWriteError(e, f)
	}
	if f == nil && tool.follow != nil {
		limited := false
		s.waitLimited = &limited
		payload = tool.follow(s, params.Arguments, payload)
		if limited {
			payload.(map[string]any)["hint"] = "Too many held calls. Retry await, or poll with timeout_s: 0."
		}
	}
	return answer(payload, f)
}
