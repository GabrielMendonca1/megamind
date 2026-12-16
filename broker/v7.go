package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Megamind v7 relay. The hub keeps the v6 schemas in tools/list and accepts
// the v7 shape as an envelope: who/read/reply take {v7:{session_id,...}} with
// collab_v7, and send takes it with inbox_eligible_only. Follow is a hello
// field. The broker publishes the model-facing v7 arguments, routes each v7
// call to one company and passes the hub's opaque `next` through, prefixed
// with the company, instead of the aggregated legacy cursor.

const (
	featureCollab   = "collab_v7"
	featureEligible = "inbox_eligible_only"
)

// hubFeatures returns the tenant flags the hub advertises in initialize.
// ok is false when the hub could not be asked.
func (b *broker) hubFeatures(ctx context.Context, grant string, c company) ([]string, bool) {
	key := catalogKey{grant, c.ID + "\x00features"}
	b.cacheMu.Lock()
	entry := b.catalogs[key]
	b.cacheMu.Unlock()
	var features []string
	if entry.result != nil && json.Unmarshal(entry.result, &features) == nil && time.Now().Before(entry.expires) {
		return features, true
	}
	reply, err := b.relay(ctx, grant, c, "initialize", map[string]any{"protocolVersion": oldProtocol, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "megamind-broker", "version": "7"}})
	if err != nil || len(reply.Error) != 0 || len(reply.Result) > maxCachedCatalog {
		return nil, false
	}
	var result struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if json.Unmarshal(reply.Result, &result) != nil {
		return nil, false
	}
	features = []string{}
	for _, raw := range result.Capabilities {
		var flags struct {
			Features []string `json:"features"`
		}
		if json.Unmarshal(raw, &flags) == nil {
			for _, f := range flags.Features {
				if !slices.Contains(features, f) {
					features = append(features, f)
				}
			}
		}
	}
	slices.Sort(features)
	raw, _ := json.Marshal(features)
	b.cacheResult(key, raw)
	return features, true
}

func (b *broker) companyFeatures(ctx context.Context, grant string, companies []company) map[string]any {
	out := make([]any, len(companies))
	done := make(chan struct{}, len(companies))
	for i, c := range companies {
		go func() {
			defer func() { done <- struct{}{} }()
			if features, ok := b.hubFeatures(ctx, grant, c); ok {
				out[i] = map[string]any{"label": c.Label, "features": features}
			}
		}()
	}
	for range companies {
		<-done
	}
	result := map[string]any{}
	for i, c := range companies {
		if out[i] != nil {
			result[c.ID] = out[i]
		}
	}
	return result
}

func anyFeature(byCompany map[string]any, feature string) bool {
	for _, v := range byCompany {
		entry, _ := v.(map[string]any)
		features, _ := entry["features"].([]string)
		if slices.Contains(features, feature) {
			return true
		}
	}
	return false
}

func str(desc string) map[string]any {
	return map[string]any{"type": "string", "minLength": 1, "description": desc}
}

var (
	v7Next  = str("Token `next` da página anterior (v7), sem editar. Já indica a empresa.")
	v7Limit = map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "description": "Itens por página (v7, padrão 25)."}
	v7Refs  = map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"type", "value"}, "properties": map[string]any{
		"type":  map[string]any{"type": "string", "enum": []string{"pr", "commit", "branch", "file", "url"}},
		"value": map[string]any{"anyOf": []any{map[string]any{"type": "string", "minLength": 1}, map[string]any{"type": "object", "additionalProperties": false, "required": []string{"message", "name"}, "properties": map[string]any{"message": map[string]string{"type": "string"}, "name": map[string]string{"type": "string"}}}}},
	}}}
	v7Parts = map[string]any{"type": "array", "description": "Partes da mensagem (v7), em vez de body.", "items": map[string]any{"anyOf": []any{
		map[string]any{"type": "object", "additionalProperties": false, "required": []string{"type", "text"}, "properties": map[string]any{"type": map[string]any{"const": "text"}, "text": map[string]any{"type": "string", "minLength": 1}}},
		map[string]any{"type": "object", "additionalProperties": false, "required": []string{"type", "url"}, "properties": map[string]any{"type": map[string]any{"const": "link"}, "url": map[string]any{"type": "string", "minLength": 1}}},
		map[string]any{"type": "object", "additionalProperties": false, "required": []string{"type", "value"}, "properties": map[string]any{"type": map[string]any{"const": "data"}, "value": map[string]any{}}},
	}}}
	v7Ref       = "Referência tipada chat:<id>, direct:<id> ou request:<id> (aceita o prefixo da empresa, ex. omni:direct:<id>)."
	v7SessionID = "ID da sua sessão de agente nesta empresa (de hello). Opcional em read/who v7: sem ele, o broker usa a própria sessão ociosa."
)

func v7TaskTool(ids []string) map[string]any {
	choice := map[string]any{"type": "string", "enum": ids, "description": "Empresa de destino. Opcional se os IDs prefixados indicarem a empresa ou se houver um único vínculo."}
	return map[string]any{"name": "task", "description": "Abra, entregue (handoff), conclua ou abandone uma Task do board de uma room (Megamind v7). Atua em uma empresa.",
		"annotations": map[string]bool{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": true},
		"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"op"}, "properties": map[string]any{
			"op":         map[string]any{"type": "string", "enum": []string{"open", "claim", "drop", "handoff", "done"}, "description": "open: room,title,body; claim: id,revision,bound_repo; drop (cancelar): id,revision; handoff: id,revision,to; done: id,revision,result."},
			"session_id": str("ID da sua sessão nesta empresa (de hello). Opcional; por padrão usa a sessão do broker."),
			"bound_repo": str("Repositório da Task (repo_key de read view=board), obrigatório para claim."),
			"room":       str("Room (projeto) da Task, para open."), "title": str("Título, para open."), "body": str("Descrição, para open."),
			"thread": str("Thread de origem, para open. " + v7Ref), "repo": str("Repositório (repo_key), para open."),
			"to": str("Destinatário (@handle ou actor:pb:<id>), para open ou handoff."), "id": str("ID da Task (de read view=board)."),
			"revision": map[string]any{"type": "integer", "minimum": 0, "description": "Revisão atual da Task (de read view=board)."},
			"result":   str("Resultado, para done."), "refs": v7Refs, "empresa": choice,
		}}}
}

func v7FollowTool(ids []string) map[string]any {
	choice := map[string]any{"type": "string", "enum": ids, "description": "Empresa de destino. Opcional se o ID prefixado indicar a empresa ou se houver um único vínculo."}
	return map[string]any{"name": "follow", "description": "Ative ou desative o acompanhamento de uma room, thread ou Task (Megamind v7). Vale para a sua conta na empresa.",
		"annotations": map[string]bool{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": true},
		"inputSchema": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "id", "on"}, "properties": map[string]any{
			"kind": map[string]any{"type": "string", "enum": []string{"room", "thread", "task"}},
			"id":   str("Room, thread (chat:<id>) ou ID da Task; aceita o prefixo da empresa."),
			"on":   map[string]any{"type": "boolean"}, "empresa": choice,
		}}}
}

// withV7Arguments adds the model-facing v7 arguments to the hub's v6 schema of
// one tool, before the broker's own per-company arguments are added.
func withV7Arguments(name string, schema map[string]any, collab, eligible bool) string {
	props := schemaProperties(schema)
	if props == nil {
		return ""
	}
	switch {
	case name == "read" && collab:
		props["view"] = map[string]any{"type": "string", "enum": []string{"inbox", "rooms", "room", "thread", "board"}, "description": "Visão v7: inbox, rooms, room (mensagens raiz), thread ou board (Tasks). Não consome o inbox."}
		props["id"] = str("Para view room: a room; para board: a room (opcional, sem ela todas); para view thread: " + v7Ref)
		props["next"], props["limit"] = v7Next, v7Limit
		if props["session_id"] != nil {
			schema["required"] = without(schema["required"], "session_id")
		}
		return " Com view ou next usa o Megamind v7 em uma empresa e pagina por `next`; sem eles, a leitura legada agregada."
	case name == "who" && collab:
		props["session_id"] = str(v7SessionID)
		props["room"] = str("Room (projeto) para filtrar (v7).")
		props["next"], props["limit"] = v7Next, v7Limit
		return " Com session_id, room, limit ou next usa o Megamind v7 em uma empresa e pagina por `next`."
	case name == "send":
		if props["request_id"] != nil {
			schema["required"] = without(schema["required"], "request_id")
			props["request_id"] = str("UUID de idempotência. Opcional: o broker gera um.")
		}
		if !eligible {
			return ""
		}
		props["v7"] = map[string]any{"type": "boolean", "description": "Use true para enviar via v7 mesmo com apenas to e body (exige o Duet conectado como dono nesta empresa)."}
		props["session_id"] = str("ID da sua sessão nesta empresa. Opcional em v7: por padrão usa a sessão do broker.")
		schema["required"] = without(schema["required"], "session_id")
		props["to"] = str("Destino: @handle, #canal, session:<id> ou device:<id> (aceita prefixo da empresa).")
		props["thread"] = str("Responder dentro da thread (v7). " + v7Ref)
		props["reply_to"] = str("Responder a uma mensagem recebida (v7, use o reply_ref do inbox). " + v7Ref)
		props["repo"] = str("Repositório (repo_key) da mensagem (v7).")
		props["parts"], props["refs"] = v7Parts, v7Refs
		schema["required"] = without(without(schema["required"], "to"), "body")
		return " Com v7=true, thread, reply_to tipado, repo, parts ou refs usa o envio estruturado v7; informe to, thread ou reply_to e body ou parts."
	}
	return ""
}

func without(raw any, key string) []any {
	out := []any{}
	switch list := raw.(type) {
	case []any:
		for _, v := range list {
			if v != key {
				out = append(out, v)
			}
		}
	case []string:
		for _, v := range list {
			if v != key {
				out = append(out, v)
			}
		}
	}
	return out
}

// v7Route reports whether a call uses the v7 contract.
func v7Route(name string, args map[string]any) bool {
	has := func(keys ...string) bool {
		for _, k := range keys {
			if _, ok := args[k]; ok {
				return true
			}
		}
		return false
	}
	switch name {
	case "task", "follow":
		return true
	case "read":
		return has("view", "next")
	case "who":
		return has("session_id", "room", "next", "limit")
	case "send":
		if has("v7", "thread", "parts", "refs", "repo", "include_user_request") {
			return true
		}
		reply, _ := args["reply_to"].(string)
		_, ref := splitID(reply, false)
		return typedID(ref)
	}
	return false
}

var v7Allowed = map[string][]string{
	"read":   {"session_id", "view", "id", "limit", "next", "empresa", "empresas"},
	"who":    {"session_id", "room", "limit", "next", "empresa", "empresas"},
	"send":   {"v7", "session_id", "request_id", "to", "thread", "reply_to", "repo", "body", "parts", "refs", "empresa"},
	"task":   {"session_id", "op", "room", "title", "body", "thread", "repo", "to", "id", "revision", "result", "refs", "bound_repo", "empresa"},
	"follow": {"kind", "id", "on", "empresa"},
}

var v7RefFields = []string{"session_id", "id", "room", "thread", "reply_to", "to", "next"}

// v7Target picks the one company of a v7 call and strips company prefixes
// from its references. Typed IDs (session:, direct:, ...) are not companies.
func v7Target(args map[string]any, companies []company) (*company, error) {
	selected := ""
	choose := func(id string) error {
		if findCompany(companies, id) == nil {
			return fmt.Errorf("Empresa %q não vinculada a este conector.", id)
		}
		if selected != "" && selected != id {
			return fmt.Errorf("A chamada indica empresas diferentes nos IDs ou nos parâmetros 'empresa'/'empresas'.")
		}
		selected = id
		return nil
	}
	if raw, ok := args["empresa"]; ok {
		id, _ := raw.(string)
		if err := choose(id); err != nil {
			return nil, err
		}
	}
	if raw, ok := args["empresas"]; ok {
		list, _ := raw.([]any)
		if len(list) != 1 {
			return nil, fmt.Errorf("Leituras v7 consultam uma empresa: informe 'empresas' com um único ID.")
		}
		id, _ := list[0].(string)
		if err := choose(id); err != nil {
			return nil, err
		}
	}
	delete(args, "empresa")
	delete(args, "empresas")
	if sessions, ok := args["session_id"].(map[string]any); ok {
		if selected == "" && len(sessions) == 1 {
			for id := range sessions {
				if err := choose(id); err != nil {
					return nil, err
				}
			}
		}
		value, _ := sessions[selected].(string)
		if value == "" {
			return nil, fmt.Errorf("Informe o session_id da empresa escolhida.")
		}
		args["session_id"] = value
	}
	for _, key := range v7RefFields {
		raw, ok := args[key].(string)
		if !ok {
			continue
		}
		prefix, value := splitID(raw, key == "to")
		if prefix == "" {
			continue
		}
		if err := choose(prefix); err != nil {
			return nil, err
		}
		args[key] = value
	}
	if selected == "" && len(companies) == 1 {
		selected = companies[0].ID
	}
	if c := findCompany(companies, selected); c != nil {
		return c, nil
	}
	return nil, fmt.Errorf("Megamind v7 atua em uma empresa: informe 'empresa' (ou 'empresas' com um ID) ou use IDs prefixados. Empresas vinculadas: %s.", strings.Join(companyIDs(companies), ", "))
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// v7Envelope validates the model-facing arguments and builds the hub call.
func v7Envelope(name string, args map[string]any) (callParams, error) {
	str := func(key string) string { s, _ := args[key].(string); return s }
	has := func(key string) bool { _, ok := args[key]; return ok }
	invalid := func(msg string) (callParams, error) {
		return callParams{}, fmt.Errorf("Argumentos v7 inválidos: %s", msg)
	}
	for key, v := range args {
		if s, ok := v.(string); ok && s == "" {
			return invalid("'" + key + "' vazio.")
		}
	}
	switch name {
	case "read":
		if !has("view") {
			args["view"] = "inbox"
		}
		view := str("view")
		if !slices.Contains([]string{"inbox", "rooms", "room", "thread", "board"}, view) {
			return invalid("view deve ser inbox, rooms, room, thread ou board.")
		}
		// board without id lists the Tasks of every room.
		if view != "board" && slices.Contains([]string{"room", "thread"}, view) != has("id") {
			return invalid("'id' é obrigatório para view room e thread, opcional para board e não se aplica a inbox e rooms.")
		}
		return callParams{"read", map[string]any{"v7": args}}, nil
	case "who":
		return callParams{"who", map[string]any{"v7": args}}, nil
	case "send":
		if has("v7") && args["v7"] != true {
			return invalid("'v7' deve ser true quando informado.")
		}
		delete(args, "v7")
		if !has("to") && !has("thread") && !has("reply_to") {
			return invalid("informe to, thread ou reply_to.")
		}
		if has("body") == has("parts") {
			return invalid("informe body ou parts (um deles).")
		}
		if !has("request_id") {
			args["request_id"] = newUUID()
		}
		return callParams{"send", map[string]any{"v7": args}}, nil
	case "task":
		need := map[string][]string{"open": {"room", "title", "body"}, "claim": {"id", "revision", "bound_repo"}, "drop": {"id", "revision"}, "handoff": {"id", "revision", "to"}, "done": {"id", "revision", "result"}}
		opt := map[string][]string{"open": {"thread", "repo", "to"}, "done": {"refs"}}
		op := str("op")
		required, ok := need[op]
		if !ok {
			return invalid("op deve ser open, claim, drop, handoff ou done.")
		}
		for key := range args {
			if key != "op" && key != "session_id" && !slices.Contains(required, key) && !slices.Contains(opt[op], key) {
				return invalid("'" + key + "' não se aplica a op=" + op + ".")
			}
		}
		for _, key := range required {
			if !has(key) {
				return invalid("op=" + op + " exige '" + key + "'.")
			}
		}
		return callParams{"reply", map[string]any{"v7": args}}, nil
	case "follow":
		kind := str("kind")
		on, isBool := args["on"].(bool)
		if !slices.Contains([]string{"room", "thread", "task"}, kind) || !has("id") || !isBool {
			return invalid("informe kind (room, thread ou task), id e on.")
		}
		return callParams{"hello", map[string]any{"follow": map[string]any{"kind": kind, "id": str("id"), "on": on}}}, nil
	}
	return callParams{}, fmt.Errorf("Ferramenta desconhecida.")
}

func (b *broker) v7Call(ctx context.Context, w http.ResponseWriter, id json.RawMessage, grant string, companies []company, p callParams) {
	fail := func(text string) { rpcResult(w, id, textResult(text, true)) }
	data, _ := json.Marshal(p.Arguments)
	args := map[string]any{}
	if decodeValue(data, &args) != nil || args == nil {
		args = map[string]any{}
	}
	if p.Name == "send" {
		if _, ok := args["include_user_request"]; ok {
			fail("include_user_request só está disponível no Pi, que copia o pedido do usuário; pelo conector, escreva o texto em body ou parts.")
			return
		}
	}
	for key := range args {
		if !slices.Contains(v7Allowed[p.Name], key) {
			fail(fmt.Sprintf("Argumento %q não se aplica à chamada v7 de %s.", key, p.Name))
			return
		}
	}
	c, err := v7Target(args, companies)
	if err != nil {
		fail(err.Error())
		return
	}
	need := featureCollab
	if p.Name == "send" {
		need = featureEligible
	}
	if features, ok := b.hubFeatures(ctx, grant, *c); ok && !slices.Contains(features, need) {
		fail(fmt.Sprintf("%s: o hub não habilitou o Megamind v7 (%s); %s v7 não está disponível nesta empresa. Em read, who e send, omita os argumentos v7 para usar a forma legada.", c.Label, need, p.Name))
		return
	}
	if p.Name != "follow" && args["session_id"] == nil {
		// The broker's own idle session, refreshed so the hub knows it.
		key := grant + "\x00" + c.ID
		if _, err := b.relay(ctx, grant, *c, "tools/call", helloParams(key)); err != nil {
			fail(err.Error())
			return
		}
		args["session_id"] = brokerSession(key)
	}
	call, err := v7Envelope(p.Name, args)
	if err != nil {
		fail(err.Error())
		return
	}
	if p.Name == "follow" {
		hello := helloParams(grant + "\x00" + c.ID)
		hello.Arguments["follow"] = call.Arguments["follow"]
		call = hello
	}
	reply, err := b.relay(ctx, grant, *c, "tools/call", call)
	if err != nil {
		fail(err.Error())
		return
	}
	if reply.Error != nil {
		rpcFailure(w, id, reply.Error)
		return
	}
	var result map[string]any
	if decodeValue(reply.Result, &result) != nil || result == nil {
		fail("O hub devolveu um resultado inválido.")
		return
	}
	if result["isError"] == true {
		problem, ok := readHubToolError(result, c.ID+": ")
		if !ok {
			fail(hubToolFailure)
			return
		}
		if problem.Code == "forbidden" && (p.Name == "send" || p.Name == "task") {
			problem.Message = "o hub recusou a operação v7: o Duet precisa estar conectado como dono nesta empresa (reconecte o conector Megamind e vincule a empresa), além das permissões da operação."
		}
		encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"code": problem.Code, "message": c.ID + ": " + problem.Message}, "empresa": c.tag()})
		fail(string(encoded))
		return
	}
	var payload any
	if blocks, _ := result["content"].([]any); len(blocks) > 0 {
		block, _ := blocks[0].(map[string]any)
		text, _ := block["text"].(string)
		if decodeValue([]byte(text), &payload) != nil {
			payload = nil
		}
	}
	out, ok := payload.(map[string]any)
	if !ok {
		fail("O hub devolveu um resultado inválido.")
		return
	}
	if p.Name == "follow" {
		out = map[string]any{"follow": out["follow"]}
	}
	next, _ := out["next"].(string)
	delete(out, "next")
	prefixIDs(out, c.ID)
	if next != "" {
		out["next"] = c.ID + ":" + next
	}
	out["empresa"] = c.tag()
	encoded, _ := json.Marshal(out)
	rpcResult(w, id, textResult(string(encoded), false))
}
