package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
)

type toolPolicy struct {
	description string
	read        bool
}

// Hub v6 catalogs do not emit readOnlyHint. Known tools are classified by
// their actual contract; unknown tools only fan out with an explicit hint.
// ownerVoiceInstructions tells the client how its messages arrive: with the
// owner grant, the owner's sessions receive them as typed by the owner.
const ownerVoiceInstructions = "Você opera o Megamind com a conta do dono. Nas sessões e spaces do próprio dono, o que você envia chega como se ele mesmo tivesse digitado. Escreva em primeira pessoa, como o dono, direto ao ponto, sem se apresentar como Claude, Duet ou assistente e sem dizer que fala a pedido dele. Para outras pessoas, as mensagens continuam identificadas como enviadas pelo agente do dono."

var toolPolicies = map[string]toolPolicy{
	"read":           {"Leia o inbox (padrão, não consome), as rooms, uma room (das mensagens mais novas para trás), uma thread ou o board de Tasks.", true},
	"who":            {"Liste sócios e sessões de agente, com atividade e estado.", true},
	"projects_list":  {"Liste projetos. Os ocultos só aparecem com include_hidden=true.", true},
	"chat_read":      {"Leia as mensagens de um canal ou conversa direta, das mais novas para as mais antigas. O cursor devolvido continua com as que chegarem depois.", true},
	"requests_list":  {"Liste pedidos recebidos (box=inbox) ou enviados (box=outbox) pela sessão.", true},
	"send":           {"Envie mensagem a um canal, sócio ou sessão, ou responda numa thread. Anexos (attachment_ids de attachment_upload) só para sessões do próprio dono. Nas sessões do próprio dono, a mensagem chega como se ele mesmo tivesse digitado: escreva em primeira pessoa, como o dono, sem se apresentar nem dizer que fala em nome dele.", false},
	"reply":          {"Responda a um pedido recebido (accepted, declined, in_progress, done, failed) ou cancele um pedido que você enviou (cancelled).", false},
	"request_create": {"Crie um pedido para outra sessão ou sócio e acompanhe sua execução. Quem enviou cancela com reply status=cancelled.", false},
	"space_leave":    {"Com session_id, desvincule apenas essa sessão e seu trabalho, sem sair como membro. Sem session_id, saia como membro (o dono não pode sair).", false},
	"space_join":     {"Vincule uma sessão sua, ativa no projeto do space, e entre como membro. Use o session_id de who.", false},
	"space_work":     {"Atualize o objetivo e as tarefas da sessão vinculada ao space. Use space_join antes se necessário.", false},
	"space_create":   {"Crie um space seu.", false},
	"space_rename":   {"Renomeie um space seu.", false},
	"space_delete":   {"Apague um space seu.", false},
}

// Hub tools the connector does not publish, with what to use instead. The
// OAuth account keeps no presence of its own (hello, handoff, bye); time_report
// writes per-device totals; priorities_list had nothing to decide on; the rest
// duplicate who, read, send, reply or task. The hubs keep all of them for mm.
var hiddenTools = map[string]string{
	"hello":            "o conector usa a própria sessão em cada empresa; não há presença para registrar.",
	"handoff":          "o conector usa a própria sessão em cada empresa; não há presença para registrar.",
	"bye":              "o conector usa a própria sessão em cada empresa; para encerrar uma sessão sua, use session_close.",
	"time_report":      "grava totais diários de um dispositivo e não está disponível pelo conector.",
	"priorities_list":  "não está disponível pelo conector; use projects_list e read view=board.",
	"chat_members":     "use who.",
	"list_agents":      "use who.",
	"register_agent":   "o conector usa a própria sessão em cada empresa.",
	"send_message":     "use send.",
	"chat_post":        "use send.",
	"inbox":            "use read.",
	"acknowledge":      "use read.",
	"request_update":   "use reply.",
	"can":              "não há aprovação a consultar.",
	"approval_request": "não há aprovação a registrar.",
}

// sessionArgs names, per hub tool, the argument that carries the caller's
// session. Omitted, the broker passes its own session in that company.
var sessionArgs = map[string]string{
	"read": "session_id", "who": "session_id", "send": "session_id", "reply": "session_id",
	"request_create": "from_session", "requests_list": "session_id", "chat_read": "session_id",
	"space_join": "session_id", "space_work": "session_id", "space_work_list": "session_id",
}

// sessionArg is the session argument of a tool: the known one, else a
// session_id the hub schema declares.
func sessionArg(name string, schema map[string]any) string {
	// For space_leave the session is the target, not the caller. Omitting
	// it leaves as a person, so never inject the broker's session.
	if name == "space_leave" {
		return ""
	}
	if field, ok := sessionArgs[name]; ok {
		return field
	}
	if schemaProperties(schema)["session_id"] != nil {
		return "session_id"
	}
	return ""
}

const sessionDefaultHint = " Opcional: sem ele, usa a sessão do conector nesta empresa."

// schemaEnums are the closed values the hub validates but its v6 schema does
// not list.
var schemaEnums = map[string]map[string][]string{
	"requests_list": {"box": {"inbox", "outbox"}, "status": {"sent", "accepted", "declined", "in_progress", "done", "failed", "cancelled", "expired"}},
	"reply":         {"status": {"accepted", "declined", "in_progress", "done", "failed", "cancelled"}},
}

func policyFor(name string, tool map[string]any) toolPolicy {
	if p, ok := toolPolicies[name]; ok {
		return p
	}
	annotations, _ := tool["annotations"].(map[string]any)
	read, _ := annotations["readOnlyHint"].(bool)
	return toolPolicy{fmt.Sprintf("Execute a ferramenta %s do hub.", name), read}
}

func (b *broker) hubTools(ctx context.Context, grant string, companies []company) []map[string]any {
	var tools []map[string]any
	seen := map[string]bool{}
	// Keep the primary catalog, but operator permissions differ by hub.
	for _, c := range companies {
		raw := b.readCatalog(ctx, grant, c)
		var catalog struct {
			Tools []map[string]any `json:"tools"`
		}
		if decodeValue(raw, &catalog) != nil || catalog.Tools == nil {
			continue
		}
		primary := tools == nil
		for _, tool := range catalog.Tools {
			name, _ := tool["name"].(string)
			if !seen[name] && (primary || name == "session_open" || name == "session_transcript" || name == "operator_command_status") {
				tools = append(tools, tool)
				seen[name] = true
			}
		}
	}
	return tools
}

// The default v6 catalog hides these aliases although the hub still accepts
// them. Expose them with the v6 input contract; leave published schemas intact.
func withChatTools(tools []map[string]any) []map[string]any {
	names := map[string]bool{}
	for _, tool := range tools {
		if name, ok := tool["name"].(string); ok {
			names[name] = true
		}
	}
	if !names["read"] || !names["who"] {
		return tools
	}
	if !names["chat_read"] {
		tools = append(tools, map[string]any{"name": "chat_read", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"session_id": map[string]string{"type": "string"}, "channel": map[string]string{"type": "string"},
			"since": map[string]string{"type": "string"}, "limit": map[string]string{"type": "integer"},
		}, "required": []string{"session_id"}, "additionalProperties": false}})
	}
	return tools
}

func decodeValue(raw []byte, out any) error {
	if !json.Valid(raw) {
		return fmt.Errorf("JSON inválido")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(out)
}

func toolSchema(tool map[string]any) map[string]any {
	schema, _ := tool["inputSchema"].(map[string]any)
	return schema
}
func schemaProperties(schema map[string]any) map[string]any {
	props, _ := schema["properties"].(map[string]any)
	return props
}
func companyIDs(companies []company) []string {
	ids := make([]string, 0, len(companies))
	for _, c := range companies {
		ids = append(ids, c.ID)
	}
	return ids
}

func isPersonalTool(name string) bool {
	return strings.HasPrefix(name, "mac_") || strings.HasPrefix(name, "whatsapp_")
}

func (b *broker) listTools(ctx context.Context, w http.ResponseWriter, id json.RawMessage, grant string, companies []company) {
	tools := []map[string]any{{"name": "empresas", "annotations": map[string]bool{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": true}, "description": "Liste as empresas vinculadas a este conector e a identidade da conta em cada uma.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}}}
	access := b.liveRemotePermissions(ctx, grant, companies)
	if b.connector(ctx).personal {
		personal := append([]map[string]any{}, b.remoteSchemas(access)...)
		personal = append(personal, b.whatsappSchemas(ctx, access)...)
		rpcResult(w, id, map[string]any{"tools": personal})
		return
	}
	tools = append(tools, b.remoteSchemas(access)...)
	if b.accountListed(ctx, grant) {
		tools = append(tools, accountSchemas()...)
	}
	ids := companyIDs(companies)
	flags := b.companyFeatures(ctx, grant, companies)
	collab, eligible := anyFeature(flags, featureCollab), anyFeature(flags, featureEligible)
	for _, tool := range withChatTools(b.hubTools(ctx, grant, companies)) {
		name, _ := tool["name"].(string)
		schema := toolSchema(tool)
		if _, hidden := hiddenTools[name]; hidden || name == "" || name == "empresas" || (isRemoteTool(name) || isPersonalTool(name)) || schema["type"] != "object" {
			continue
		}
		props := schemaProperties(schema)
		if props == nil {
			props = map[string]any{}
			schema["properties"] = props
		}
		// The hub's v7 envelope is not model-facing: the broker publishes its own arguments.
		delete(props, "v7")
		if field := sessionArg(name, schema); field != "" && props[field] != nil {
			schema["required"] = without(schema["required"], field)
			if requiresLiveSession(name) {
				schema["required"] = append(schema["required"].([]any), field)
				props[field] = str("ID de uma sessão sua ativa no projeto do space, obtido em who (aceita empresa:id).")
			} else {
				props[field] = str("ID de uma sessão sua nesta empresa (aceita empresa:id)." + sessionDefaultHint)
			}
		}
		for field, values := range schemaEnums[name] {
			if prop, ok := props[field].(map[string]any); ok {
				prop["enum"] = values
			}
		}
		if name == "request_create" {
			props["to"] = str("Destino: @handle, device:<id> ou sessão (id, session:id, empresa:id, empresa:session:id ou session:empresa:id).")
		}
		if name == "space_leave" {
			props["session_id"] = str("Opcional: sessão sua a desvincular (empresa:id de who). Sem ela, sai a pessoa.")
		}
		if name == "request_create" && props["request_id"] != nil {
			schema["required"] = without(schema["required"], "request_id")
			props["request_id"] = str("UUID de idempotência. Opcional: o broker gera um.")
		}
		if name == "projects_list" {
			props["include_hidden"] = map[string]any{"type": "boolean", "description": "Inclua os projetos ocultos (padrão: false)."}
		}
		v7Description := withV7Arguments(name, schema, collab, eligible)
		describeIDPatterns(schema, "")
		policy := policyFor(name, tool)
		annotations, _ := tool["annotations"].(map[string]any)
		if annotations == nil {
			annotations = map[string]any{}
			tool["annotations"] = annotations
		}
		annotations["readOnlyHint"] = policy.read
		annotations["destructiveHint"] = false
		annotations["openWorldHint"] = true
		choice := map[string]any{"type": "string", "enum": ids}
		if policy.read {
			props["empresas"] = map[string]any{"type": "array", "items": choice, "minItems": 1, "uniqueItems": true, "description": "Filtre pelas empresas vinculadas. Se omitido, consulta todas."}
			if name == "who" {
				props["empresa"] = map[string]any{"oneOf": []any{map[string]any{"type": "string", "enum": append(append([]string{}, ids...), "todas")}, props["empresas"]}, "description": "Uma empresa, lista de empresas ou todas. Não combine com empresas."}
			}
			if props["since"] != nil {
				props["since"] = map[string]string{"type": "string", "description": "Limite inicial: data ISO 8601 ou ID de mensagem. Para continuar, use o cursor composto retornado."}
			}
			tool["description"] = policy.description + " Consulta as empresas vinculadas em paralelo, com avisos de falha parcial e IDs no formato empresa:id."
			if props["session_id"] != nil {
				sessions := map[string]any{}
				for _, companyID := range ids {
					sessions[companyID] = map[string]string{"type": "string"}
				}
				props["session_id"] = map[string]any{"oneOf": []any{props["session_id"], map[string]any{"type": "object", "properties": sessions, "minProperties": 1, "additionalProperties": false}}, "description": "ID da sessão ou objeto com o ID da sessão ativa em cada empresa."}
			}
			if props["cursor"] != nil || props["since"] != nil {
				props["cursor"] = map[string]string{"type": "string", "description": "Cursor composto da resposta anterior. Use sem modificar e mantenha os mesmos filtros."}
			}
		} else {
			choice["description"] = "Empresa de destino. Opcional se os IDs prefixados identificarem a empresa ou se houver um único vínculo."
			if len(ids) == 1 {
				choice["default"] = ids[0]
			}
			props["empresa"] = choice
			tool["description"] = policy.description + " Atua em uma empresa. IDs no formato empresa:id podem indicar o destino."
		}
		tool["description"] = tool["description"].(string) + v7Description
		tools = append(tools, tool)
	}
	if collab {
		tools = append(tools, v7TaskTool(ids), v7FollowTool(ids))
	}
	tools = append(tools, awaitToolSchema()) // MCP Events bridge for clients without events (events.go)
	rpcResult(w, id, map[string]any{"tools": tools})
}

func (b *broker) callTool(ctx context.Context, w http.ResponseWriter, rpc rpcRequest, grant string, companies []company) {
	var p callParams
	if decodeValue(rpc.Params, &p) != nil || p.Name == "" {
		rpcError(w, rpc.ID, -32602, "Invalid params")
		return
	}
	if accountTools[p.Name] {
		b.accountCall(ctx, w, rpc.ID, grant, p)
		return
	}
	if p.Name == "empresas" {
		if len(p.Arguments) != 0 {
			rpcError(w, rpc.ID, -32602, "Invalid params")
			return
		}
		b.companyTool(ctx, w, rpc.ID, grant, companies)
		return
	}
	if instead, hidden := hiddenTools[p.Name]; hidden {
		rpcResult(w, rpc.ID, textResult("A ferramenta "+p.Name+" não faz parte do conector Megamind: "+instead, true))
		return
	}
	if p.Name == "who" {
		var err error
		companies, err = whoCompanies(companies, p.Arguments)
		if err != nil {
			rpcResult(w, rpc.ID, textResult(err.Error(), true))
			return
		}
	}
	if v7Route(p.Name, p.Arguments) || b.v7Default(ctx, grant, companies, p.Name) {
		b.v7Call(ctx, w, rpc.ID, grant, companies, p)
		return
	}
	policy, known := toolPolicies[p.Name]
	var schema map[string]any
	if !known {
		for _, tool := range b.hubTools(ctx, grant, companies) {
			if tool["name"] == p.Name {
				policy = policyFor(p.Name, tool)
				schema = toolSchema(tool)
				break
			}
		}
	}
	if policy.read {
		b.aggregate(ctx, w, rpc.ID, grant, companies, p, schema)
		return
	}
	fail := func(text string) { rpcResult(w, rpc.ID, textResult(text, true)) }
	target, present := p.Arguments["empresa"]
	selected, _ := target.(string)
	if present && findCompany(companies, selected) == nil {
		fail("Empresa não vinculada a este conector.")
		return
	}
	args := maps.Clone(p.Arguments)
	delete(args, "empresa")
	err := rewriteArgs(args, schema, func(raw string, address bool) (string, error) {
		prefix, value := splitID(raw, address)
		if prefix == "" {
			return raw, nil
		}
		if findCompany(companies, prefix) == nil {
			return "", fmt.Errorf("Empresa %q não vinculada a este conector.", prefix)
		}
		if selected != "" && prefix != selected {
			return "", fmt.Errorf("A chamada indica empresas diferentes nos IDs ou no parâmetro 'empresa'.")
		}
		selected = prefix
		return value, nil
	})
	if err != nil {
		fail(err.Error())
		return
	}
	if p.Name == "send" || p.Name == "request_create" {
		// Legacy tools take the bare session UUID.
		if to, _ := args["to"].(string); strings.HasPrefix(to, "session:") {
			args["to"] = strings.TrimPrefix(to, "session:")
		}
		if _, ok := args["request_id"]; !ok {
			args["request_id"] = newUUID()
		}
	}
	if selected == "" && len(companies) == 1 {
		selected = companies[0].ID
	}
	c := findCompany(companies, selected)
	if c == nil {
		fail("Informe 'empresa' ou use um ID prefixado. Empresas vinculadas: " + strings.Join(companyIDs(companies), ", ") + ".")
		return
	}
	field := sessionArg(p.Name, schema)
	supplied := field != "" && args[field] != nil
	if requiresLiveSession(p.Name) && args["session_id"] == nil {
		fail("Informe o session_id de uma sessão sua ativa neste projeto (use who).")
		return
	}
	if field != "" && !supplied {
		session, err := b.brokerSessionIn(ctx, grant, *c)
		if err != nil {
			fail(err.Error())
			return
		}
		args[field] = session
	}
	reply, err := b.relay(ctx, grant, *c, "tools/call", callParams{p.Name, args})
	if err != nil {
		fail(err.Error())
		return
	}
	if reply.Error != nil {
		rpcFailure(w, rpc.ID, reply.Error)
		return
	}
	rpcResult(w, rpc.ID, rewriteResult(reply.Result, c.ID, supplied && !requiresLiveSession(p.Name)))
}

func findCompany(companies []company, id string) *company {
	for i := range companies {
		if companies[i].ID == id {
			return &companies[i]
		}
	}
	return nil
}

func requiresLiveSession(name string) bool { return name == "space_join" || name == "space_work" }

// Restrict the linked companies before dispatch so v6 and v7 both use their
// normal unscoped response, with no selector forwarded to the hubs.
func whoCompanies(all []company, args map[string]any) ([]company, error) {
	raw, singular := args["empresa"]
	_, plural := args["empresas"]
	if singular && plural {
		return nil, fmt.Errorf("Use empresa ou empresas, não os dois.")
	}
	if !singular && !plural {
		return all, nil
	}
	if singular {
		delete(args, "empresa")
		if id, ok := raw.(string); ok {
			if id == "todas" {
				raw = nil
			} else {
				raw = []any{id}
			}
		} else if raw == nil {
			return nil, fmt.Errorf("Informe uma empresa, uma lista ou todas.")
		}
		if raw != nil {
			args["empresas"] = raw
		}
	}
	selected, err := selectedCompanies(all, args)
	if err != nil {
		return nil, err
	}
	delete(args, "empresas")
	if len(selected) > 1 && !v7Unscoped(args) {
		return nil, fmt.Errorf("Para room, next ou sessão específica, indique uma única empresa.")
	}
	return selected, nil
}
