package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
)

// The owner's spaces on their computers, in the personal area: the spaces
// of the Megamind Desktop, the ones only the owner sees ("Só eu") and the
// ones linked to a company Space. The site queues a device command; mm hands
// it to the Desktop, where the spaces live. Company Spaces themselves (the
// shared rooms) are the hub tools spaces/space_create/space_rename/space_delete.

var accountSpaceTools = map[string]bool{"pessoal_spaces": true, "pessoal_space_criar": true, "pessoal_space_renomear": true, "pessoal_space_apagar": true, "pessoal_space_visibilidade": true}

func init() {
	for name := range accountSpaceTools {
		accountTools[name] = true
	}
}

func accountSpaceSchemas() []map[string]any {
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	device := str("Computador (de pessoal_sessoes ou pessoal_spaces); opcional com um só online.")
	space := str("ID do space (de pessoal_spaces).")
	name := map[string]any{"type": "string", "minLength": 1, "maxLength": 100, "description": "Nome do space (uma linha)."}
	visibility := map[string]any{"type": "string", "enum": []string{"so_eu", "empresa"}, "description": "so_eu: só no Desktop do dono. empresa: também um Space compartilhado na empresa (informe empresa e projeto)."}
	company := str("Empresa do Space compartilhado (slug, ex.: arca ou omni).")
	project := str("Projeto da empresa (de list_projects).")
	branch := str("Branch do Space compartilhado; padrão main.")
	tool := func(name, title, desc string, read, destructive bool, schema map[string]any) map[string]any {
		return map[string]any{"name": name, "title": title, "description": desc, "inputSchema": schema,
			"annotations": map[string]any{"title": title, "readOnlyHint": read, "destructiveHint": destructive, "openWorldHint": true}}
	}
	return []map[string]any{
		tool("pessoal_spaces", "Spaces do dono", "Liste os spaces do Megamind Desktop do dono em cada computador online: os só dele e os ligados a um Space de empresa (visibilidade, empresa, projeto, pasta, abas). Para os Spaces compartilhados das empresas, use spaces.", true, false,
			obj(map[string]any{"device": device})),
		tool("pessoal_space_criar", "Criar space", "Crie um space no Megamind Desktop do dono, numa pasta (padrão: a pasta do projeto, ou a home). Com visibilidade empresa, cria também o Space compartilhado na empresa e liga os dois.", false, false,
			obj(map[string]any{"name": name, "folder": str("Pasta absoluta no computador; opcional."), "visibilidade": visibility, "empresa": company, "projeto": project, "branch": branch, "device": device}, "name")),
		tool("pessoal_space_renomear", "Renomear space", "Renomeie um space do Desktop do dono; se estiver ligado a um Space de empresa do dono, renomeia lá também.", false, false,
			obj(map[string]any{"space": space, "name": name, "device": device}, "space", "name")),
		tool("pessoal_space_apagar", "Apagar space", "Feche e apague um space do Desktop do dono e encerre os terminais dele. Um Space de empresa ligado continua na empresa (apague com space_delete).", false, true,
			obj(map[string]any{"space": space, "device": device}, "space")),
		tool("pessoal_space_visibilidade", "Visibilidade do space", "Mude quem vê um space do Desktop: empresa cria o Space compartilhado na empresa e liga; so_eu desliga e apaga o Space compartilhado (só se o dono o criou).", false, true,
			obj(map[string]any{"space": space, "visibilidade": visibility, "empresa": company, "projeto": project, "branch": branch, "device": device}, "space", "visibilidade")),
	}
}

var spaceMessages = map[string]string{
	"no_desktop":          "Abra o Megamind Desktop atualizado nesse computador: os spaces vivem nele.",
	"unsupported":         "Atualize o Megamind (mm) nesse computador para gerenciar spaces pelo conector.",
	"unknown_space":       "Space não encontrado. Use pessoal_spaces.",
	"remote_space":        "Esse space é de outra máquina ligada ao Desktop; gerencie-o no computador dela.",
	"account_changed":     "O Desktop está com outra conta Megamind aberta.",
	"signed_out":          "O Megamind desse computador não está conectado à conta.",
	"not_shared":          "Esse space não está ligado a um Space de empresa.",
	"already_shared":      "Esse space já está ligado a um Space de empresa.",
	"sharing_unavailable": "Não foi possível criar ou apagar o Space na empresa agora (hub sem Spaces ou fora do ar).",
	"not_owner":           "O Space da empresa ligado a esse space é de outra pessoa.",
	"unknown_project":     "Projeto não encontrado nessa empresa. Use list_projects.",
	"cwd_invalid":         "Pasta inválida ou inexistente.",
	"timeout":             "O Desktop não confirmou a operação a tempo; confira com pessoal_spaces.",
	"invalid_request":     "Argumentos inválidos: confira nome (uma linha, até 100), space, visibilidade (so_eu ou empresa, com empresa e projeto).",
}

type spaceArgs struct {
	Device     string `json:"device"`
	Space      string `json:"space"`
	Name       string `json:"name"`
	Folder     string `json:"folder"`
	Visibility string `json:"visibilidade"`
	Company    string `json:"empresa"`
	Project    string `json:"projeto"`
	Branch     string `json:"branch"`
}

type personalCommandOut struct {
	ID     string          `json:"id"`
	State  string          `json:"state"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

// spaceCommand queues one device command and returns its result, or the
// message for the owner.
func (b *broker) spaceCommand(ctx context.Context, grant, device, kind string, args map[string]any) (json.RawMessage, string) {
	cmd := map[string]any{"kind": kind, "args": args}
	if device != "" {
		cmd["device"] = device
	}
	var out personalCommandOut
	if err := b.siteCall(ctx, grant, http.MethodPost, "/api/me/personal/commands?wait=25", cmd, &out); err != nil {
		var se *siteError
		switch {
		case errors.As(err, &se) && se.Code == "invalid_request":
			return nil, "A área pessoal ainda não aceita comandos de spaces."
		case errors.As(err, &se) && accountMessages[se.Code] != "":
			return nil, accountMessages[se.Code]
		case errors.Is(err, context.DeadlineExceeded):
			return nil, "A área pessoal não respondeu a tempo."
		}
		log.Printf("personal space call failed: %v", err)
		return nil, "A área pessoal está indisponível agora."
	}
	switch out.State {
	case "done":
		return out.Result, ""
	case "failed":
		if text := spaceMessages[out.Error]; text != "" {
			return nil, text
		}
		if text := commandMessages[out.Error]; text != "" {
			return nil, text
		}
		return nil, "O computador não conseguiu executar (" + out.Error + ")."
	case "expired":
		return nil, "O computador não respondeu (Megamind fechado ou sem rede)."
	}
	return nil, "Ainda em execução no computador; confira com pessoal_spaces."
}

func (b *broker) accountSpaceCall(ctx context.Context, w http.ResponseWriter, id json.RawMessage, grant string, p callParams) {
	fail := func(text string) { rpcResult(w, id, textResult(text, true)) }
	var a spaceArgs
	if len(p.Arguments) > 0 {
		raw, _ := json.Marshal(p.Arguments)
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&a) != nil {
			fail(spaceMessages["invalid_request"])
			return
		}
	}
	visibility := map[string]string{"": "", "so_eu": "only_me", "empresa": "company"}
	v, ok := visibility[a.Visibility]
	if !ok {
		fail(spaceMessages["invalid_request"])
		return
	}
	if p.Name == "pessoal_spaces" {
		b.listPersonalSpaces(ctx, w, id, grant, a.Device)
		return
	}
	args := map[string]any{}
	set := func(k, v string) {
		if v != "" {
			args[k] = v
		}
	}
	switch p.Name {
	case "pessoal_space_criar":
		args["op"] = "create"
		set("name", a.Name)
		set("folder", a.Folder)
		set("visibility", v)
		set("company", a.Company)
		set("project", a.Project)
		set("branch", a.Branch)
	case "pessoal_space_renomear":
		args["op"] = "rename"
		set("space", a.Space)
		set("name", a.Name)
	case "pessoal_space_apagar":
		args["op"] = "delete"
		set("space", a.Space)
	case "pessoal_space_visibilidade":
		args["op"] = "visibility"
		set("space", a.Space)
		set("visibility", v)
		set("company", a.Company)
		set("project", a.Project)
		set("branch", a.Branch)
	}
	raw, text := b.spaceCommand(ctx, grant, a.Device, "space", args)
	if text != "" {
		fail(text)
		return
	}
	var result any
	_ = json.Unmarshal(raw, &result)
	rpcResult(w, id, structuredResult(result))
}

// listPersonalSpaces asks every online computer (or the one named) for its
// spaces, in parallel.
func (b *broker) listPersonalSpaces(ctx context.Context, w http.ResponseWriter, id json.RawMessage, grant, only string) {
	var area struct {
		Devices []struct {
			ID     string `json:"device"`
			Label  string `json:"label"`
			Online bool   `json:"online"`
		} `json:"devices"`
	}
	if err := b.siteCall(ctx, grant, http.MethodGet, "/api/me/personal", nil, &area); err != nil {
		var se *siteError
		if errors.As(err, &se) && accountMessages[se.Code] != "" {
			rpcResult(w, id, textResult(accountMessages[se.Code], true))
			return
		}
		rpcResult(w, id, textResult("A área pessoal está indisponível agora.", true))
		return
	}
	type deviceSpaces struct {
		Device string `json:"device"`
		Label  string `json:"label"`
		Spaces []any  `json:"spaces"`
		Aviso  string `json:"aviso,omitempty"`
	}
	out := []*deviceSpaces{}
	for _, d := range area.Devices {
		if (only == "" && d.Online) || d.ID == only {
			out = append(out, &deviceSpaces{Device: d.ID, Label: d.Label, Spaces: []any{}})
		}
	}
	if len(out) == 0 {
		text := "Nenhum computador online (abra o Megamind)."
		if only != "" {
			text = accountMessages["unknown_device"]
		}
		rpcResult(w, id, textResult(text, true))
		return
	}
	var wg sync.WaitGroup
	for _, d := range out {
		wg.Go(func() {
			raw, text := b.spaceCommand(ctx, grant, d.Device, "spaces", map[string]any{})
			if text != "" {
				d.Aviso = text
				return
			}
			var r struct {
				Spaces []any `json:"spaces"`
			}
			if json.Unmarshal(raw, &r) == nil && r.Spaces != nil {
				d.Spaces = r.Spaces
			}
		})
	}
	wg.Wait()
	rpcResult(w, id, structuredResult(map[string]any{"computadores": out}))
}
