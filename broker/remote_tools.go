package main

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
)

const (
	maxTargetConcurrent    = 2
	maxUserConcurrent      = 4
	maxUserStartsPerMinute = 20
)

type remoteActor struct {
	company company
	id      string
}

func (a remoteActor) key() string { return a.company.ID + ":" + a.id }

type remoteAccess struct {
	vms        map[string]remoteActor
	mac        []remoteActor
	whatsapp   []remoteActor
	principals []string
}

func (b *broker) remotePermissions(ctx context.Context, grant string, companies []company) remoteAccess {
	out := remoteAccess{vms: map[string]remoteActor{}}
	if len(b.remote.vms) == 0 && b.remote.mac == nil && b.remote.whatsapp == nil {
		return out
	}
	for _, c := range companies {
		link, err := b.getLink(ctx, grant, c)
		if err != nil || !hubUserID.MatchString(link.Identity.UserID) {
			continue
		}
		actor := remoteActor{c, link.Identity.UserID}
		vmAllowed := !b.connector(ctx).personal && (b.serviceTokens[c.ID] != "" || slices.Contains(b.remote.operators[c.ID], actor.id))
		if vmAllowed {
			out.vms[c.ID] = actor
		}
		macAllowed := b.connector(ctx).personal && b.remote.mac != nil && slices.Contains(b.remote.mac.Owners, actor.key())
		if macAllowed {
			out.mac = append(out.mac, actor)
		}
		waAllowed := b.connector(ctx).personal && b.remote.whatsapp != nil && slices.Contains(b.remote.whatsapp.Owners, actor.key())
		if waAllowed {
			out.whatsapp = append(out.whatsapp, actor)
		}
		if vmAllowed || macAllowed || waAllowed {
			out.principals = append(out.principals, actor.key())
		}
	}
	return out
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

func isRemoteTool(name string) bool {
	return slices.ContainsFunc(remoteTools, func(t remoteTool) bool { return t.name == name })
}
func (b *broker) allowedVMs(access remoteAccess) []vmConfig {
	out := []vmConfig{}
	for _, v := range b.remote.vms {
		if _, ok := access.vms[v.Company]; ok {
			out = append(out, v)
		}
	}
	return out
}
func (b *broker) remoteSchemas(access remoteAccess) []map[string]any {
	refs := []string{}
	for _, v := range b.allowedVMs(access) {
		refs = append(refs, v.ref())
	}
	var out []map[string]any
	for _, t := range remoteTools {
		mac := strings.HasPrefix(t.name, "mac_")
		if (mac && len(access.mac) == 0) || (!mac && len(refs) == 0) {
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

type remoteLimiter struct {
	mu             sync.Mutex
	targets, users map[string]int
	starts         map[string]int
	window         time.Time
}

func (l *remoteLimiter) acquire(target string, users []string, at time.Time) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := at.Truncate(time.Minute)
	if !now.Equal(l.window) {
		l.window = now
		l.starts = map[string]int{}
	}
	if l.targets == nil {
		l.targets = map[string]int{}
		l.users = map[string]int{}
	}
	if l.targets[target] >= maxTargetConcurrent {
		return nil, false
	}
	for _, u := range users {
		if l.users[u] >= maxUserConcurrent || l.starts[u] >= maxUserStartsPerMinute {
			return nil, false
		}
	}
	l.targets[target]++
	for _, u := range users {
		l.users[u]++
		l.starts[u]++
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		decrement(l.targets, target)
		for _, u := range users {
			decrement(l.users, u)
		}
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

const vmStatusCommand = `set -e; printf '\n== Uptime ==\n'; uptime; printf '\n== Disco ==\n'; df -h; printf '\n== Memória ==\n'; free -h; printf '\n== Docker ==\n'; docker ps --format '{{.Names}}\t{{.Image}}\t{{.Status}}'`

type remoteCommand struct {
	shell   string
	audited string
	timeout time.Duration
	limit   int
}

func buildRemoteCommand(p callParams) (remoteCommand, error) {
	cmd := remoteCommand{timeout: execTimeout, limit: sshOutputLimit}
	var allowed []string
	arg := func(name string) string { s, _ := p.Arguments[name].(string); return s }
	invalid := func(message string) (remoteCommand, error) { return cmd, fmt.Errorf("%s", message) }
	switch p.Name {
	case "vm_status":
		allowed = []string{"vm"}
		cmd.shell = vmStatusCommand
	case "vm_logs":
		allowed = []string{"vm", "container", "linhas", "since"}
		container := arg("container")
		lines, ok := numericArg(p.Arguments, "linhas", 100, 500)
		if !ok || !containerName.MatchString(container) {
			return invalid("Informe um nome de container válido e entre 1 e 500 linhas.")
		}
		argv := []string{"docker", "logs", "--tail", strconv.Itoa(lines)}
		if _, present := p.Arguments["since"]; present {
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
		seconds, ok := numericArg(p.Arguments, "timeout_segundos", int(execTimeout/time.Second), int(maxExecTimeout/time.Second))
		if !ok || strings.TrimSpace(text) == "" || len(text) > 64<<10 || strings.ContainsRune(text, 0) {
			return invalid("Informe um comando válido (até 64 KiB) e timeout de 1 a 600 segundos.")
		}
		cmd.timeout = time.Duration(seconds) * time.Second
		cmd.audited = text
		if p.Name == "vm_exec" {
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
		if p.Name == "mac_read_file" {
			// Only regular files; avoid following a stream such as a device or pipe.
			quoted := shellCmd(value)
			cmd.shell = "[ -f " + quoted + " ] && " + shellCmd("/usr/bin/head", "-c", strconv.Itoa(macFileLimit+1), value)
			cmd.limit = macFileLimit
		} else {
			cmd.shell = shellCmd("/bin/ls", "-la", value)
		}
	case "mac_open":
		allowed = []string{"app", "url"}
		_, app := p.Arguments["app"]
		_, link := p.Arguments["url"]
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
	if strings.HasPrefix(p.Name, "vm_") && !slices.Contains(allowed, "vm") {
		allowed = append(allowed, "vm")
	}
	for key := range p.Arguments {
		if !slices.Contains(allowed, key) {
			return invalid("Argumento não permitido para esta ferramenta.")
		}
	}
	if cmd.audited == "" {
		cmd.audited = cmd.shell
	}
	return cmd, nil
}

func (b *broker) remoteCall(ctx context.Context, grant string, companies []company, p callParams) any {
	fail := func(message string) any { return textResult(message, true) }
	access := b.remotePermissions(ctx, grant, companies)
	if p.Name == "vms" {
		if len(p.Arguments) != 0 {
			return fail("A ferramenta 'vms' não recebe argumentos.")
		}
		vms := b.allowedVMs(access)
		if len(vms) == 0 {
			return fail("Nenhuma VM autorizada para este conector.")
		}
		ctx, cancel := context.WithTimeout(ctx, hubReadTimeout)
		defer cancel()
		data := []map[string]any{}
		verified := map[string]bool{}
		// One VM reachable through several companies is listed once; its other
		// IDs stay valid in the vm_* tools.
		machines := map[string]map[string]any{}
		for _, v := range vms {
			allowed, seen := verified[v.Company]
			if !seen {
				actor := access.vms[v.Company]
				_, err := b.authorizeVM(ctx, grant, actor)
				allowed = err == nil
				verified[v.Company] = allowed
			}
			if !allowed {
				continue
			}
			machine := fmt.Sprintf("%s@%s:%d", v.User, v.Host, v.Port)
			if seen := machines[machine]; seen != nil {
				seen["empresas"] = append(seen["empresas"].([]string), v.Company)
				seen["outros_ids"] = append(seen["outros_ids"].([]string), v.ref())
				continue
			}
			entry := map[string]any{"id": v.ref(), "empresa": v.Company, "empresas": []string{v.Company}, "outros_ids": []string{}}
			machines[machine] = entry
			data = append(data, entry)
		}
		if len(data) == 0 {
			return fail("Nenhuma VM autorizada: identidade não verificada no hub.")
		}
		return remoteResult(map[string]any{"vms": data}, false)
	}
	var target sshTarget
	var actors []remoteActor
	var targetName string
	if strings.HasPrefix(p.Name, "mac_") {
		if len(access.mac) == 0 {
			return fail("Mac não autorizado para este conector.")
		}
		target = b.remote.mac.sshTarget
		targetName = "mac"
		actors = access.mac
	} else {
		ref, _ := p.Arguments["vm"].(string)
		for _, v := range b.allowedVMs(access) {
			if v.ref() != ref {
				continue
			}
			target = v.sshTarget
			targetName = ref
			actors = []remoteActor{access.vms[v.Company]}
			break
		}
		if len(actors) == 0 {
			return fail("VM não autorizada para este conector. Consulte 'vms'.")
		}
	}
	cmd, err := buildRemoteCommand(p)
	if err != nil {
		return fail(err.Error())
	}
	// Use the actual endpoint for concurrency so target aliases cannot bypass it.
	release, ok := b.remoteLimit.acquire(target.address, access.principals, time.Now())
	if !ok {
		return fail("Limite de execuções SSH atingido. Tente novamente em instantes.")
	}
	defer release()
	// Stored identity is not a permanent grant of SSH access: confirm the hub
	// still accepts the link before every command, including after a refresh.
	var actor remoteActor
	var authErr error
	runBase := ctx
	if strings.HasPrefix(p.Name, "vm_") {
		var done func()
		actor = actors[0]
		runBase, done, _, authErr = b.admitVM(ctx, grant, actor)
		if done != nil {
			defer done()
		}
	} else {
		actor, authErr = b.liveRemoteActor(ctx, grant, actors)
	}
	if authErr != nil {
		return fail(authErr.Error())
	}
	id, started, err := b.beginRemoteAudit(runBase, actor, targetName, p.Name, cmd.audited, p.Arguments)
	if err != nil {
		return fail("Não foi possível registrar a auditoria. Nenhum comando foi executado.")
	}
	// Every vm_exec is supervised: the target ends it at the time limit (and
	// when the broker goes away), so a timeout never leaves it running.
	supervised := p.Name == "vm_exec"
	limit := cmd.timeout
	if supervised {
		cmd.shell = shellCmd("sudo", "-n", "bash", "-c", vmLeaseScript, "megamind-vm", cmd.audited, strconv.Itoa(int(cmd.timeout/time.Second)))
		limit += vmTimeoutGrace
	}
	runCtx, cancel := context.WithTimeout(runBase, limit)
	if supervised {
		runCtx = context.WithValue(runCtx, supervisedSSHKey{}, true)
	}
	result := runSSH(runCtx, target, target.signer, cmd.shell, cmd.limit)
	cancel()
	if supervised {
		vmTimeoutResult(&result, cmd.timeout)
	}
	if err := b.finishRemoteAudit(ctx, id, started, result); err != nil {
		result.Problem = "A execução foi iniciada, mas não foi possível finalizar a auditoria. Não repita sem verificar o destino."
	}
	return remoteResult(result, result.Problem != "")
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

func remoteResult(payload any, failed bool) any {
	raw, _ := json.Marshal(payload)
	return textResult(string(raw), failed)
}
