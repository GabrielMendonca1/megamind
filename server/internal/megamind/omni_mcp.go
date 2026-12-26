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

func omniRPCError(id json.RawMessage, code int, message string) map[string]any {
	return omniRPCErrorData(id, code, message, nil)
}
func omniRPCErrorData(id json.RawMessage, code int, message string, data any) map[string]any {
	if len(id) == 0 {
		id = json.RawMessage(`null`)
	}
	body := map[string]any{"code": code, "message": message}
	if data != nil {
		body["data"] = data
	}
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": body}
}
func omniRPCResult(id json.RawMessage, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
}

// A contract failure of a tool is a JSON-RPC result with isError, never a
// JSON-RPC error (only reached from the tools/call branch).
func omniMCPFailure(rpc omniRPC, f *omniFailure) map[string]any {
	return omniRPCResult(rpc.ID, omniMCPFailureResult(f))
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

func omniServerInfo(app core.App) map[string]any {
	return map[string]any{"name": MCPServerName(app), "version": "6"}
}

func omniMCPCapabilities(s omniScope) map[string]any {
	// core tells a client which call set is served; an older client ignores
	// the rest.
	return map[string]any{"tools": map[string]any{}, "resources": map[string]any{}, "extensions": map[string]any{skillExtension: map[string]any{}}, Tenant(s.app): map[string]any{
		"core": 6, "inbox_cursor": true, "attachments": true, "agent_last_prompt": true, "user_requests": true, "agent_cwd": true, "chat_last_message": true, "user_mentions": true, "session_history": true, "telemetry": true, "direct_delivery": true, "session_device": true, "features": omniFeatures(s.app)}}
}

func (d *omniDevices) mcp(e *core.RequestEvent) error {
	// Authentication is independent of the browser session and is repeated for every POST, not cached by an initialize/session response.
	user, device, f := omniDeviceUserForAudience(e, omniOAuthEndpoints(e.App).resource)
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
		return e.JSON(http.StatusOK, omniRPCError(nil, -32700, "Parse error"))
	}
	var rpc omniRPC
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&rpc) != nil || rpc.JSONRPC != "2.0" || rpc.Method == "" {
		return e.JSON(http.StatusOK, omniRPCError(nil, -32600, "Invalid Request"))
	}
	if len(rpc.ID) > 0 {
		var id any
		if json.Unmarshal(rpc.ID, &id) != nil {
			return e.JSON(http.StatusOK, omniRPCError(nil, -32600, "Invalid Request"))
		}
		switch id.(type) {
		case string, float64:
		default:
			return e.JSON(http.StatusOK, omniRPCError(nil, -32600, "Invalid Request"))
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
			return e.JSON(http.StatusOK, omniRPCErrorData(rpc.ID, -32022, "Unsupported protocol version", map[string]any{"supported": omniProtocolVersions, "requested": v}))
		}
		protocol = v
	}
	if protocol == "" {
		protocol = omniProtocolLegacy
	}
	guard := e.Request.Header.Get(omniGuardHeader) == "v7" && device.GetString("source") != "oauth" && user.GetString("role") != "readonly"
	// mm (and other runtimes) ask for the full payload: they format answers
	// for their own model and read fields a model never needs.
	full := e.Request.Header.Get("X-Megamind-Format") == "full"
	s := omniScope{app: e.App, user: user, device: device, guard: guard, done: e.Request.Context().Done(), full: full}
	// Opt-in narrowing of the list: ?read_only=true, ?toolsets=read,board,...
	q := e.Request.URL.Query()
	s.readOnly = q.Get("read_only") == "true" || q.Get("read_only") == "1"
	if raw := q.Get("toolsets"); raw != "" {
		s.toolsets = strings.Split(raw, ",")
	}
	hold := func(d time.Duration) {
		// A held call replaces the server's fixed write deadline for its wait.
		_ = http.NewResponseController(e.Response).SetWriteDeadline(time.Now().Add(d))
	}
	reply, f := omniMCPAnswer(s, rpc, protocol, common.ProtocolVersion, hold)
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(http.StatusOK, reply)
}

// omniMCPAnswer runs one request of an authenticated caller, who came over
// HTTP or through the server's own connector (connection.go). A failure is
// one of the caller, not of the call.
func omniMCPAnswer(s omniScope, rpc omniRPC, protocol, requested string, hold func(time.Duration)) (map[string]any, *omniFailure) {
	app := s.app
	// Results of the stateless revision carry resultType and the server identity.
	finish := func(result map[string]any) map[string]any {
		if protocol == omniProtocolStateless {
			result["resultType"] = "complete"
			result["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": omniServerInfo(app)}
		}
		return result
	}
	switch rpc.Method {
	case "initialize":
		// This gateway is stateless. It answers the requested revision when it
		// serves it (the handshake is legacy-era; 2026-07-28 uses server/discover).
		version := omniProtocolLegacy
		if slices.Contains(omniProtocolVersions, requested) && requested != omniProtocolStateless {
			version = requested
		}
		return omniRPCResult(rpc.ID, map[string]any{
			"protocolVersion": version,
			"serverInfo":      omniServerInfo(app),
			"capabilities":    omniMCPCapabilities(s),
			"instructions":    omniMCPInstructions(s),
		}), nil
	case "server/discover":
		return omniRPCResult(rpc.ID, map[string]any{
			"resultType": "complete", "supportedVersions": omniProtocolVersions, "capabilities": omniMCPCapabilities(s),
			"ttlMs": 300000, "cacheScope": "private",
			"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": omniServerInfo(app)},
		}), nil
	case "skills/list", "skills/get", "resources/list", "resources/read":
		result, err := skillRequest(skillDirs(app), rpc.Method, rpc.Params)
		if errors.Is(err, errSkill) || errors.Is(err, os.ErrNotExist) {
			return omniRPCError(rpc.ID, -32602, "Invalid params"), nil
		}
		if err != nil {
			return omniRPCError(rpc.ID, -32603, "Internal error"), nil
		}
		return omniRPCResult(rpc.ID, finish(result)), nil
	case "tools/list":
		result := map[string]any{"tools": omniMCPList(s)}
		if protocol == omniProtocolStateless {
			result["ttlMs"], result["cacheScope"] = 300000, "private"
		}
		return omniRPCResult(rpc.ID, finish(result)), nil
	case "ping":
		if protocol == omniProtocolStateless {
			return omniRPCResult(rpc.ID, finish(map[string]any{})), nil
		}
		return omniRPCResult(rpc.ID, json.RawMessage(`{}`)), nil
	case "notifications/initialized":
		return omniRPCError(rpc.ID, -32600, "Invalid Request"), nil // a notification carries no id
	case "tools/call":
	default:
		return omniRPCError(rpc.ID, -32601, "Method not found"), nil
	}

	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
		Meta      omniMCPMeta    `json:"_meta"`
	}
	paramsDecoder := json.NewDecoder(bytes.NewReader(rpc.Params))
	paramsDecoder.DisallowUnknownFields()
	if paramsDecoder.Decode(&params) != nil {
		return omniRPCError(rpc.ID, -32602, "Invalid params"), nil
	}
	if params.Arguments == nil {
		params.Arguments = map[string]any{} // MCP permits omitted arguments for no-argument tools.
	}
	name, args := params.Name, params.Arguments
	caller, _ := params.Meta[omniMCPSessionMeta].(string)
	requestID, _ := params.Meta[omniMCPRequestMeta].(string)
	var extras map[string]any
	if alias, ok := omniMCPAliases[name]; ok {
		omniMCPAliasHit(app, name)
		if caller == "" {
			caller = omniMCPAliasCaller(name, args)
		}
		if requestID == "" {
			requestID = omniArgString(args, "request_id")
		}
		var f *omniFailure
		if extras, f = omniMCPExtras(name, args); f != nil {
			return omniRPCResult(rpc.ID, finish(omniMCPFailureResult(f))), nil
		}
		name, args = alias(app, args)
		// An old client parses the whole payload, as it always did.
		s.full = true
	}
	if caller != "" && !omniUUID.MatchString(caller) {
		return omniMCPFailure(rpc, omniMCPInvalid("_meta."+omniMCPSessionMeta, "Invalid caller session.", "session UUID", "Fix the session binding.")), nil
	}
	if requestID != "" && !omniUUID.MatchString(requestID) {
		requestID = ""
	}
	s.tool = name
	if slices.Contains(omniRuntimeTools, name) {
		return omniRuntimeCall(rpc, s, name, args, caller, params.Meta, finish)
	}
	def := omniMCPDefByName(name)
	if def == nil {
		// The contract keeps this a JSON-RPC error; data names the nearest tools.
		names := []string{}
		for _, d := range omniMCPDefs {
			names = append(names, d.Name)
		}
		near := omniNearest(params.Name, names, 3)
		data := map[string]any{"code": "unknown_tool", "hint": "Call tools/list for the tool names.", "candidates": near}
		if len(near) > 0 {
			data["hint"] = "Did you mean " + near[0] + "?"
		}
		return omniRPCErrorData(rpc.ID, -32602, "Tool not allowed", data), nil
	}
	tool := omniMCPTools[name]
	limit := omniMCPOutputCap
	if n, ok := args["max_chars"].(float64); ok && n >= 500 && n <= 48000 {
		limit = int(n)
	}
	answer := func(payload any, f *omniFailure) (map[string]any, *omniFailure) {
		// The audit records the code the caller receives.
		if f != nil && f.Hint == "" {
			f.Hint = omniDefaultHints[f.Code]
		}
		if err := omniAuditCall(s, name, args, payload, f); err != nil {
			app.Logger().Error("operator audit write failed", "action", name, "error", err)
			return omniMCPFailure(rpc, omniFail("upstream_unavailable")), nil
		}
		if f != nil {
			return omniRPCResult(rpc.ID, finish(omniMCPFailureResult(f))), nil
		}
		var text string
		if s.full {
			b, err := json.Marshal(payload)
			if err != nil {
				return omniMCPFailure(rpc, omniFail("upstream_failure")), nil
			}
			text = string(b)
		} else {
			text = omniMCPFit(payload, limit)
		}
		return omniRPCResult(rpc.ID, finish(map[string]any{"content": []map[string]string{{"type": "text", "text": text}}})), nil
	}
	// Validation comes before any read or write of company data (the audit
	// included: nothing was attempted).
	if f := omniMCPValidate(def, args); f != nil {
		return omniRPCResult(rpc.ID, finish(omniMCPFailureResult(f))), nil
	}
	if !omniMCPCallable(s, def) {
		if def.Group != "read" && s.user.GetString("role") == "readonly" {
			return answer(nil, omniFailHint("forbidden", "Your role is read-only."))
		}
		if scope := tool.scope; scope != "" {
			if f := omniCan(s, scope, nil); f != nil {
				return answer(nil, f)
			}
		}
		if s.readOnly || s.toolsets != nil {
			return answer(nil, omniFailHint("unsupported_feature", "This connection does not list "+name+"."))
		}
		return answer(nil, omniFailHint("unsupported_feature", "This tool is off for this company."))
	}
	if f := teamMayCall(s.app, caller, name, args); f != nil {
		return answer(nil, f)
	}
	if def.Group != "read" && omniSecretValue(args) {
		return answer(nil, omniFailHint("secret_detected", "Remove the credential from the text."))
	}
	internal := tool.in(args)
	for k, v := range extras {
		internal[k] = v
	}
	if caller != "" {
		internal["session_id"] = caller
	}
	if name == "reply_request" {
		internal["session_end"] = params.Meta[omniMCPTaskMeta]
	}
	if requestID != "" && (name == "send_message" || name == "start_session" || name == "delegate_task") {
		internal["request_id"] = requestID
	}
	if tool.waits != "" {
		hold(time.Duration(omniArgInt(internal, tool.waits, 25)+15) * time.Second)
	}
	var after []func(core.App)
	s.after = &after
	payload, f := deviceWork(s, func(work omniScope) (any, *omniFailure) {
		if out, f := omniPersonalCaller(work, name, internal, params.Meta); out != nil || f != nil {
			return out, f
		}
		return tool.run(work, internal)
	})
	s.after = nil
	for _, fn := range after {
		fn(app)
	}
	if f != nil && (f.Code == "not_a_member" || f.Code == "unauthenticated") {
		return nil, f
	}
	if f == nil && tool.follow != nil {
		limited := false
		s.waitLimited = &limited
		payload = tool.follow(s, internal, payload)
		if out, ok := payload.(map[string]any); ok && limited {
			out["hint"] = "Too many held calls. Retry, or poll with a wait of 0."
		}
	}
	return answer(payload, f)
}

// The caller session and the idempotency key travel in _meta (set by mm),
// never as tool arguments.
const (
	omniMCPSessionMeta = "megamind/session_id"
	omniMCPRequestMeta = "megamind/request_id"
)

// omniRuntimeCall runs one runtime tool (hello, bye, time_report,
// command_result, attachment_upload) with its own argument table.
func omniRuntimeCall(rpc omniRPC, s omniScope, name string, args map[string]any, caller string, meta omniMCPMeta, finish func(map[string]any) map[string]any) (map[string]any, *omniFailure) {
	if caller != "" && args["session_id"] == nil && name != "time_report" && name != "attachment_upload" {
		args["session_id"] = caller
	}
	answer := func(payload any, f *omniFailure) (map[string]any, *omniFailure) {
		if err := omniAuditCall(s, name, args, payload, f); err != nil {
			s.app.Logger().Error("operator audit write failed", "action", name, "error", err)
			return omniMCPFailure(rpc, omniFail("upstream_unavailable")), nil
		}
		if f != nil {
			return omniRPCResult(rpc.ID, finish(omniMCPFailureResult(f))), nil
		}
		text, err := json.Marshal(payload)
		if err != nil {
			return omniMCPFailure(rpc, omniFail("upstream_failure")), nil
		}
		return omniRPCResult(rpc.ID, finish(map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}})), nil
	}
	if f := omniCheckArgs(name, args); f != nil {
		if name == "hello" && !omniEnum(omniHarnesses...)(args["harness"]) {
			f.Message = "Field harness is required; accepted values: " + strings.Join(omniHarnesses, ", ") + "."
		}
		return answer(nil, f)
	}
	if s.user.GetString("role") == "readonly" {
		return answer(nil, omniFailHint("forbidden", "Your role is read-only."))
	}
	if name != "attachment_upload" && omniSecretValue(args) {
		return answer(nil, omniFailHint("secret_detected", "Remove the credential from the text."))
	}
	payload, f := deviceWork(s, func(work omniScope) (any, *omniFailure) {
		if out, f := omniPersonalCaller(work, name, args, meta); out != nil || f != nil {
			return out, f
		}
		return omniDispatch(work, name, args)
	})
	if f != nil && (f.Code == "not_a_member" || f.Code == "unauthenticated") {
		return nil, f
	}
	return answer(payload, f)
}
