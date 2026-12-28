package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"megamind/node/internal/api"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/setup"
)

// mm integrations: everything Megamind connects on this computer, in one
// table. The Desktop mirrors it through --json (contract v1 in
// docs/integrations-cli.md) and runs connect/disconnect; it has no logic of
// its own.
//
//	mm integrations [--json]
//	mm integrations connect <name> [--json] [--no-wait]
//	mm integrations disconnect <name> [--json]
const integrationsUsage = "usage: mm integrations [connect|disconnect NAME] [--json] [--no-wait]\n  NAME: agents (agents@SERVER with several servers; or duet, or the name of a connected agent), claude-code, codex, gemini, antigravity, muse, pi"

const integrationsVersion = 1

// integrationItem is one row of the list (contract v1).
type integrationItem struct {
	Name    string   `json:"name"`
	Title   string   `json:"title"`
	State   string   `json:"state"` // connected, partial, not_connected, pending, unavailable, error
	Summary string   `json:"summary"`
	Details []string `json:"details"`
	Actions []string `json:"actions"`
	URL     string   `json:"url,omitempty"`
}

type integrationList struct {
	Version int `json:"version"`
	// Account is the Megamind account (docs/conta.md); absent only when mm
	// cannot read its own state.
	Account      *accountBlock     `json:"account,omitempty"`
	Integrations []integrationItem `json:"integrations"`
}

// integrationResult answers connect and disconnect (contract v1).
type integrationResult struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message"`
}

// An executable identifies an MCP client installed by setup. The other
// rows are personal agents (possibly many rows) and Pi (self-configuring).
type integration struct {
	name, title, bin string
}

func integrationTable() []integration {
	return []integration{
		{name: "agents"},
		{"claude-code", "Claude Code", "claude"},
		{"codex", "Codex", "codex"},
		{"gemini", "Gemini CLI", "gemini"},
		{"antigravity", "Antigravity", "antigravity"},
		{"muse", "Muse Code", "muse"},
		{name: "pi"},
	}
}

type connectOptions struct {
	wait bool
	out  io.Writer // progress while waiting (terminal only)
}

type integrationEnv struct {
	layout  paths.Layout
	setup   setup.Options
	err     error         // setup options could not be built
	account *accountBlock // nil: unknown
}

func (it integration) items(env *integrationEnv) []integrationItem {
	switch {
	case it.bin != "":
		return []integrationItem{it.status(env)}
	case it.name == "agents":
		return agentItems(agentList(env))
	case it.name == "pi":
		return []integrationItem{piItem(env)}
	default:
		return namedAgentItems(env, it.name)
	}
}

// A name outside the table may be a personal agent. Return nil only
// for an unknown name; even a disconnected agent-ID row is addressable.
func namedAgentItems(env *integrationEnv, name string) []integrationItem {
	if strings.HasPrefix(name, "agents@") {
		return agentItems(agentsAt(env, name))[:1]
	}
	list, err := agentList(env)
	found, ambiguous := agentsNamed(allAgents(list), name)
	if len(found) > 0 {
		items := make([]integrationItem, len(found))
		for i, a := range found {
			items[i] = agentItem(a)
		}
		return items
	}
	if name != "duet" && !strings.HasPrefix(name, agentPrefix) && ambiguous == nil {
		return nil
	}
	item := agentItems(list, err)[0]
	item.Name, item.Title = name, name
	if name == "duet" {
		item.Title = "Duet"
	}
	if err == nil {
		item.State, item.Summary = "not_connected", "Não conectado."
	}
	return []integrationItem{item}
}

func integrations(layout paths.Layout, args []string, out io.Writer) error {
	verb, name := "list", ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		if args[0] == "connect" || args[0] == "disconnect" {
			verb, args = args[0], args[1:]
			if len(args) == 0 || strings.HasPrefix(args[0], "-") {
				return errors.New(integrationsUsage)
			}
		}
		// Also accepts mm integrations <name> [--install|--renew] (0.3).
		name, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("integrations", flag.ContinueOnError)
	fs.SetOutput(out)
	asJSON := fs.Bool("json", false, "machine-readable output (contract v1)")
	noWait := fs.Bool("no-wait", false, "connect agents: do not wait for the connection")
	install := fs.Bool("install", false, "same as connect (older form)")
	renew := fs.Bool("renew", false, "same as connect duet (older form)")
	if err := fs.Parse(args); err != nil {
		return flagError(err)
	}
	if fs.NArg() != 0 {
		return errors.New(integrationsUsage)
	}
	if *install || *renew {
		if verb != "list" || name == "" || *renew && name != "duet" || *install && (name == "duet" || name == "agents") {
			return errors.New(integrationsUsage)
		}
		verb = "connect"
	}
	var account *accountBlock
	if a, err := readAccount(layout); err == nil {
		account = &a
	}
	env := newIntegrationEnv(layout, account)
	table := integrationTable()
	it := integration{name: name}
	for _, entry := range table {
		if entry.name == name {
			it = entry
			break
		}
	}
	// A connector or explicit agent ID is known even if disconnected.
	// Free-form names need a lookup before an action can be attempted.
	connector := name == "agents" || name == "duet" || strings.HasPrefix(name, "agents@")
	known := it.bin != "" || connector || (verb == "disconnect" && strings.HasPrefix(name, agentPrefix))
	var items []integrationItem
	switch {
	case verb == "list" && name == "":
		items = listIntegrations(env, table)
	case verb == "list" || !known:
		items = it.items(env)
		if items == nil {
			return fmt.Errorf("unknown integration %q\n%s", name, integrationsUsage)
		}
	}
	if verb == "list" {
		if *asJSON {
			return writeJSON(out, integrationList{Version: integrationsVersion, Account: account, Integrations: items})
		}
		if name == "" && account != nil {
			line := account.Summary
			if account.Next != "" && account.State != "connected" {
				line += " Próximo: " + account.Next
			}
			fmt.Fprintln(out, line)
			fmt.Fprintln(out)
		}
		printIntegrations(out, items, name == "")
		return nil
	}
	var item integrationItem
	var msg string
	var err error
	switch {
	case it.bin != "":
		item, msg, err = it.configure(env, verb)
	case verb == "disconnect" && name != "pi":
		item, msg, err = agentDisconnect(env, name)
	case connector:
		item, msg, err = agentConnect(env, name, connectOptions{wait: !*asJSON && !*noWait, out: out})
	default:
		item = items[0]
		msg = "Nada a fazer: " + lowerFirst(item.Summary)
	}
	state := item.State
	if err != nil {
		state, msg = "error", err.Error()
	}
	if *asJSON {
		if werr := writeJSON(out, integrationResult{Version: integrationsVersion, Name: name, State: state, Message: msg}); werr != nil {
			return werr
		}
		return err
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(out, msg)
	return nil
}

func newIntegrationEnv(layout paths.Layout, account *accountBlock) *integrationEnv {
	env := &integrationEnv{layout: layout, account: account}
	env.setup, env.err = clientSetup(layout)
	return env
}

// listIntegrations reads every state at once: the agents ask the server.
func listIntegrations(env *integrationEnv, table []integration) []integrationItem {
	items := make([][]integrationItem, len(table))
	var wg sync.WaitGroup
	for i, it := range table {
		wg.Go(func() { items[i] = it.items(env) })
	}
	wg.Wait()
	return slices.Concat(items...)
}

var stateWords = map[string]string{
	"connected": "conectado", "partial": "incompleto", "not_connected": "não conectado",
	"pending": "aguardando", "unavailable": "indisponível", "error": "erro",
}

func printIntegrations(out io.Writer, items []integrationItem, all bool) {
	if all {
		fmt.Fprintln(out, "Integrações do Megamind neste computador")
		fmt.Fprintln(out)
	}
	for _, it := range items {
		name := it.Name
		if strings.HasPrefix(name, agentPrefix) {
			fmt.Fprintf(out, "  %-12s %-14s %s: %s\n", "", stateWords[it.State], it.Title, lowerFirst(it.Summary))
			it.Details = append(it.Details, "desconectar: mm integrations disconnect "+name)
		} else {
			fmt.Fprintf(out, "  %-12s %-14s %s\n", name, stateWords[it.State], it.Summary)
		}
		for _, d := range it.Details {
			fmt.Fprintf(out, "  %-12s %-14s   %s\n", "", "", d)
		}
		if it.URL != "" {
			fmt.Fprintf(out, "  %-12s %-14s   endereço do conector: %s\n", "", "", it.URL)
		}
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Conectar: mm integrations connect NOME · Desconectar: mm integrations disconnect NOME")
}

func lowerFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToLower(r)) + s[n:]
}

// ---- MCP clients (mm as an MCP server + delivery hooks) ----

func (c integration) installed(o setup.Options) bool {
	if _, err := exec.LookPath(c.bin); err == nil {
		return true
	}
	var dirs []string
	switch c.name {
	case "claude-code":
		dirs = []string{filepath.Join(o.Home, ".claude")}
	case "codex":
		dirs = []string{cmp.Or(o.CodexHome, filepath.Join(o.Home, ".codex"))}
	case "gemini":
		dirs = []string{filepath.Join(o.Home, ".gemini")}
	case "antigravity":
		dirs = []string{filepath.Join(o.Home, ".gemini", "antigravity"), "/Applications/Antigravity.app"}
	case "muse":
		dir := cmp.Or(o.MuseConfig, filepath.Join(o.Home, ".config", "muse"))
		dirs = []string{dir, "/Applications/Muse Code.app", "/Applications/Muse.app"}
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); err == nil {
			return true
		}
	}
	return false
}

func (c integration) status(env *integrationEnv) integrationItem {
	it := integrationItem{Name: c.name, Title: c.title, Details: []string{}, Actions: []string{}}
	if env.err != nil {
		it.State, it.Summary = "error", "Não foi possível localizar o mm: "+env.err.Error()
		return it
	}
	results, err := env.setup.Run(c.name, true)
	allNew, unchanged := true, true
	for _, r := range results {
		it.Details = append(it.Details, tildePath(r.File, env.setup.Home))
		allNew = allNew && r.Action == "created"
		unchanged = unchanged && r.Action == "unchanged"
	}
	it.Details = slices.Compact(it.Details)
	switch {
	case err != nil:
		it.State, it.Summary = "error", "Configuração ilegível; nada foi alterado. Corrija o arquivo e tente de novo."
	case unchanged:
		it.Actions = []string{"disconnect"}
		it.State, it.Summary = "connected", "Conectado: o mm é servidor MCP e entrega as mensagens nas sessões."
	case allNew && !c.installed(env.setup):
		it.State, it.Summary = "unavailable", "Não encontrado neste computador."
	case allNew:
		it.Actions = []string{"connect"}
		it.State, it.Summary = "not_connected", "Não conectado."
	default:
		it.Actions = []string{"connect", "disconnect"}
		it.State, it.Summary = "partial", "Configuração incompleta ou de outro mm; conectar corrige."
	}
	return it
}

func (c integration) configure(env *integrationEnv, verb string) (integrationItem, string, error) {
	if env.err != nil {
		return integrationItem{}, "", env.err
	}
	if verb == "connect" {
		if before := c.status(env); before.State == "connected" {
			return before, "Já conectado.", nil
		}
		if _, err := env.setup.Run(c.name, false); err != nil {
			return integrationItem{}, "", err
		}
		return c.status(env), fmt.Sprintf("Conectado. Abra uma sessão nova do %s para carregar o Megamind.", c.title), nil
	}
	results, err := env.setup.Remove(c.name)
	if err != nil {
		return integrationItem{}, "", err
	}
	msg := "Já estava desconectado."
	if slices.ContainsFunc(results, func(r setup.Result) bool { return r.Action == "removed" }) {
		msg = fmt.Sprintf("Desconectado: o Megamind saiu da configuração do %s (cópia de segurança ao lado de cada arquivo).", c.title)
	}
	return c.status(env), msg, nil
}

func clientSetup(layout paths.Layout) (setup.Options, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return setup.Options{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return setup.Options{}, err
	}
	if exe, err = filepath.Abs(exe); err != nil {
		return setup.Options{}, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	opt := setup.Options{Home: home, Command: exe, CodexHome: os.Getenv("CODEX_HOME"), Hooks: true, APIFile: layout.APIFile()}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		opt.MuseConfig = filepath.Join(xdg, "muse")
	}
	return opt, nil
}

func tildePath(p, home string) string {
	if home != "" && strings.HasPrefix(p, home+string(filepath.Separator)) {
		return "~" + p[len(home):]
	}
	return p
}

// ---- Pi (the Agent): finds mm through api.json, nothing to configure ----

func piItem(env *integrationEnv) integrationItem {
	it := integrationItem{Name: "pi", Title: "Pi (Agent)", Details: []string{}, Actions: []string{}}
	_, errAgent := exec.LookPath("agent")
	_, errPi := exec.LookPath("pi")
	switch features, err := setupProbe(env.layout.APIFile()); {
	case errAgent != nil && errPi != nil:
		it.State, it.Summary = "unavailable", "Não encontrado neste computador."
	case err != nil:
		it.State, it.Summary = "unavailable", "O mm está parado; o Agent conecta sozinho quando ele voltar (mm doctor)."
	default:
		it.State, it.Summary = "connected", "Conectado: o Agent encontra o mm sozinho."
		if len(features) > 0 {
			it.Details = append(it.Details, "recursos: "+strings.Join(features, ", "))
		}
	}
	return it
}

// ---- Personal agents: assistants that use Megamind as the person ----

const agentWait = 10 * time.Minute

var (
	errDaemonOff = errors.New("o mm está parado (mm doctor mostra o que fazer)")
	errDaemonOld = errors.New("o serviço do mm ainda roda a versão anterior: rode mm stop (ele volta sozinho, atualizado)")
	// errSignedOut: agents belong to the account; without it mm cannot ask.
	errSignedOut = errors.New("entre na conta Megamind: rode mm login")
)

func agentCall(env *integrationEnv, method, path string, out any) error {
	if !accountSignedIn(env.account) {
		return errSignedOut
	}
	c, err := api.Dial(env.layout)
	if err != nil {
		return errDaemonOff
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	err = c.Do(ctx, method, "/v1/integrations/agents"+path, nil, out)
	if apiErr, ok := errors.AsType[*api.Error](err); path == "" && ok && apiErr.Status == http.StatusNotFound {
		return errDaemonOld
	}
	return err
}

func agentList(env *integrationEnv) (list remote.AgentList, err error) {
	err = agentCall(env, http.MethodGet, "", &list)
	return
}

const agentPrefix = "agent-" // an ID may begin with a dash

// agentRow is the name of an agent's row. Two servers may use the same ID, so
// with several the name says which.
func agentRow(a remote.Agent) string {
	if a.Server == "" {
		return agentPrefix + a.ID
	}
	return agentPrefix + a.ID + "@" + serverHost(a.Server)
}

// serverLists are the lists of every server. With several, each agent says its own.
func serverLists(list remote.AgentList) []remote.AgentList {
	if len(list.Others) == 0 {
		return []remote.AgentList{list}
	}
	lists := append([]remote.AgentList{list}, list.Others...)
	for i := range lists {
		lists[i].Others, lists[i].Agents = nil, slices.Clone(lists[i].Agents)
		for j := range lists[i].Agents {
			lists[i].Agents[j].Server = lists[i].Site
		}
	}
	return lists
}

func allAgents(list remote.AgentList) (out []remote.Agent) {
	for _, l := range serverLists(list) {
		out = append(out, l.Agents...)
	}
	return
}

// agentsAt is the list of one server, for "agents@<server>"; any other name
// is the first one.
func agentsAt(env *integrationEnv, name string) (remote.AgentList, error) {
	list, err := agentList(env)
	host, named := strings.CutPrefix(name, "agents@")
	if err != nil || !named {
		return list, err
	}
	for _, l := range serverLists(list) {
		if serverHost(l.Site) == host {
			if l.Error != "" {
				err = errors.New(l.Error)
			}
			return l, err
		}
	}
	return remote.AgentList{}, fmt.Errorf("sua conta não usa o servidor %s", host)
}

// agentItems is the row to connect an agent, and one for each connected one;
// with several servers, that for each of them.
func agentItems(list remote.AgentList, err error) (items []integrationItem) {
	if len(list.Others) == 0 {
		return agentItemsAt(list, err)
	}
	for i, l := range serverLists(list) {
		var err error
		if l.Error != "" {
			err = errors.New(l.Error)
		}
		rows := agentItemsAt(l, err)
		host := serverHost(l.Site)
		rows[0].Title += " em " + host
		if i > 0 {
			rows[0].Name += "@" + host
		}
		items = append(items, rows...)
	}
	return items
}

func agentItemsAt(list remote.AgentList, err error) []integrationItem {
	head := integrationItem{Name: "agents", Title: "Agentes pessoais", Details: []string{}, URL: list.Address, State: "not_connected",
		Summary: "Nenhum conectado. Seus assistentes (como o Duet do Claude) usam o Megamind como você.", Actions: []string{"connect"}}
	if err != nil {
		head.State, head.Actions, head.Summary = "unavailable", []string{}, "Não foi possível consultar: "+err.Error()+"."
		if errors.Is(err, errSignedOut) {
			head.Summary = "Entre na conta Megamind para ver e conectar seus agentes: rode mm login."
		}
		return []integrationItem{head}
	}
	items := []integrationItem{head}
	names := []string{}
	for _, a := range list.Agents {
		names = append(names, a.Name)
		items = append(items, agentItem(a))
	}
	if len(names) > 0 {
		items[0].State, items[0].Summary = "connected", fmt.Sprintf("%d conectado(s): %s.", len(names), joinPT(names))
	}
	return items
}

func agentItem(a remote.Agent) integrationItem {
	where := cmp.Or(a.Domain, "um programa em um computador seu")
	reach := slices.Clone(a.Companies)
	if a.Personal {
		reach = append(reach, "suas sessões pessoais")
	}
	for _, m := range a.Machines {
		reach = append(reach, map[string]string{"vms": "máquinas das empresas", "mac": "seu Mac", "whatsapp": "seu WhatsApp"}[m])
	}
	it := integrationItem{Name: agentRow(a), Title: a.Name, State: "connected", Summary: "Age como você em " + joinPT(reach) + ".", Actions: []string{"disconnect"},
		Details: []string{"Quem recebe o acesso: " + where + " (o nome é o que o agente informou)", "Conectado em " + localDay(a.Connected) + " · usado por último: " + localDay(a.Used)}}
	if len(reach) == 0 {
		it.State, it.Summary = "partial", "Conectado, mas não alcança nada agora."
	}
	return it
}

func localDay(v string) string {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return "nunca"
	}
	return t.Local().Format("02/01/2006 15:04")
}

func joinPT(list []string) string {
	if len(list) <= 1 {
		return strings.Join(list, "")
	}
	return strings.Join(list[:len(list)-1], ", ") + " e " + list[len(list)-1]
}

// agentsNamed finds what a person means by name: the row's name or ID, another
// name the server knows (duet), or the agent's own name when only one has it.
func agentsNamed(list []remote.Agent, name string) ([]remote.Agent, error) {
	id := strings.TrimPrefix(name, agentPrefix)
	var known, named []remote.Agent
	for _, a := range list {
		switch {
		case a.Server == "" && a.ID == id, a.Server != "" && agentRow(a) == name:
			return []remote.Agent{a}, nil
		case a.Alias != "" && strings.EqualFold(a.Alias, name):
			known = append(known, a)
		case strings.EqualFold(a.Name, name):
			named = append(named, a)
		}
	}
	if len(known) > 0 {
		return known, nil
	}
	if len(named) > 1 {
		rows := []string{}
		for _, a := range named {
			rows = append(rows, agentRow(a))
		}
		return nil, fmt.Errorf("mais de um agente se chama %q; use um destes: %s", name, strings.Join(rows, ", "))
	}
	return named, nil
}

func agentDisconnect(env *integrationEnv, name string) (integrationItem, string, error) {
	none := integrationItem{Name: name, Title: name, State: "not_connected", Summary: "Não conectado.", Details: []string{}, Actions: []string{}}
	list, err := agentList(env)
	if err != nil {
		return none, "", err
	}
	found, err := agentsNamed(allAgents(list), name)
	if err != nil {
		return none, "", err
	}
	if len(found) == 0 {
		return none, "Já estava desconectado.", nil
	}
	names := []string{}
	for _, a := range found {
		if err := agentCall(env, http.MethodDelete, "/"+url.PathEscape(a.ID)+"?"+url.Values{"server": {a.Server}}.Encode(), nil); err != nil {
			return none, "", fmt.Errorf("não foi possível desconectar %s: %w", a.Name, err)
		}
		names = append(names, a.Name)
	}
	return none, "Desconectado: " + joinPT(names) + " não age mais como você. Os outros agentes continuam.", nil
}

// agentConnect helps to add the address to an agent. The Duet is an app on this
// computer that mm can open; any other is opened by the person.
func agentConnect(env *integrationEnv, name string, opt connectOptions) (integrationItem, string, error) {
	list, err := agentsAt(env, name)
	item := agentItems(list, err)[0]
	if err != nil {
		return item, "", err
	}
	if name == "duet" {
		if found, _ := agentsNamed(allAgents(list), name); len(found) > 0 {
			item = agentItem(found[0])
			return item, "Já conectado: " + lowerFirst(item.Summary), nil
		}
	}
	var steps strings.Builder
	if copyToClipboard(item.URL) == nil {
		steps.WriteString("Endereço do conector copiado. ")
	}
	if name == "duet" && openDuet() != nil {
		steps.WriteString("Abra o Claude Duet. ")
	}
	steps.WriteString("No agente, adicione um conector MCP (no Claude: Settings > Connectors > Add custom connector) com o nome Megamind e o endereço " + item.URL + ". ")
	steps.WriteString("O navegador abre o Megamind: confira quem pede, escolha o que ele alcança e conecte.")
	if !opt.wait {
		item.State = "pending"
		return item, steps.String(), nil
	}
	fmt.Fprintln(opt.out, steps.String())
	fmt.Fprintln(opt.out, "Esperando a conexão aparecer (Ctrl-C para parar de esperar)...")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, agentWait)
	defer cancel()
	seen := map[string]bool{}
	for _, a := range list.Agents {
		seen[a.ID] = true
	}
	for {
		select {
		case <-ctx.Done():
			return item, "Nenhum agente novo ainda. Termine no agente e confira com mm integrations.", nil
		case <-time.After(3 * time.Second):
		}
		list, err := agentsAt(env, name)
		if err != nil {
			continue
		}
		for _, a := range list.Agents {
			if !seen[a.ID] {
				item = agentItem(a)
				return item, "Conectado: " + a.Name + ". " + item.Summary, nil
			}
		}
	}
}

func copyToClipboard(text string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	case "windows":
		cmd = exec.Command("clip")
	default:
		if _, err := exec.LookPath("wl-copy"); err == nil {
			cmd = exec.Command("wl-copy")
		} else {
			cmd = exec.Command("xclip", "-selection", "clipboard")
		}
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

func openDuet() error {
	if runtime.GOOS != "darwin" {
		return errors.ErrUnsupported
	}
	for _, dir := range []string{"/Applications", filepath.Join(os.Getenv("HOME"), "Applications")} {
		if _, err := os.Stat(filepath.Join(dir, "Claude Duet.app")); err == nil {
			return exec.Command("open", "-a", "Claude Duet").Run()
		}
	}
	return os.ErrNotExist
}
