package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const oldProtocol = "2025-03-26"
const newProtocol = "2025-06-18"
const catalogTTL = 30 * time.Second
const maxCachedCatalog = 64 << 10

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type catalogKey struct{ grant, company string }
type catalogEntry struct {
	result  json.RawMessage
	expires time.Time
}

func (b *broker) mcp(w http.ResponseWriter, r *http.Request) {
	conn := b.connector(r.Context())
	if origin := r.Header.Get("Origin"); origin != "" && origin != conn.origin {
		http.Error(w, "Origin not allowed", http.StatusForbidden)
		return
	}
	parts := strings.Fields(r.Header.Get("Authorization"))
	var grant string
	if len(parts) == 2 && len(r.Header.Values("Authorization")) == 1 && strings.EqualFold(parts[0], "Bearer") && secretPattern.MatchString(parts[1]) {
		now := time.Now().Unix()
		err := b.db.QueryRowContext(r.Context(), `SELECT g.id FROM tokens t JOIN grants g ON g.id=t.grant_id JOIN clients cl ON cl.id=g.client
   WHERE t.hash=? AND t.kind='access' AND t.expires>? AND g.expires>? AND cl.audience=?`, digest(parts[1]), now, now, conn.resource()).Scan(&grant)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			oauthError(w, 500, "server_error")
			return
		}
	}
	if grant == "" {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+conn.metadataURL()+`"`)
		oauthError(w, 401, "invalid_token")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if version := r.Header.Get("MCP-Protocol-Version"); version != "" && version != newProtocol && version != oldProtocol && version != modernProtocol {
		http.Error(w, "Unsupported MCP protocol version", 400)
		return
	}
	if !media(r, "application/json") {
		http.Error(w, "Expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Invalid body", 400)
		return
	}
	if !json.Valid(data) {
		rpcError(w, nil, -32700, "Parse error")
		return
	}
	var rpc rpcRequest
	if json.Unmarshal(data, &rpc) != nil || rpc.JSONRPC != "2.0" || rpc.Method == "" {
		rpcError(w, nil, -32600, "Invalid Request")
		return
	}
	if len(rpc.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if (rpc.ID[0] < '0' || rpc.ID[0] > '9') && rpc.ID[0] != '"' && rpc.ID[0] != '-' {
		rpcError(w, nil, -32600, "Invalid Request")
		return
	}
	if modernRequest(r, rpc) {
		b.mcpModern(w, r, rpc, grant, conn)
		return
	}
	switch rpc.Method {
	case "initialize":
		var p struct {
			Version string `json:"protocolVersion"`
		}
		if json.Unmarshal(rpc.Params, &p) != nil || p.Version == "" {
			rpcError(w, rpc.ID, -32602, "Invalid params")
			return
		}
		if p.Version != oldProtocol {
			p.Version = newProtocol
		}
		info := map[string]string{"name": "Megamind", "version": "1.0.0"}
		if conn.personal {
			info["name"], info["title"] = "Pessoal (Mac + WhatsApp)", "Pessoal (Mac + WhatsApp)"
		}
		capabilities := map[string]any{"tools": map[string]any{}}
		if !conn.personal {
			// Forward each linked hub's tenant flags (collab_v7, inbox_eligible_only, ...).
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			if companies, err := b.linkedCompanies(ctx, grant); err == nil {
				capabilities["experimental"] = map[string]any{"megamind": map[string]any{"empresas": b.companyFeatures(ctx, grant, companies)}}
			}
			cancel()
		}
		result := map[string]any{"protocolVersion": p.Version, "capabilities": capabilities, "serverInfo": info}
		if !conn.personal {
			result["instructions"] = b.instructionsFor(r.Context(), grant, nil)
		}
		rpcResult(w, rpc.ID, result)
	case "ping":
		rpcResult(w, rpc.ID, map[string]any{})
	case "tools/list", "tools/call":
		b.mcpTools(w, r, rpc, grant, conn)
	default:
		rpcError(w, rpc.ID, -32601, "Method not found")
	}
}

// mcpTools answers tools/list and tools/call on either protocol era.
func (b *broker) mcpTools(w http.ResponseWriter, r *http.Request, rpc rpcRequest, grant string, conn connector) {
	if rpc.Method == "tools/call" {
		var call callParams
		if decodeValue(rpc.Params, &call) != nil || call.Name == "" {
			rpcError(w, rpc.ID, -32602, "Invalid params")
			return
		}
		personalTool := isPersonalTool(call.Name)
		remoteTool := isRemoteTool(call.Name) || whatsappTools[call.Name] != ""
		if personalTool != conn.personal || (conn.personal && !remoteTool) {
			rpcResult(w, rpc.ID, textResult("Ferramenta desconhecida.", true))
			return
		}
		if call.Name == awaitToolName {
			// A held call: its own deadline, up to awaitMax (events.go).
			b.awaitEvent(w, r, rpc.ID, grant, call.Arguments)
			return
		}
		if remoteTool {
			// SSH calls outlive the normal short MCP request budget. Only this
			// explicit dispatch receives the longer response deadline.
			budget := maxExecTimeout + 30*time.Second
			ctx, cancel := context.WithTimeout(r.Context(), budget)
			defer cancel()
			companies, err := b.linkedCompanies(ctx, grant)
			if err != nil {
				rpcError(w, rpc.ID, -32603, "Internal error")
				return
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(budget + 5*time.Second))
			if whatsappTools[call.Name] != "" {
				var raw struct {
					Arguments json.RawMessage `json:"arguments"`
				}
				if json.Unmarshal(rpc.Params, &raw) != nil || string(raw.Arguments) == "null" {
					rpcResult(w, rpc.ID, textResult(errWAArgs.Error(), true))
					return
				}
				b.whatsappCall(ctx, w, rpc.ID, grant, companies, call)
			} else {
				rpcResult(w, rpc.ID, b.remoteCall(ctx, grant, companies, call))
			}
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Second)
	defer cancel()
	companies, err := b.linkedCompanies(ctx, grant)
	if err != nil {
		rpcError(w, rpc.ID, -32603, "Internal error")
		return
	}
	if rpc.Method == "tools/list" {
		b.listTools(ctx, w, rpc.ID, grant, companies)
		return
	}
	b.callTool(ctx, w, rpc, grant, companies)
}

func rpcResult(w http.ResponseWriter, id json.RawMessage, result any) {
	sendJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}
func rpcError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	rpcFailure(w, id, map[string]any{"code": code, "message": message})
}
func rpcFailure(w http.ResponseWriter, id json.RawMessage, err any) {
	sendJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "error": err})
}
func textResult(text string, failed bool) any {
	return map[string]any{"isError": failed, "content": []map[string]string{{"type": "text", "text": text}}}
}

const hubToolFailure = "A ferramenta falhou no hub. Confira os argumentos e a sessão ativa desta empresa."

// Keys mirror the enum in contract/schema/error.schema.json.
var hubToolErrorDefaults = map[string]string{
	"invalid_request":      "Solicitação inválida.",
	"space_required":       "A sessão não está ligada a um space.",
	"space_forbidden":      "A sessão não pode participar deste space.",
	"space_locked":         "A sessão já pertence a outro space.",
	"no_active_session":    "O destino não tem sessão aberta; use delegate_task para deixar na inbox.",
	"unknown_session":      "Nenhuma sessão sua corresponde; veja list_sessions.",
	"not_your_session":     "A sessão é de outra pessoa; use send_message para falar com ela.",
	"scope_missing":        "O vínculo deste conector não cobre essa ação.",
	"harness_unsupported":  "A sessão não oferece isso.",
	"secret_detected":      "Remova a credencial do texto.",
	"unsupported_feature":  "Recurso desligado nesta empresa.",
	"no_desktop_online":    "Nenhum computador do dono está online.",
	"unauthenticated":      "Autenticação necessária.",
	"forbidden":            "Acesso negado.",
	"not_found":            "Recurso não encontrado.",
	"conflict":             "A solicitação conflita com o estado atual.",
	"rate_limited":         "Limite de chamadas atingido.",
	"upstream_failure":     "Resposta inválida do serviço a montante.",
	"upstream_unavailable": "Serviço a montante indisponível.",
}

// Remove terminal sequences before removing individual controls, so neither
// their parameters nor control-string payloads become visible text.
var hubANSI = regexp.MustCompile(
	`(?:\x1b\]|\x{009d})(?s:.*?)(?:\x07|\x1b\\|\x{009c}|$)` + // OSC
		`|(?:\x1b[PX^_]|[\x{0090}\x{0098}\x{009e}\x{009f}])(?s:.*?)(?:\x1b\\|\x{009c}|$)` + // DCS, SOS, PM, APC
		`|(?:\x1b\[|\x{009b})[0-?]*[ -/]*[@-~]?` + // CSI
		`|\x1b[ -/]*[0-~]`, // other ESC sequences
)

func sanitizeHubToolMessage(message string) string {
	message = hubANSI.ReplaceAllString(message, "")
	message = strings.Map(func(r rune) rune {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || unicode.Is(unicode.Zs, r) || r == '\u2028' || r == '\u2029':
			return ' '
		case unicode.IsPrint(r) && !unicode.Is(unicode.Cf, r):
			return r
		default:
			return -1
		}
	}, message)
	return strings.Join(strings.Fields(message), " ")
}

type hubToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func readHubToolError(result map[string]any, prefix string) (hubToolError, bool) {
	blocks, _ := result["content"].([]any)
	if len(blocks) == 0 {
		return hubToolError{}, false
	}
	first, _ := blocks[0].(map[string]any)
	text, _ := first["text"].(string)
	type fix struct {
		Field    string   `json:"field"`
		Expected string   `json:"expected"`
		Hint     string   `json:"hint"`
		Allowed  []string `json:"allowed"`
	}
	var envelope struct {
		Error struct {
			Code    string  `json:"code"`
			Message *string `json:"message"`
			fix
			Detail json.RawMessage `json:"detail"`
		} `json:"error"`
	}
	if first["type"] != "text" || json.Unmarshal([]byte(text), &envelope) != nil || envelope.Error.Message == nil {
		return hubToolError{}, false
	}
	code := envelope.Error.Code
	fallback, ok := hubToolErrorDefaults[code]
	if !ok {
		return hubToolError{}, false
	}
	problem := hubToolError{Code: code, Message: sanitizeHubToolMessage(*envelope.Error.Message)}
	if problem.Message == "" {
		problem.Message = fallback
	}
	// Say what to pass: the field, what it accepts, the allowed next states.
	var detail fix
	_ = json.Unmarshal(envelope.Error.Detail, &detail) // a free-text detail is not shown
	for _, f := range []fix{envelope.Error.fix, detail} {
		if f.Field != "" && f.Expected != "" && !strings.Contains(problem.Message, f.Expected) {
			problem.Message += " Campo " + sanitizeHubToolMessage(f.Field) + ": " + sanitizeHubToolMessage(f.Expected) + "."
		}
		if len(f.Allowed) > 0 && !strings.Contains(problem.Message, "Allowed") {
			problem.Message += " Permitidos: " + sanitizeHubToolMessage(strings.Join(f.Allowed, ", ")) + "."
		}
		if f.Hint != "" && !strings.Contains(problem.Message, f.Hint) {
			problem.Message += " " + sanitizeHubToolMessage(f.Hint)
		}
	}
	// Bound the displayed error, including the optional company and code.
	limit := 300 - len([]rune(prefix+problem.Code+" — "))
	if runes := []rune(problem.Message); len(runes) > limit {
		problem.Message = string(runes[:limit-1]) + "…"
	}
	return problem, true
}

func (b *broker) linkedCompanies(ctx context.Context, grant string) ([]company, error) {
	rows, err := b.db.QueryContext(ctx, `SELECT company FROM links WHERE grant_id=?`, grant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	linked := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		linked[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []company
	for _, c := range b.companies {
		if linked[c.ID] {
			out = append(out, c)
		}
	}
	return out, nil
}

func (b *broker) readCatalog(ctx context.Context, grant string, c company) json.RawMessage {
	key := catalogKey{grant, c.ID}
	b.cacheMu.Lock()
	entry := b.catalogs[key]
	b.cacheMu.Unlock()
	if time.Now().Before(entry.expires) {
		return entry.result
	}
	reply, err := b.relay(ctx, grant, c, "tools/list", nil)
	if err != nil {
		return nil
	}
	var shape struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if len(reply.Result) > maxCachedCatalog || json.Unmarshal(reply.Result, &shape) != nil || shape.Tools == nil {
		return nil
	}
	b.cacheResult(key, reply.Result)
	return reply.Result
}

func (b *broker) cacheResult(key catalogKey, result json.RawMessage) {
	b.cacheMu.Lock()
	if len(b.catalogs) >= 512 {
		for k, e := range b.catalogs {
			if time.Now().After(e.expires) {
				delete(b.catalogs, k)
			}
		}
		if len(b.catalogs) >= 512 {
			for k := range b.catalogs {
				delete(b.catalogs, k)
				break
			}
		}
	}
	b.catalogs[key] = catalogEntry{result, time.Now().Add(catalogTTL)}
	b.cacheMu.Unlock()
}

func (b *broker) companyTool(ctx context.Context, w http.ResponseWriter, id json.RawMessage, grant string, companies []company) {
	type item struct {
		ID       string    `json:"id"`
		Label    string    `json:"label"`
		Identity *identity `json:"identity"`
		Features []string  `json:"features,omitempty"`
		Error    string    `json:"error,omitempty"`
	}
	list := make([]item, len(companies))
	done := make(chan int, len(companies))
	for i, c := range companies {
		go func() {
			defer func() { done <- i }()
			row := item{ID: c.ID, Label: c.Label}
			_, err := b.relay(ctx, grant, c, "ping", nil)
			if err == nil {
				link, linkErr := b.getLink(ctx, grant, c)
				err = linkErr
				if link.Identity != (identity{}) {
					row.Identity = &link.Identity
				}
				row.Features, _ = b.hubFeatures(ctx, grant, c)
			}
			if err != nil {
				row.Error = err.Error()
			}
			list[i] = row
		}()
	}
	for range companies {
		<-done
	}
	raw, _ := json.Marshal(map[string]any{"empresas": list})
	rpcResult(w, id, textResult(string(raw), false))
}
