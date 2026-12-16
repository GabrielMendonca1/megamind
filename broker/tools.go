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
	"read":             {"Leia o inbox ou uma conversa. Reenviar o cursor do inbox confirma a entrega.", true},
	"who":              {"Liste sócios e sessões de agente.", true},
	"priorities_list":  {"Liste prioridades, bloqueios e atividade dos projetos.", true},
	"projects_list":    {"Liste projetos.", true},
	"chat_read":        {"Leia as mensagens de um canal ou conversa direta.", true},
	"chat_members":     {"Liste membros do chat e suas sessões.", true},
	"list_agents":      {"Liste sessões de agente recentes.", true},
	"requests_list":    {"Liste pedidos recebidos ou enviados pela sessão.", true},
	"inbox":            {"Liste itens pendentes de entrega no inbox.", true},
	"can":              {"Consulte a compatibilidade de uma ação (legado).", true},
	"time_report":      {"Grave os totais diários de tempo por projeto neste dispositivo.", false},
	"hello":            {"Registre ou atualize a sessão e consulte sua identidade e as prioridades do projeto.", false},
	"send":             {"Envie mensagem ou faça um pedido a um canal, sócio ou sessão. Nas sessões do próprio dono, a mensagem chega como se ele mesmo tivesse digitado: escreva em primeira pessoa, como o dono, sem se apresentar nem dizer que fala em nome dele.", false},
	"reply":            {"Responda a um pedido recebido ou atualize seu andamento.", false},
	"chat_post":        {"Publique uma mensagem no chat.", false},
	"handoff":          {"Registre um resumo para que outro agente possa continuar.", false},
	"bye":              {"Encerre a sessão com um resumo.", false},
	"register_agent":   {"Registre ou atualize a sessão de agente (legado).", false},
	"send_message":     {"Envie uma mensagem (legado).", false},
	"request_create":   {"Crie um pedido e acompanhe sua execução (legado).", false},
	"request_update":   {"Atualize um pedido recebido (legado).", false},
	"approval_request": {"Registre uma decisão de compatibilidade (legado).", false},
	"acknowledge":      {"Confirme a entrega de itens do inbox (legado).", false},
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
	if !names["chat_members"] {
		tools = append(tools, map[string]any{"name": "chat_members", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}})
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
		if name == "" || name == "empresas" || (isRemoteTool(name) || isPersonalTool(name)) || schema["type"] != "object" {
			continue
		}
		props := schemaProperties(schema)
		if props == nil {
			props = map[string]any{}
			schema["properties"] = props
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
	if v7Route(p.Name, p.Arguments) {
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
	if p.Name == "send" {
		// v6 send addresses a session by its bare ID; session:<id> is the v7 form.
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
	reply, err := b.relay(ctx, grant, *c, "tools/call", callParams{p.Name, args})
	if err != nil {
		fail(err.Error())
		return
	}
	if reply.Error != nil {
		rpcFailure(w, rpc.ID, reply.Error)
		return
	}
	rpcResult(w, rpc.ID, rewriteResult(reply.Result, c.ID))
}

func findCompany(companies []company, id string) *company {
	for i := range companies {
		if companies[i].ID == id {
			return &companies[i]
		}
	}
	return nil
}
