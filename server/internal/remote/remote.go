package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/henrygd/beszel/internal/megamind"
)

const (
	maxTargetConcurrent    = 2
	maxUserConcurrent      = 4
	maxUserStartsPerMinute = 20
)

// Actor is who asks for an operation, already allowed to by the caller.
type Actor struct {
	Account, Connection string
	Company             string // of the machine; empty for the Mac and WhatsApp
	// Admit checks again, right before anything runs, that the actor still may.
	// The context it returns ends when that stops being true.
	Admit func(context.Context) (context.Context, func(), error)
	// Record keeps a command in the history of the company.
	Record func(Command) error
}

// Command is one command on a company's machine: recorded before it starts and
// again when it ends. The history belongs to the company.
type Command = megamind.MachineCommand

// Result is the answer of a tool. Raw is the answer of the WhatsApp server as
// it came, or its error.
type Result struct {
	Text     string
	Failed   bool
	Raw      json.RawMessage
	RawError json.RawMessage
}

func refuse(text string) Result { return Result{Text: text, Failed: true} }

func answer(payload any, failed bool) Result {
	raw, _ := json.Marshal(payload)
	return Result{Text: string(raw), Failed: failed}
}

type remoteTool struct {
	name, description string
	read, destructive bool
	required          []string
}

var remoteTools = []remoteTool{
	{"vms", "Liste as VMs que sua conta pode operar. Os IDs usam empresa:vm.", true, false, nil},
	{"vm_status", "Consulte uptime, disco, memória e containers ativos da VM.", true, false, []string{"vm"}},
	{"vm_logs", "Leia até 500 linhas de log de um container na VM.", true, false, []string{"vm", "container"}},
	{"vm_exec", "Execute um comando de administração na VM com sudo. Confirme com o sócio antes de executar. No tempo limite (timeout_segundos) o destino encerra o processo e o resultado traz tempo_esgotado=true e exit_code 124.", false, true, []string{"vm", "comando"}},
	{"mac_exec", "Execute um comando no Mac do dono, sem sudo. Confirme com o dono antes de executar.", false, true, []string{"comando"}},
	{"mac_read_file", "Leia um arquivo no Mac do dono por caminho absoluto, até 256 KiB.", true, false, []string{"caminho"}},
	{"mac_list_dir", "Liste um diretório no Mac do dono por caminho absoluto.", true, false, []string{"caminho"}},
	{"mac_open", "Abra um app ou uma URL HTTP(S) no Mac do dono.", false, false, nil},
}

// VMTool and PersonalTool report which connector a tool belongs to.
func VMTool(name string) bool {
	return !PersonalTool(name) && slices.ContainsFunc(remoteTools, func(t remoteTool) bool { return t.name == name })
}
func PersonalTool(name string) bool {
	return strings.HasPrefix(name, "mac_") || strings.HasPrefix(name, "whatsapp_")
}

// VMTools are the tools for vms, and MacTools the ones of the Mac.
func VMTools(vms []VM) []map[string]any { return tools(vms, false) }
func MacTools() []map[string]any        { return tools(nil, true) }

func tools(vms []VM, forMac bool) []map[string]any {
	refs := []string{}
	for _, v := range vms {
		refs = append(refs, v.Ref())
	}
	var out []map[string]any
	for _, t := range remoteTools {
		mac := strings.HasPrefix(t.name, "mac_")
		if mac != forMac || (!mac && len(refs) == 0) {
			continue
		}
		props := map[string]any{}
		for _, field := range t.required {
			props[field] = map[string]string{"type": "string"}
		}
		if props["vm"] != nil {
			props["vm"] = map[string]any{"type": "string", "enum": refs}
		}
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(t.required) > 0 {
			schema["required"] = t.required
		}
		switch t.name {
		case "vm_logs":
			props["linhas"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 100}
			props["since"] = map[string]string{"type": "string", "description": "Duração (ex.: 15m) ou data/hora RFC 3339."}
		case "vm_exec", "mac_exec":
			props["timeout_segundos"] = map[string]any{"type": "integer", "minimum": 1, "maximum": int(maxExecTimeout / time.Second), "default": int(execTimeout / time.Second)}
		case "mac_open":
			props["app"] = map[string]string{"type": "string", "description": "Nome do aplicativo; não use caminho."}
			props["url"] = map[string]string{"type": "string", "description": "URL HTTP ou HTTPS completa."}
			schema["oneOf"] = []any{map[string]any{"required": []string{"app"}}, map[string]any{"required": []string{"url"}}}
		}
		out = append(out, map[string]any{"name": t.name, "description": t.description, "inputSchema": schema, "annotations": map[string]bool{"readOnlyHint": t.read, "destructiveHint": t.destructive || t.name == "mac_open", "openWorldHint": t.name != "vms"}})
	}
	return out
}

type limiter struct {
	mu             sync.Mutex
	targets, users map[string]int
	starts         map[string]int
	window         time.Time
}

// acquire admits one operation of user on target.
func (l *limiter) acquire(target, user string, at time.Time) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := at.Truncate(time.Minute)
	if !now.Equal(l.window) {
		l.window, l.starts = now, map[string]int{}
	}
	if l.targets == nil {
		l.targets, l.users = map[string]int{}, map[string]int{}
	}
	if l.targets[target] >= maxTargetConcurrent || l.users[user] >= maxUserConcurrent || l.starts[user] >= maxUserStartsPerMinute {
		return nil, false
	}
	l.targets[target]++
	l.users[user]++
	l.starts[user]++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		decrement(l.targets, target)
		decrement(l.users, user)
	}, true
}
func decrement(m map[string]int, key string) {
	m[key]--
	if m[key] == 0 {
		delete(m, key)
	}
}

var containerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var appName = regexp.MustCompile(`^[\pL\pN][\pL\pN ._+()-]{0,127}$`)

// SSH exec accepts a shell command, not argv. Quote each validated argument
// as a POSIX word, and keep the executable and flags fixed.
func shellCmd(argv ...string) string {
	out := make([]string, len(argv))
	for i, arg := range argv {
		out[i] = "'" + strings.ReplaceAll(arg, "'", `'"'"'`) + "'"
	}
	return strings.Join(out, " ")
}

func numericArg(args map[string]any, key string, defaultValue, maxValue int) (int, bool) {
	v, ok := args[key]
	if !ok {
		return defaultValue, true
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	value, err := strconv.Atoi(string(n))
	return value, err == nil && value >= 1 && value <= maxValue
}

// MaxRun is the longest an operation may take, with its connection.
const MaxRun = maxExecTimeout + 30*time.Second

const vmStatusCommand = `set -e; printf '\n== Uptime ==\n'; uptime; printf '\n== Disco ==\n'; df -h; printf '\n== Memória ==\n'; free -h; printf '\n== Docker ==\n'; docker ps --format '{{.Names}}\t{{.Image}}\t{{.Status}}'`

type remoteCommand struct {
	shell   string
	audited string
	timeout time.Duration
	limit   int
}

func buildCommand(tool string, args map[string]any) (remoteCommand, error) {
	cmd := remoteCommand{timeout: execTimeout, limit: sshOutputLimit}
	var allowed []string
	arg := func(name string) string { s, _ := args[name].(string); return s }
	invalid := func(message string) (remoteCommand, error) { return cmd, fmt.Errorf("%s", message) }
	switch tool {
	case "vm_status":
		allowed = []string{"vm"}
		cmd.shell = vmStatusCommand
	case "vm_logs":
		allowed = []string{"vm", "container", "linhas", "since"}
		container := arg("container")
		lines, ok := numericArg(args, "linhas", 100, 500)
		if !ok || !containerName.MatchString(container) {
			return invalid("Informe um nome de container válido e entre 1 e 500 linhas.")
		}
		argv := []string{"docker", "logs", "--tail", strconv.Itoa(lines)}
		if _, present := args["since"]; present {
			since := arg("since")
			d, durationErr := time.ParseDuration(since)
			_, dateErr := time.Parse(time.RFC3339, since)
			if len(since) > 64 || ((durationErr != nil || d < 0) && dateErr != nil) {
				return invalid("Informe 'since' como duração ou data/hora RFC 3339.")
			}
			argv = append(argv, "--since", since)
		}
		cmd.shell = shellCmd(append(argv, "--", container)...)
	case "vm_exec", "mac_exec":
		allowed = []string{"comando", "timeout_segundos"}
		text := arg("comando")
		seconds, ok := numericArg(args, "timeout_segundos", int(execTimeout/time.Second), int(maxExecTimeout/time.Second))
		if !ok || strings.TrimSpace(text) == "" || len(text) > 64<<10 || strings.ContainsRune(text, 0) {
			return invalid("Informe um comando válido (até 64 KiB) e timeout de 1 a 600 segundos.")
		}
		cmd.timeout = time.Duration(seconds) * time.Second
		cmd.audited = text
		if tool == "vm_exec" {
			cmd.shell = shellCmd("sudo", "-n", "bash", "-lc", text)
		} else {
			cmd.shell = shellCmd("/bin/bash", "-lc", text)
		}
	case "mac_read_file", "mac_list_dir":
		allowed = []string{"caminho"}
		value := arg("caminho")
		if !path.IsAbs(value) || len(value) > 4096 || strings.ContainsFunc(value, unicode.IsControl) {
			return invalid("Informe um caminho absoluto válido.")
		}
		if tool == "mac_read_file" {
			// Only regular files; avoid following a stream such as a device or pipe.
			quoted := shellCmd(value)
			cmd.shell = "[ -f " + quoted + " ] && " + shellCmd("/usr/bin/head", "-c", strconv.Itoa(macFileLimit+1), value)
			cmd.limit = macFileLimit
		} else {
			cmd.shell = shellCmd("/bin/ls", "-la", value)
		}
	case "mac_open":
		allowed = []string{"app", "url"}
		_, app := args["app"]
		_, link := args["url"]
		if app == link {
			return invalid("Informe apenas um aplicativo ou uma URL.")
		}
		if app {
			if !appName.MatchString(arg("app")) {
				return invalid("Informe um nome de aplicativo válido.")
			}
			cmd.shell = shellCmd("/usr/bin/open", "-a", arg("app"))
		} else {
			raw := arg("url")
			u, err := url.Parse(raw)
			if err != nil || len(raw) > 2048 || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "\\ \t\r\n") {
				return invalid("Informe uma URL HTTP ou HTTPS válida, sem credenciais.")
			}
			cmd.shell = shellCmd("/usr/bin/open", raw)
		}
	}
	if strings.HasPrefix(tool, "vm_") && !slices.Contains(allowed, "vm") {
		allowed = append(allowed, "vm")
	}
	for key := range args {
		if !slices.Contains(allowed, key) {
			return invalid("Argumento não permitido para esta ferramenta.")
		}
	}
	if cmd.audited == "" {
		cmd.audited = cmd.shell
	}
	return cmd, nil
}

// List is the tool vms: a machine reachable through several companies is there
// once, and its other IDs stay valid in the vm_* tools.
func List(vms []VM) Result {
	data := []map[string]any{}
	machines := map[string]map[string]any{}
	for _, v := range vms {
		machine := fmt.Sprintf("%s@%s:%d", v.User, v.Host, v.Port)
		if seen := machines[machine]; seen != nil {
			seen["empresas"] = append(seen["empresas"].([]string), v.Company)
			seen["outros_ids"] = append(seen["outros_ids"].([]string), v.Ref())
			continue
		}
		entry := map[string]any{"id": v.Ref(), "empresa": v.Company, "empresas": []string{v.Company}, "outros_ids": []string{}}
		machines[machine] = entry
		data = append(data, entry)
	}
	return answer(map[string]any{"vms": data}, false)
}

// RunVM runs a vm_* tool on v, and RunMac a mac_* tool on the Mac.
func (t *Targets) RunVM(ctx context.Context, a Actor, v VM, tool string, args map[string]any) Result {
	return t.run(ctx, a, v.sshTarget, v.Ref(), tool, args)
}
func (t *Targets) RunMac(ctx context.Context, a Actor, tool string, args map[string]any) Result {
	return t.run(ctx, a, t.mac.sshTarget, "mac", tool, args)
}

func (t *Targets) run(ctx context.Context, a Actor, target sshTarget, name, tool string, args map[string]any) Result {
	cmd, err := buildCommand(tool, args)
	if err != nil {
		return refuse(err.Error())
	}
	// Use the actual endpoint for concurrency so target aliases cannot bypass it.
	release, ok := t.limit.acquire(target.address, a.Account, time.Now())
	if !ok {
		return refuse("Limite de execuções SSH atingido. Tente novamente em instantes.")
	}
	defer release()
	ctx, done, err := a.Admit(ctx)
	if err != nil {
		return refuse(err.Error())
	}
	defer done()
	entry, err := t.begin(ctx, a, name, tool, cmd.audited, args)
	if err != nil {
		return refuse("Não foi possível registrar a auditoria. Nenhum comando foi executado.")
	}
	// Every vm_exec is supervised: the target ends it at the time limit (and
	// when this server goes away), so a timeout never leaves it running.
	supervised := tool == "vm_exec"
	limit := cmd.timeout
	if supervised {
		cmd.shell = shellCmd("sudo", "-n", "bash", "-c", vmLeaseScript, "megamind-vm", cmd.audited, strconv.Itoa(int(cmd.timeout/time.Second)))
		limit += vmTimeoutGrace
	}
	run, cancel := context.WithTimeout(ctx, limit)
	if supervised {
		run = context.WithValue(run, supervisedSSHKey{}, true)
	}
	result := runSSH(run, target, target.signer, cmd.shell, cmd.limit)
	cancel()
	if supervised {
		vmTimeoutResult(&result, cmd.timeout)
	}
	if err := t.finish(a, entry, result); err != nil {
		result.Problem = "A execução foi iniciada, mas não foi possível finalizar a auditoria. Não repita sem verificar o destino."
	}
	return answer(result, result.Problem != "")
}

// vmTimeoutResult explains a supervised vm_exec that hit its time limit.
func vmTimeoutResult(r *sshResult, limit time.Duration) {
	seconds := strconv.Itoa(int(limit / time.Second))
	switch {
	case r.ExitCode != nil && *r.ExitCode == 124 && strings.Contains(r.Stderr, vmTimeoutMarker):
		r.TimedOut = true
		r.Problem = "Tempo limite de " + seconds + " s excedido: o processo foi encerrado no destino (TERM e, se preciso, KILL no grupo de processos)."
	case r.ExitCode == nil && strings.HasPrefix(r.Problem, "Tempo limite"):
		r.TimedOut = true
		r.Problem = "Tempo limite de " + seconds + " s excedido e o destino não respondeu: a conexão foi encerrada e o destino encerra o processo em até 5 s quando percebe a queda."
	}
}
