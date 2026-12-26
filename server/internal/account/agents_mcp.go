package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/henrygd/beszel/internal/remote"
)

// The MCP endpoint of the agents. It is stateless and speaks two eras of the
// protocol: the 2025 revisions, with initialize, and 2026-07-28, where every
// request carries its version, identity and capabilities in _meta and names
// its method in headers. MCP Events exists only in the second.

const (
	mcpFirst  = "2025-03-26"
	mcpSecond = "2025-06-18"
	mcpModern = "2026-07-28"

	agentCallsEach = 4 // calls at once of one connection
	agentCallsAll  = 32
	agentCallTime  = 55 * time.Second
)

var mcpVersions = []string{mcpModern, mcpSecond, mcpFirst}

// JSON-RPC error codes of the 2026-07-28 transport and of MCP Events (SEP-3415).
const (
	codeHeaderMismatch = -32020
	codeUnsupportedVer = -32022
	codeNotFound       = -32023
	codeForbidden      = -32024
	codeExhausted      = -32025
	codeUnsupported    = -32026
	codeCallback       = -32027
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func rpcResult(w http.ResponseWriter, id json.RawMessage, result any) {
	respond(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func rpcFail(w http.ResponseWriter, status int, id json.RawMessage, err any) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	respond(w, status, map[string]any{"jsonrpc": "2.0", "id": id, "error": err})
}

func textResult(text string, failed bool) map[string]any {
	return map[string]any{"isError": failed, "content": []map[string]string{{"type": "text", "text": text}}}
}

func structuredResult(v any) map[string]any {
	raw, _ := json.Marshal(v)
	out := textResult(string(raw), false)
	out["structuredContent"] = v
	return out
}

// slots counts what runs at once, for each key and in all.
type slots struct {
	mu   sync.Mutex
	all  int
	each map[string]int
}

// take answers how to give the slot back; nil when there is none, and whether
// it is the key's own limit.
func (c *slots) take(key string, each, all int) (release func(), own bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.each == nil {
		c.each = map[string]int{}
	}
	if own = c.each[key] >= each; own || c.all >= all {
		return nil, own
	}
	c.all++
	c.each[key]++
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.all--
		if c.each[key]--; c.each[key] == 0 {
			delete(c.each, key)
		}
	}, false
}

// hold gives a waiting call d to answer.
func hold(w http.ResponseWriter, d time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(d))
}

func (s *Server) mcp(c connector) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A page of another site must not reach this through a browser.
		if origin := r.Header.Get("Origin"); origin != "" && origin != s.URL && origin != originOf(c.mcp) {
			http.Error(w, "Origin not allowed", http.StatusForbidden)
			return
		}
		g, ok := s.bearerAgent(r, c)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+c.metadata()+`"`)
			oauthFail(w, 401, "invalid_token", "Connect this agent first")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		header := r.Header.Get("MCP-Protocol-Version")
		if header != "" && !slices.Contains(mcpVersions, header) {
			http.Error(w, "Unsupported MCP protocol version", 400)
			return
		}
		if mediaType(r) != "application/json" {
			http.Error(w, "Expected application/json", http.StatusUnsupportedMediaType)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Invalid body", 400)
			return
		}
		var rpc rpcRequest
		if !json.Valid(data) {
			rpcFail(w, 200, nil, rpcError{-32700, "Parse error", nil})
			return
		}
		if json.Unmarshal(data, &rpc) != nil || rpc.JSONRPC != "2.0" || rpc.Method == "" {
			rpcFail(w, 200, nil, rpcError{-32600, "Invalid Request", nil})
			return
		}
		if len(rpc.ID) == 0 { // a notification
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if first := rpc.ID[0]; (first < '0' || first > '9') && first != '"' && first != '-' {
			rpcFail(w, 200, nil, rpcError{-32600, "Invalid Request", nil})
			return
		}
		// Everything below ends when the connection or the account does.
		ctx, done := s.running.start(r.Context(), g.ID, g.account.ID)
		defer done()
		if _, ok := s.liveAgent(g.ID); !ok {
			oauthFail(w, 401, "invalid_token", "This connection ended")
			return
		}
		r = r.WithContext(ctx)
		if header == mcpModern || rpcVersion(rpc) != "" {
			s.mcpModern(w, r, rpc, g, c)
			return
		}
		if s.bothEras(w, r, rpc, g, c, func(result any) any { return result }) {
			return
		}
		switch rpc.Method {
		case "initialize":
			var p struct {
				Version string `json:"protocolVersion"`
			}
			if json.Unmarshal(rpc.Params, &p) != nil || p.Version == "" {
				rpcFail(w, 200, rpc.ID, rpcError{-32602, "Invalid params", nil})
				return
			}
			if p.Version != mcpFirst {
				p.Version = mcpSecond
			}
			capabilities := agentCapabilities(c)
			result := map[string]any{"protocolVersion": p.Version, "capabilities": capabilities, "serverInfo": serverInfo(c)}
			if !c.personal() {
				companies := map[string]any{}
				for _, v := range s.profiles(ctx, g) {
					if v.Error == "" {
						companies[v.ID] = map[string]any{"label": v.Label, "features": v.Features}
					}
				}
				capabilities["experimental"] = map[string]any{"megamind": map[string]any{"empresas": companies}}
				result["instructions"] = s.agentInstructions(ctx, g)
			}
			rpcResult(w, rpc.ID, result)
		default:
			rpcFail(w, 200, rpc.ID, rpcError{-32601, "Method not found", nil})
		}
	}
}

// bothEras answers the methods that mean the same in both, in the shape of one.
func (s *Server) bothEras(w http.ResponseWriter, r *http.Request, rpc rpcRequest, g agent, c connector, shape func(any) any) bool {
	var result, fault any
	switch {
	case rpc.Method == "ping":
		result = map[string]any{}
	case rpc.Method == "tools/list" || rpc.Method == "tools/call":
		result, fault = s.agentTools(w, r, rpc, g, c)
	case skillsMethod(rpc.Method) && !c.personal():
		found, e := s.agentSkills(r.Context(), g, rpc.Method, rpc.Params)
		if result = found; e != nil {
			fault = e
		}
	default:
		return false
	}
	if fault != nil {
		rpcFail(w, 200, rpc.ID, fault)
	} else {
		rpcResult(w, rpc.ID, shape(result))
	}
	return true
}

// agentCapabilities is what both eras announce; the second adds MCP Events.
func agentCapabilities(c connector) map[string]any {
	out := map[string]any{"tools": map[string]any{}}
	if !c.personal() {
		out["resources"], out["extensions"] = map[string]any{}, map[string]any{skillsExtension: map[string]any{}}
	}
	return out
}

func serverInfo(c connector) map[string]string {
	if c.personal() {
		return map[string]string{"name": "Pessoal (Mac + WhatsApp)", "title": "Pessoal (Mac + WhatsApp)", "version": "1.1.0"}
	}
	return map[string]string{"name": "Megamind", "version": "1.1.0"}
}

type rpcMeta struct {
	Meta map[string]any `json:"_meta"`
	Name *string        `json:"name"`
	URI  *string        `json:"uri"`
}

func rpcVersion(rpc rpcRequest) string {
	var p rpcMeta
	if len(rpc.Params) > 0 && json.Unmarshal(rpc.Params, &p) == nil {
		v, _ := p.Meta["io.modelcontextprotocol/protocolVersion"].(string)
		return v
	}
	return ""
}

// knowsSkills: the client declared the skills extension. Only the 2026-07-28
// protocol says so in every request.
func knowsSkills(rpc rpcRequest) bool {
	var p struct {
		Meta struct {
			Client struct {
				Extensions map[string]any `json:"extensions"`
			} `json:"io.modelcontextprotocol/clientCapabilities"`
		} `json:"_meta"`
	}
	if len(rpc.Params) == 0 || json.Unmarshal(rpc.Params, &p) != nil {
		return false
	}
	_, ok := p.Meta.Client.Extensions[skillsExtension]
	return ok
}

func headerValue(v string) (string, bool) {
	if strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?=") && len(v) >= len("=?base64??=") {
		raw, err := base64.StdEncoding.DecodeString(v[len("=?base64?") : len(v)-2])
		return string(raw), err == nil
	}
	return v, true
}

// complete marks a result of the 2026-07-28 protocol.
func complete(c connector, result any) map[string]any {
	out, ok := result.(map[string]any)
	if !ok {
		raw, _ := json.Marshal(result)
		if json.Unmarshal(raw, &out) != nil || out == nil {
			out = map[string]any{}
		}
	}
	out["resultType"] = "complete"
	meta, _ := out["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["io.modelcontextprotocol/serverInfo"] = serverInfo(c)
	out["_meta"] = meta
	return out
}

func (s *Server) mcpModern(w http.ResponseWriter, r *http.Request, rpc rpcRequest, g agent, c connector) {
	refuse := func(status, code int, message string, data any) {
		rpcFail(w, status, rpc.ID, rpcError{code, message, data})
	}
	header, version := r.Header.Get("MCP-Protocol-Version"), rpcVersion(rpc)
	switch {
	case version == "" || header == "":
		refuse(400, codeHeaderMismatch, "Header mismatch: MCP-Protocol-Version and _meta io.modelcontextprotocol/protocolVersion are both required", nil)
		return
	case version != mcpModern:
		refuse(400, codeUnsupportedVer, "Unsupported protocol version", map[string]any{"supported": mcpVersions, "requested": version})
		return
	case header != version:
		refuse(400, codeHeaderMismatch, "Header mismatch: MCP-Protocol-Version does not match _meta", nil)
		return
	case r.Header.Get("Mcp-Method") != rpc.Method:
		refuse(400, codeHeaderMismatch, "Header mismatch: Mcp-Method does not match method", nil)
		return
	}
	switch rpc.Method {
	case "tools/call", "events/poll", "events/stream", "events/subscribe", "events/unsubscribe", "prompts/get", "resources/read":
		var p rpcMeta
		_ = json.Unmarshal(rpc.Params, &p)
		want := ""
		if p.Name != nil {
			want = *p.Name
		} else if p.URI != nil {
			want = *p.URI
		}
		if got, ok := headerValue(r.Header.Get("Mcp-Name")); r.Header.Get("Mcp-Name") == "" || !ok || got != want {
			refuse(400, codeHeaderMismatch, "Header mismatch: Mcp-Name does not match params.name", nil)
			return
		}
	}
	answer := func(result any) { rpcResult(w, rpc.ID, complete(c, result)) }
	if s.bothEras(w, r, rpc, g, c, func(result any) any {
		out := complete(c, result)
		if rpc.Method == "tools/list" { // the catalog follows what the connection reaches
			out["ttlMs"], out["cacheScope"] = 60000, "private"
		}
		return out
	}) {
		return
	}
	if c.personal() && strings.HasPrefix(rpc.Method, "events/") {
		refuse(404, -32601, "Method not found", nil)
		return
	}
	switch rpc.Method {
	case "server/discover":
		capabilities := agentCapabilities(c)
		result := map[string]any{"supportedVersions": mcpVersions, "capabilities": capabilities, "ttlMs": 300000, "cacheScope": "private"}
		if !c.personal() {
			capabilities["extensions"].(map[string]any)[eventsExtension] = map[string]any{"listChanged": true}
			result["instructions"] = s.agentInstructions(r.Context(), g)
		}
		answer(result)
	case "subscriptions/listen":
		s.listen(w, r, rpc, g, c)
	case "events/list":
		answer(map[string]any{"events": eventDescriptors()})
	case "events/poll", "events/stream", "events/subscribe", "events/unsubscribe":
		var req eventRequest
		if json.Unmarshal(rpc.Params, &req) != nil || req.Name == "" {
			refuse(200, -32602, "Invalid params", nil)
			return
		}
		if rpc.Method == "events/stream" {
			s.eventsStream(w, r, rpc.ID, g, req)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
		result := map[string]any{}
		var e *rpcError
		switch rpc.Method {
		case "events/poll":
			result, e = s.eventsPoll(ctx, g, req)
		case "events/subscribe": // the challenge to the address happens in this call
			result, e = s.eventsSubscribe(ctx, g, rpc.Params)
		default:
			e = s.eventsUnsubscribe(g, rpc.Params)
		}
		if e != nil {
			rpcFail(w, 200, rpc.ID, e)
			return
		}
		answer(result)
	default:
		refuse(404, -32601, "Method not found", nil)
	}
}

// listen serves subscriptions/listen. The only notification this server can
// send there says that the list of events changed, which it never does while it
// runs: the stream acknowledges and stays quiet until the client leaves.
func (s *Server) listen(w http.ResponseWriter, r *http.Request, rpc rpcRequest, g agent, c connector) {
	release, _ := s.streams.take(g.ID, streamsEach, math.MaxInt)
	if release == nil {
		rpcFail(w, 200, rpc.ID, tooManyStreams)
		return
	}
	defer release()
	var p struct {
		Notifications map[string]any `json:"notifications"`
	}
	_ = json.Unmarshal(rpc.Params, &p)
	agreed := map[string]any{}
	if v, _ := p.Notifications["eventsListChanged"].(bool); v && !c.personal() {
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

// agentTools answers tools/list and tools/call, on either era.
func (s *Server) agentTools(w http.ResponseWriter, r *http.Request, rpc rpcRequest, g agent, c connector) (any, any) {
	var call struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if rpc.Method == "tools/call" && (decodeNumbers(rpc.Params, &call) != nil || call.Name == "") {
		return nil, rpcError{-32602, "Invalid params", nil}
	}
	ctx := r.Context()
	if call.Name != "" {
		switch forThis := remote.PersonalTool(call.Name) == c.personal(); {
		case !forThis:
			return textResult("Ferramenta desconhecida.", true), nil
		case call.Name == awaitToolName: // it holds the call for as long as it was asked to
			return s.awaitEvent(ctx, w, g, call.Arguments), nil
		case remote.PersonalTool(call.Name) || remote.VMTool(call.Name):
			return s.machineTool(ctx, w, g, call.Name, call.Arguments)
		}
	}
	release, own := s.agentCalls.take(g.ID, agentCallsEach, agentCallsAll)
	if release == nil {
		busy := "Limite global de chamadas simultâneas atingido. Tente novamente em instantes."
		if own {
			busy = "Limite de chamadas simultâneas desta conexão atingido."
		}
		if call.Name == "" {
			return nil, rpcError{-32603, busy, nil}
		}
		return textResult(busy, true), nil
	}
	defer release()
	hold(w, agentCallTime+10*time.Second)
	ctx, cancel := context.WithTimeout(ctx, agentCallTime)
	defer cancel()
	if call.Name == "" {
		tools := s.agentCatalog(ctx, g, c)
		if knowsSkills(rpc) { // it reads them with the extension
			tools = slices.DeleteFunc(tools, func(t map[string]any) bool { return t["name"] == skillsTool })
		}
		return map[string]any{"tools": tools}, nil
	}
	return s.agentCall(ctx, g, call.Name, call.Arguments), nil
}

type agentTrouble struct{ Heading, State, Next, Code string }

const askAgain = "Volte ao seu agente e conecte o Megamind de novo: ele abre um pedido novo."

var agentTroubles = map[string]agentTrouble{
	"temporarily_unavailable": {"Muitas tentativas agora", "O Megamind recusou este pedido para se proteger de excesso de tentativas.", "Espere um minuto. " + askAgain, ""},
	"invalid_client":          {"Adicione o conector de novo", "O registro deste agente no Megamind expirou ou não existe mais.", "No agente, remova o conector Megamind, adicione de novo com o mesmo endereço e conecte.", ""},
	"consent_expired":         {"Este pedido expirou", "Cada pedido vale 15 minutos, neste navegador, e só pode ser usado uma vez.", askAgain, ""},
	"login_required":          {"Entre de novo", "Sua sessão neste navegador terminou.", askAgain, ""},
	"nothing_chosen":          {"Escolha o que o agente alcança", "Nenhuma empresa e nenhuma sessão pessoal foi marcada.", "Volte com o botão Voltar do navegador e marque ao menos uma opção.", ""},
	"access_denied":           {"Esta conta não tem acesso", "Só quem é dono do Mac ou do WhatsApp configurado neste servidor pode conectar um agente aqui.", "Entre com a conta do dono e tente de novo.", ""},
}

// problemOf explains a refused connection to the person whose browser it
// opened in.
func problemOf(f fault) agentTrouble {
	trouble, ok := agentTroubles[f.code]
	switch {
	case ok:
	case f.status >= 500:
		trouble = agentTrouble{"A conexão não foi concluída", "O Megamind não conseguiu concluir agora.", "Espere alguns minutos. " + askAgain, ""}
	default:
		trouble = agentTrouble{"Pedido de conexão inválido", "O agente abriu o Megamind com um pedido que ele não aceita. Nada foi conectado.", "Remova o conector Megamind no agente e adicione de novo. Se continuar, avise quem cuida do servidor.", ""}
	}
	trouble.Code = f.code
	return trouble
}

func originOf(address string) string { u, _ := url.Parse(address); return u.Scheme + "://" + u.Host }
