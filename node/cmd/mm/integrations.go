package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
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
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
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
const integrationsUsage = "usage: mm integrations [connect|disconnect NAME] [--json] [--no-wait]\n  NAME: duet, claude-code, codex, gemini, antigravity, muse, pi"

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

// integration is one entry of the table: how to read its state, connect it
// and disconnect it.
type integration struct {
	name, title string
	status      func(*integrationEnv) integrationItem
	connect     func(*integrationEnv, connectOptions) (integrationItem, string, error)
	disconnect  func(*integrationEnv) (integrationItem, string, error)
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

func integrationTable() []integration {
	table := []integration{{name: "duet", title: "Duet", status: duetItem, connect: duetConnect, disconnect: duetDisconnect}}
	for _, c := range mcpClients {
		table = append(table, integration{name: c.name, title: c.title, status: c.status, connect: c.connect, disconnect: c.disconnect})
	}
	return append(table, integration{name: "pi", title: "Pi (Agent)", status: piItem})
}

func findIntegration(name string) (integration, bool) {
	for _, it := range integrationTable() {
		if it.name == name {
			return it, true
		}
	}
	return integration{}, false
}

func integrations(layout paths.Layout, args []string, out io.Writer) error {
	verb, name := "list", ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "connect", "disconnect":
			verb, args = args[0], args[1:]
			if len(args) == 0 || strings.HasPrefix(args[0], "-") {
				return errors.New(integrationsUsage)
			}
			name, args = args[0], args[1:]
		default: // mm integrations <name> [--install|--renew] (0.3 forms)
			name, args = args[0], args[1:]
		}
	}
	fs := flag.NewFlagSet("integrations", flag.ContinueOnError)
	fs.SetOutput(out)
	asJSON := fs.Bool("json", false, "machine-readable output (contract v1)")
	noWait := fs.Bool("no-wait", false, "connect duet: do not wait for the link")
	install := fs.Bool("install", false, "same as connect (older form)")
	renew := fs.Bool("renew", false, "same as connect duet (older form)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(integrationsUsage)
	}
	if *install || *renew {
		if verb != "list" || name == "" || *renew && name != "duet" || *install && name == "duet" {
			return errors.New(integrationsUsage)
		}
		verb = "connect"
	}
	var account *accountBlock
	if a, err := readAccount(layout); err == nil {
		account = &a
	}
	env := newIntegrationEnv(layout, account)
	if verb == "list" {
		var table []integration
		if name == "" {
			table = integrationTable()
		} else if it, ok := findIntegration(name); ok {
			table = []integration{it}
		} else {
			return fmt.Errorf("unknown integration %q\n%s", name, integrationsUsage)
		}
		items := listIntegrations(env, table)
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
	it, ok := findIntegration(name)
	if !ok {
		return fmt.Errorf("unknown integration %q\n%s", name, integrationsUsage)
	}
	var item integrationItem
	var msg string
	var err error
	switch {
	case verb == "connect" && it.connect != nil:
		opt := connectOptions{wait: !*asJSON && !*noWait}
		if !*asJSON {
			opt.out = out
		}
		item, msg, err = it.connect(env, opt)
	case verb == "disconnect" && it.disconnect != nil:
		item, msg, err = it.disconnect(env)
	default:
		item = it.status(env)
		msg = "Nada a fazer: " + lowerFirst(item.Summary)
	}
	state := item.State
	if err != nil {
		state, msg = "error", err.Error()
	}
	if *asJSON {
		if werr := writeJSON(out, integrationResult{Version: integrationsVersion, Name: it.name, State: state, Message: msg}); werr != nil {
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

// listIntegrations reads every state at once: the Duet asks the hubs.
func listIntegrations(env *integrationEnv, table []integration) []integrationItem {
	items := make([]integrationItem, len(table))
	var wg sync.WaitGroup
	for i, it := range table {
		wg.Go(func() { items[i] = it.status(env) })
	}
	wg.Wait()
	return items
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
		fmt.Fprintf(out, "  %-12s %-14s %s\n", it.Name, stateWords[it.State], it.Summary)
		for _, d := range it.Details {
			fmt.Fprintf(out, "  %-12s %-14s   %s\n", "", "", d)
		}
		if it.URL != "" && it.State != "connected" {
			fmt.Fprintf(out, "  %-12s %-14s   endereço do conector: %s\n", "", "", it.URL)
		}
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Conectar: mm integrations connect NOME · Desconectar: mm integrations disconnect NOME")
}

func actionsFor(state string) []string {
	switch state {
	case "connected":
		return []string{"disconnect"}
	case "partial":
		return []string{"connect", "disconnect"}
	case "not_connected":
		return []string{"connect"}
	}
	return []string{}
}

func lowerFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToLower(r)) + s[n:]
}

// ---- MCP clients (mm as an MCP server + delivery hooks) ----

type mcpClient struct {
	name, title string
	bins        []string // executables that show the client is installed
	dirs        func(setup.Options) []string
}

var mcpClients = []mcpClient{
	{"claude-code", "Claude Code", []string{"claude"}, func(o setup.Options) []string { return []string{filepath.Join(o.Home, ".claude")} }},
	{"codex", "Codex", []string{"codex"}, func(o setup.Options) []string {
		if o.CodexHome != "" {
			return []string{o.CodexHome}
		}
		return []string{filepath.Join(o.Home, ".codex")}
	}},
	{"gemini", "Gemini CLI", []string{"gemini"}, func(o setup.Options) []string { return []string{filepath.Join(o.Home, ".gemini")} }},
	{"antigravity", "Antigravity", []string{"antigravity"}, func(o setup.Options) []string {
		return []string{filepath.Join(o.Home, ".gemini", "antigravity"), "/Applications/Antigravity.app"}
	}},
	{"muse", "Muse Code", []string{"muse"}, func(o setup.Options) []string {
		dir := o.MuseConfig
		if dir == "" {
			dir = filepath.Join(o.Home, ".config", "muse")
		}
		return []string{dir, "/Applications/Muse Code.app", "/Applications/Muse.app"}
	}},
}

func (c mcpClient) installed(o setup.Options) bool {
	for _, b := range c.bins {
		if _, err := exec.LookPath(b); err == nil {
			return true
		}
	}
	for _, d := range c.dirs(o) {
		if _, err := os.Stat(d); err == nil {
			return true
		}
	}
	return false
}

func (c mcpClient) status(env *integrationEnv) integrationItem {
	it := integrationItem{Name: c.name, Title: c.title, Details: []string{}}
	if env.err != nil {
		it.State, it.Summary = "error", "Não foi possível localizar o mm: "+env.err.Error()
		it.Actions = actionsFor(it.State)
		return it
	}
	results, err := env.setup.Run(c.name, true)
	created, unchanged := 0, 0
	for _, r := range results {
		it.Details = append(it.Details, tildePath(r.File, env.setup.Home))
		switch r.Action {
		case "created":
			created++
		case "unchanged":
			unchanged++
		}
	}
	it.Details = slices.Compact(it.Details)
	switch {
	case err != nil:
		it.State, it.Summary = "error", "Configuração ilegível; nada foi alterado. Corrija o arquivo e tente de novo."
	case unchanged == len(results):
		it.State, it.Summary = "connected", "Conectado: o mm é servidor MCP e entrega as mensagens nas sessões."
	case created == len(results) && !c.installed(env.setup):
		it.State, it.Summary = "unavailable", "Não encontrado neste computador."
	case created == len(results):
		it.State, it.Summary = "not_connected", "Não conectado."
	default:
		it.State, it.Summary = "partial", "Configuração incompleta ou de outro mm; conectar corrige."
	}
	it.Actions = actionsFor(it.State)
	return it
}

func (c mcpClient) connect(env *integrationEnv, _ connectOptions) (integrationItem, string, error) {
	if env.err != nil {
		return c.status(env), "", env.err
	}
	before := c.status(env)
	if before.State == "connected" {
		return before, "Já conectado.", nil
	}
	if _, err := env.setup.Run(c.name, false); err != nil {
		return c.status(env), "", err
	}
	return c.status(env), fmt.Sprintf("Conectado. Abra uma sessão nova do %s para carregar o Megamind.", c.title), nil
}

func (c mcpClient) disconnect(env *integrationEnv) (integrationItem, string, error) {
	if env.err != nil {
		return c.status(env), "", env.err
	}
	results, err := env.setup.Remove(c.name)
	if err != nil {
		return c.status(env), "", err
	}
	msg := "Já estava desconectado."
	for _, r := range results {
		if r.Action == "removed" {
			msg = fmt.Sprintf("Desconectado: o Megamind saiu da configuração do %s (cópia de segurança ao lado de cada arquivo).", c.title)
		}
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

// ---- Duet (Claude Duet's Megamind connector, through the broker) ----

const duetWait = 10 * time.Minute

func duetStatus(layout paths.Layout) (engine.DuetStatus, error) {
	c, err := api.Dial(layout)
	if err != nil {
		return engine.DuetStatus{}, errDaemonOff
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var st engine.DuetStatus
	if err := c.Do(ctx, http.MethodGet, "/v1/integrations/duet", nil, &st); err != nil {
		if apiErr := (*api.Error)(nil); errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return engine.DuetStatus{}, errDaemonOld
		}
		return engine.DuetStatus{}, err
	}
	if st.Companies == nil { // a daemon older than this mm
		return engine.DuetStatus{}, errDaemonOld
	}
	return st, nil
}

var (
	errDaemonOff = errors.New("o mm está parado (mm doctor mostra o que fazer)")
	errDaemonOld = errors.New("o serviço do mm ainda roda a versão anterior: rode mm stop (ele volta sozinho, atualizado)")
)

// errSignedOut: the Duet comes from the account; without it mm cannot ask.
var errSignedOut = errors.New("entre na conta Megamind: rode mm login")

func duetItem(env *integrationEnv) integrationItem {
	if !accountSignedIn(env.account) {
		return duetItemFrom(engine.DuetStatus{}, errSignedOut)
	}
	st, err := duetStatus(env.layout)
	return duetItemFrom(st, err)
}

func duetItemFrom(st engine.DuetStatus, err error) integrationItem {
	it := integrationItem{Name: "duet", Title: "Duet", Details: []string{}, URL: st.Connector}
	if it.URL == "" {
		it.URL = engine.DuetConnector
	}
	switch {
	case errors.Is(err, errSignedOut):
		it.State, it.Summary, it.Actions = "unavailable", "Entre na conta Megamind para ver e conectar o Duet: rode mm login.", []string{}
		return it
	case err != nil:
		it.State, it.Summary, it.Actions = "unavailable", "Não foi possível consultar: "+err.Error()+".", []string{}
		return it
	}
	var on, off []string
	for _, c := range st.Companies {
		switch c.State {
		case "connected":
			on = append(on, c.Name)
			it.Details = append(it.Details, c.Name+": conectado")
		case "not_connected":
			off = append(off, c.Name)
			it.Details = append(it.Details, c.Name+": não conectado")
		default:
			it.Details = append(it.Details, c.Name+": não foi possível consultar")
		}
	}
	switch st.Account {
	case "connected":
		on = append(on, "sessões pessoais")
		it.Details = append(it.Details, "Sessões pessoais (Conta Megamind): conectado")
	case "not_connected":
		off = append(off, "sessões pessoais")
		it.Details = append(it.Details, "Sessões pessoais: não vinculadas. Reconecte o conector Megamind no Duet e marque Conta Megamind.")
	}
	switch {
	case len(on) == 0:
		it.State, it.Summary = "not_connected", "Não conectado."
	case len(off) == 0:
		it.State, it.Summary = "connected", "Conectado: o Duet age como você em "+joinPT(on)+"."
	default:
		it.State, it.Summary = "partial", "Conectado em "+joinPT(on)+"; falta "+joinPT(off)+"."
	}
	it.Actions = actionsFor(it.State)
	return it
}

func joinPT(list []string) string {
	if len(list) <= 1 {
		return strings.Join(list, "")
	}
	return strings.Join(list[:len(list)-1], ", ") + " e " + list[len(list)-1]
}

func duetConnect(env *integrationEnv, opt connectOptions) (integrationItem, string, error) {
	if !accountSignedIn(env.account) {
		return duetItemFrom(engine.DuetStatus{}, errSignedOut), "", errSignedOut
	}
	st, err := duetStatus(env.layout)
	item := duetItemFrom(st, err)
	if err != nil {
		return item, "", err
	}
	if item.State == "connected" {
		return item, "Já conectado: " + lowerFirst(item.Summary), nil
	}
	copied := copyToClipboard(item.URL) == nil
	opened := openDuet() == nil
	var steps strings.Builder
	if copied {
		steps.WriteString("Endereço do conector copiado. ")
	}
	if !opened {
		steps.WriteString("Abra o Claude Duet. ")
	}
	steps.WriteString("No Duet: Settings > Connectors > Add custom connector, nome Megamind, endereço " + item.URL + ". ")
	steps.WriteString("Se o Megamind já está lá, reconecte-o. Em Vincular empresas, marque cada empresa e a Conta Megamind (sessões pessoais), entre com sua conta Megamind e confirme.")
	if !opt.wait {
		item.State = "pending"
		return item, steps.String(), nil
	}
	fmt.Fprintln(opt.out, steps.String())
	fmt.Fprintln(opt.out, "Esperando o vínculo aparecer (Ctrl-C para parar de esperar)...")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, duetWait)
	defer cancel()
	seen := map[string]bool{}
	for _, d := range item.Details {
		seen[d] = true
	}
	for {
		select {
		case <-ctx.Done():
			if item.State == "partial" {
				return item, item.Summary, nil
			}
			return item, "Ainda não conectado. Termine no Duet e confira com mm integrations.", nil
		case <-time.After(3 * time.Second):
		}
		st, err := duetStatus(env.layout)
		if err != nil {
			continue
		}
		item = duetItemFrom(st, nil)
		for _, d := range item.Details {
			if !seen[d] && strings.HasSuffix(d, ": conectado") {
				fmt.Fprintln(opt.out, "  "+d)
			}
			seen[d] = true
		}
		if item.State == "connected" {
			return item, "Conectado: " + lowerFirst(strings.TrimPrefix(item.Summary, "Conectado: ")), nil
		}
	}
}

func duetDisconnect(env *integrationEnv) (integrationItem, string, error) {
	if !accountSignedIn(env.account) {
		return duetItemFrom(engine.DuetStatus{}, errSignedOut), "", errSignedOut
	}
	c, err := api.Dial(env.layout)
	if err != nil {
		return duetItemFrom(engine.DuetStatus{}, errDaemonOff), "", errDaemonOff
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var res struct {
		Status engine.DuetStatus `json:"status"`
		Error  string            `json:"error"`
	}
	if err := c.Do(ctx, http.MethodDelete, "/v1/integrations/duet", nil, &res); err != nil {
		if apiErr := (*api.Error)(nil); errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusMethodNotAllowed) {
			err = errDaemonOld
		}
		return duetItem(env), "", err
	}
	item := duetItemFrom(res.Status, nil)
	if res.Error != "" {
		return item, "", errors.New("não foi possível desconectar tudo: " + res.Error)
	}
	if item.State == "connected" || item.State == "partial" {
		return item, "", errors.New("o vínculo continua ativo: " + lowerFirst(item.Summary))
	}
	return item, "Desconectado: o Duet não age mais como você. Para voltar: mm integrations connect duet.", nil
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
