package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

const hubReadTimeout = 15 * time.Second

type companyTag struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func (c company) tag() companyTag { return companyTag{c.ID, c.Label} }

type warning struct {
	Empresa companyTag `json:"empresa"`
	Motivo  string     `json:"motivo"`
}
type dataBlock struct {
	Empresa companyTag `json:"empresa"`
	Dados   any        `json:"dados"`
}

type pagination struct {
	input, output string
	cursor        map[string]string
}

func paginationFor(p callParams, schema map[string]any, companies []company) (pagination, error) {
	props := schemaProperties(schema)
	page := pagination{}
	switch {
	case p.Name == "chat_read" || (p.Name == "read" && p.Arguments["with"] != nil && p.Arguments["with"] != "") || (props["cursor"] == nil && props["since"] != nil):
		page.input, page.output = "since", "next_cursor"
	case p.Name == "read":
		page.input, page.output = "cursor", "cursor"
	case p.Name == "projects_list" || props["cursor"] != nil:
		page.input, page.output = "cursor", "next_cursor"
	}
	if raw, ok := p.Arguments["cursor"]; ok {
		value, valid := raw.(string)
		if !valid || page.input == "" {
			return page, fmt.Errorf("Cursor composto inválido para esta ferramenta.")
		}
		if page.input == "since" {
			if _, ok := p.Arguments["since"]; ok {
				return page, fmt.Errorf("Informe 'cursor' ou 'since', não ambos.")
			}
		}
		if value != "" {
			data, err := base64.RawURLEncoding.DecodeString(value)
			var entries map[string]*string
			if err != nil || json.Unmarshal(data, &entries) != nil || len(entries) == 0 {
				return page, fmt.Errorf("Cursor composto inválido.")
			}
			page.cursor = make(map[string]string, len(entries))
			for id, v := range entries {
				if v == nil || findCompany(companies, id) == nil {
					return page, fmt.Errorf("Cursor composto contém empresa não vinculada ou posição inválida.")
				}
				page.cursor[id] = *v
			}
		}
	}
	return page, nil
}

func selectedCompanies(all []company, args map[string]any) ([]company, error) {
	if _, ok := args["empresa"]; ok {
		return nil, fmt.Errorf("Para filtrar leituras, use 'empresas' com uma lista de IDs.")
	}
	filter, ok := args["empresas"]
	if !ok {
		return all, nil
	}
	ids, ok := filter.([]any)
	if !ok || len(ids) == 0 {
		return nil, fmt.Errorf("'empresas' deve ser uma lista não vazia de IDs vinculados.")
	}
	chosen := map[string]bool{}
	for _, v := range ids {
		id, _ := v.(string)
		if findCompany(all, id) == nil {
			return nil, fmt.Errorf("Empresa %q não vinculada a este conector.", id)
		}
		chosen[id] = true
	}
	var selected []company
	for _, c := range all {
		if chosen[c.ID] {
			selected = append(selected, c)
		}
	}
	return selected, nil
}

func argumentsForHub(p callParams, schema map[string]any, c company, page pagination) (map[string]any, error) {
	// Nested arguments are copied too: each goroutine rewrites only its own data.
	data, err := json.Marshal(p.Arguments)
	if err != nil {
		return nil, err
	}
	args := map[string]any{}
	if err = decodeValue(data, &args); err != nil {
		return nil, err
	}
	if args == nil {
		args = map[string]any{}
	}
	delete(args, "empresas")
	if sessions, ok := args["session_id"].(map[string]any); ok {
		value, _ := sessions[c.ID].(string)
		if value == "" {
			return nil, fmt.Errorf("Não foi informado o ID da sessão de agente para esta empresa.")
		}
		args["session_id"] = value
	}
	if err := rewriteArgs(args, schema, func(raw string, address bool) (string, error) {
		prefix, value := splitID(raw, address)
		if prefix != "" && prefix != c.ID {
			return "", fmt.Errorf("O ID informado pertence a %s; indique um ID desta empresa ou filtre por 'empresas'.", prefix)
		}
		return value, nil
	}); err != nil {
		return nil, err
	}
	if with, ok := args["with"].(string); ok && p.Name == "read" && strings.HasPrefix(with, "session:") {
		// v6 read addresses a session by its bare ID.
		args["with"] = strings.TrimPrefix(with, "session:")
	}
	delete(args, "cursor")
	if page.cursor != nil {
		delete(args, page.input)
		if value := page.cursor[c.ID]; value != "" || page.output == "cursor" {
			args[page.input] = value
		}
	} else if page.output == "cursor" {
		// Do not auto-ack before the aggregate is delivered to the client.
		args[page.input] = ""
	} else if since, ok := args["since"].(string); ok {
		prefix, id := splitID(since, false)
		if prefix != "" && prefix != c.ID {
			return nil, fmt.Errorf("O marcador 'since' pertence a %s; use 'cursor' para paginar várias empresas.", prefix)
		}
		args["since"] = id
	}
	return args, nil
}

type hubRead struct {
	values      []any
	extras      []any
	problem     string
	retryCursor string
}

func (b *broker) readHub(ctx context.Context, grant string, c company, p callParams, schema map[string]any, page pagination) hubRead {
	out := hubRead{retryCursor: page.cursor[c.ID]}
	args, err := argumentsForHub(p, schema, c, page)
	if err != nil {
		out.problem = err.Error()
		return out
	}
	if value, ok := args[page.input].(string); ok {
		out.retryCursor = value
	}
	ctx, cancel := context.WithTimeout(ctx, hubReadTimeout)
	defer cancel()
	field := sessionArg(p.Name, schema)
	supplied := field != "" && args[field] != nil
	if field != "" && !supplied {
		session, err := b.brokerSessionIn(ctx, grant, c)
		if err != nil {
			out.problem = err.Error()
			return out
		}
		args[field] = session
	}
	includeHidden, _ := args["include_hidden"].(bool)
	delete(args, "include_hidden")
	if p.Name == "requests_list" {
		// Plain words for the two boxes; inbox by default.
		switch args["box"] {
		case nil, "received", "recebidos":
			args["box"] = "inbox"
		case "sent", "enviados":
			args["box"] = "outbox"
		}
	}
	reply, err := b.relay(ctx, grant, c, "tools/call", callParams{p.Name, args})
	if ctx.Err() != nil && err != errReconnect {
		out.problem = errHubTimeout.Error()
		return out
	}
	if err != nil {
		out.problem = err.Error()
		return out
	}
	if reply.Error != nil {
		out.problem = "O hub rejeitou a chamada."
		return out
	}
	var result map[string]any
	if decodeValue(reply.Result, &result) != nil || result == nil {
		out.problem = "O hub devolveu um resultado inválido."
		return out
	}
	if result["isError"] == true {
		out.problem = hubToolFailure
		prefix := c.ID + ": "
		if problem, ok := readHubToolError(result, prefix); ok {
			out.problem = prefix + problem.Code + " — " + problem.Message + sessionHint(problem.Code, supplied)
		}
		return out
	}
	defer func() {
		for _, value := range out.values {
			shapeRead(p.Name, value, includeHidden)
		}
	}()
	structured, hasStructured := result["structuredContent"]
	if hasStructured {
		out.values = append(out.values, structured)
	}
	if blocks, ok := result["content"].([]any); ok {
		for _, block := range blocks {
			obj, _ := block.(map[string]any)
			text, _ := obj["text"].(string)
			var value any
			if obj["type"] == "text" && decodeValue([]byte(text), &value) == nil {
				// MCP may duplicate structuredContent in a JSON text block clients can read.
				if !hasStructured || !sameJSON(value, structured) {
					out.values = append(out.values, value)
				}
			} else if obj["type"] == "text" {
				out.values = append(out.values, text)
			} else {
				prefixIDs(block, c.ID)
				out.extras = append(out.extras, block)
			}
		}
	}
	if len(out.values) == 0 && len(out.extras) == 0 {
		out.problem = "O hub não devolveu dados para esta consulta."
	}
	return out
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

type aggregation struct {
	lists    map[string][]any
	blocks   []dataBlock
	warnings []warning
	next     map[string]string
}

func (a *aggregation) merge(value any, c company, page pagination) {
	tag := c.tag()
	// Extract pagination before qualifying record IDs or removing lists.
	if obj, ok := value.(map[string]any); ok && page.output != "" {
		next, _ := obj[page.output].(string)
		if next == "" && page.output == "cursor" {
			next, _ = obj["next_cursor"].(string)
		}
		if _, supplied := obj[page.output]; page.input == "since" && !supplied {
			// The current chat/read conversation tools return ordered items but no next_cursor.
			if items, ok := obj["items"].([]any); ok && len(items) > 0 {
				last, _ := items[len(items)-1].(map[string]any)
				next, _ = last["id"].(string)
			}
		}
		if next != "" {
			a.next[c.ID] = next
		}
		delete(obj, page.output)
		if page.output == "cursor" {
			delete(obj, "next_cursor")
		}
	}
	prefixIDs(value, c.ID)
	add := func(key string, items []any) bool {
		if key == "avisos" || key == "blocos" || key == "cursor" || key == "next_cursor" {
			return false
		}
		if _, ok := a.lists[key]; !ok {
			a.lists[key] = []any{}
		}
		for _, item := range items {
			if obj, ok := item.(map[string]any); ok {
				obj["empresa"] = tag
				a.lists[key] = append(a.lists[key], obj)
			} else {
				a.lists[key] = append(a.lists[key], map[string]any{"empresa": tag, "valor": item})
			}
		}
		return true
	}
	switch v := value.(type) {
	case []any:
		add("items", v)
	case map[string]any:
		merged := false
		for key, item := range v {
			if list, ok := item.([]any); ok && add(key, list) {
				delete(v, key)
				merged = true
			}
		}
		if len(v) > 0 || !merged {
			a.blocks = append(a.blocks, dataBlock{tag, v})
		}
	default:
		a.blocks = append(a.blocks, dataBlock{tag, value})
	}
}

func (b *broker) aggregate(ctx context.Context, w http.ResponseWriter, id json.RawMessage, grant string, companies []company, p callParams, schema map[string]any) {
	selected, err := selectedCompanies(companies, p.Arguments)
	if err != nil {
		rpcResult(w, id, textResult(err.Error(), true))
		return
	}
	page, err := paginationFor(p, schema, companies)
	if err != nil {
		rpcResult(w, id, textResult(err.Error(), true))
		return
	}
	const width = maxGrantCalls
	a := aggregation{lists: map[string][]any{}, warnings: []warning{}, next: map[string]string{}}
	warningFor := func(c company, reason, cursor string) {
		a.warnings = append(a.warnings, warning{c.tag(), reason})
		if page.output != "" {
			a.next[c.ID] = cursor
		}
	}
	active := []company{}
	for _, c := range selected {
		if _, ok := page.cursor[c.ID]; page.cursor == nil || ok {
			active = append(active, c)
		}
	}
	bytesUsed := 0
	for i := 0; i < len(active); i += width {
		batch := active[i:min(i+width, len(active))]
		results := make([]chan hubRead, len(batch))
		for j, c := range batch {
			ch := make(chan hubRead, 1)
			results[j] = ch
			go func() { ch <- b.readHub(ctx, grant, c, p, schema, page) }()
		}
		for j, c := range batch {
			out := <-results[j]
			if out.problem != "" {
				warningFor(c, out.problem, out.retryCursor)
				continue
			}
			// Measure the transformed data before accepting this hub's contribution.
			piece := aggregation{lists: map[string][]any{}, next: map[string]string{}}
			for _, value := range out.values {
				piece.merge(value, c, page)
			}
			for _, extra := range out.extras {
				piece.blocks = append(piece.blocks, dataBlock{c.tag(), extra})
			}
			raw, _ := json.Marshal([]any{piece.lists, piece.blocks, piece.next})
			wirePiece, _ := json.Marshal(string(raw))
			if len(wirePiece) > aggregateMaxBytes-65536-bytesUsed {
				warningFor(c, "Limite de bytes da resposta agregada atingido.", out.retryCursor)
				continue
			}
			bytesUsed += len(wirePiece)
			for k, v := range piece.lists {
				if a.lists[k] == nil {
					a.lists[k] = []any{}
				}
				a.lists[k] = append(a.lists[k], v...)
			}
			a.blocks = append(a.blocks, piece.blocks...)
			for k, v := range piece.next {
				a.next[k] = v
			}
		}
	}
	result := map[string]any{"avisos": a.warnings}
	for k, v := range a.lists {
		result[k] = v
	}
	if len(a.blocks) > 0 {
		result["blocos"] = a.blocks
	}
	if page.output != "" && len(a.next) > 0 {
		data, _ := json.Marshal(a.next)
		result[page.output] = base64.RawURLEncoding.EncodeToString(data)
	}
	raw, _ := json.Marshal(result)
	response := textResult(string(raw), false)
	wire, _ := json.Marshal(response)
	if len(wire) > aggregateMaxBytes-len(id)-64 {
		warnings := []warning{}
		for _, c := range active {
			warnings = append(warnings, warning{c.tag(), "Limite de bytes da resposta agregada atingido; filtre por empresa ou reduza a página."})
		}
		data, _ := json.Marshal(map[string]any{"avisos": warnings})
		response = textResult(string(data), false)
	}
	rpcResult(w, id, response)
}

// shapeRead adjusts one hub read for the connector: projects_list hides the
// hidden projects unless asked, chat_read lists the newest message first (its
// cursor still continues with the messages that arrive later).
func shapeRead(name string, value any, includeHidden bool) {
	obj, _ := value.(map[string]any)
	items, _ := obj["items"].([]any)
	if obj == nil || items == nil {
		return
	}
	switch name {
	case "projects_list":
		if includeHidden {
			return
		}
		kept := []any{}
		for _, item := range items {
			if project, _ := item.(map[string]any); project == nil || project["hidden"] != true {
				kept = append(kept, item)
			}
		}
		obj["items"] = kept
	case "chat_read":
		if next, _ := obj["next_cursor"].(string); next == "" && len(items) > 0 {
			if last, _ := items[len(items)-1].(map[string]any); last != nil {
				if id, _ := last["id"].(string); id != "" {
					obj["next_cursor"] = id
				}
			}
		}
		slices.Reverse(items)
	}
}
