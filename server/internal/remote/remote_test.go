//go:build testing

package remote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	_ "modernc.org/sqlite"
)

// testTargets are targets with their audit in a new database file.
func testTargets(t *testing.T) (*Targets, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(DELETE)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(Schema); err != nil {
		t.Fatal(err)
	}
	targets := &Targets{}
	targets.Use(db, []byte("fixture"))
	return targets, path
}

func TestSSHNegotiatesPinnedHostKey(t *testing.T) {
	_, user := testKey(t)
	_, pinned := testKey(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecdsaHost, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := serveSSH(t, user, []ssh.Signer{pinned, ecdsaHost})
	target.signer = user
	if err := target.validate(); err != nil {
		t.Fatal(err)
	}
	result := runSSH(t.Context(), target, "status", sshOutputLimit, false)
	if result.Problem != "" || result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("pin ED25519 com dois algoritmos: %+v", result)
	}

	t.Run("pin divergente", func(t *testing.T) {
		_, wrong := testKey(t)
		target := target
		target.hostKey = wrong.PublicKey()
		result := runSSH(t.Context(), target, "status", sshOutputLimit, false)
		want := "chave de host não confere com a fixada (esperado " + ssh.FingerprintSHA256(wrong.PublicKey()) + ")"
		if result.Problem != want || result.ExitCode != nil {
			t.Fatalf("diagnóstico do pin: %+v", result)
		}
	})
	t.Run("autenticação recusada", func(t *testing.T) {
		_, wrong := testKey(t)
		target := target
		target.signer = wrong
		result := runSSH(t.Context(), target, "status", sshOutputLimit, false)
		if result.Problem != "autenticação recusada para testuser" || result.ExitCode != nil {
			t.Fatalf("diagnóstico da autenticação: %+v", result)
		}
	})
}

func TestSSHFailureDiagnostics(t *testing.T) {
	t.Run("TCP recusado", func(t *testing.T) {
		_, signer := testKey(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		target := sshTarget{address: ln.Addr().String(), hostKey: signer.PublicKey(), signer: signer}
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
		result := runSSH(t.Context(), target, "status", sshOutputLimit, false)
		if !strings.HasPrefix(result.Problem, "conexão TCP falhou: ") || result.ExitCode != nil {
			t.Fatalf("diagnóstico da conexão: %+v", result)
		}
	})
	t.Run("sem texto do peer ou comando", func(t *testing.T) {
		for _, text := range []string{
			"ssh: handshake failed: ssh: disconnect, reason 2: TEST_CONFIDENTIAL",
			"ssh: command TEST_CONFIDENTIAL failed",
			"unknown error: TEST_CONFIDENTIAL",
		} {
			problem := sshFailureProblem(sshTarget{}, errors.New(text))
			if strings.Contains(problem, "TEST_CONFIDENTIAL") || !strings.HasPrefix(problem, "Falha na execução SSH: ") {
				t.Fatal("diagnóstico não sanitizado")
			}
		}
	})
}

func TestSSHConcurrencyAndRateLimits(t *testing.T) {
	limits := &limiter{}
	const user = "acc_owner"
	now := time.Now()
	take := func(target string) func() {
		t.Helper()
		done, ok := limits.acquire(target, user, now)
		if !ok {
			t.Fatal("slot recusado")
		}
		return done
	}
	reject := func(target string) {
		t.Helper()
		if done, ok := limits.acquire(target, user, now); ok {
			done()
			t.Fatal("limite não aplicado")
		}
	}
	a, b := take("vm-a"), take("vm-a")
	reject("vm-a")
	c, d := take("vm-b"), take("vm-b")
	reject("mac")
	a()
	b()
	c()
	d()
	for range maxUserStartsPerMinute - 4 {
		take("mac")()
	}
	reject("mac")
}

// What one person uses up is not taken from the others.
func TestLimitsAreOfEachPerson(t *testing.T) {
	limits, now := &limiter{}, time.Now()
	for i := range maxUserStartsPerMinute {
		done, ok := limits.acquire("mac", "greedy", now)
		if !ok {
			t.Fatalf("refused after %d", i)
		}
		done()
	}
	if _, ok := limits.acquire("mac", "greedy", now); ok {
		t.Fatal("no limit")
	}
	if _, ok := limits.acquire("mac", "other", now); !ok {
		t.Fatal("another person has nothing left")
	}
}

func TestAuditConservativePreview(t *testing.T) {
	got := auditCommand("docker compose logs -f --tail=100 /var/log/service.log private-value abc")
	want := "docker"
	if got != want {
		t.Fatalf("audit preview: %q", got)
	}
	for _, cmd := range []string{"name=value docker ps", strings.Repeat("a", 33) + " status"} {
		if got := auditCommand(cmd); got != "[redigido]" {
			t.Fatalf("token inválido aceito: %q", got)
		}
	}
}

func TestWhatsAppSchemaClosesNestedProperties(t *testing.T) {
	raw := json.RawMessage(`{"name":"chat_history","inputSchema":{"type":"object","additionalProperties":true,"properties":{"options":{"type":"object","additionalProperties":true,"properties":{"limit":{"type":"integer"}}}}}}`)
	for _, args := range []map[string]any{{"extra": 1}, {"options": map[string]any{"extra": 1}}} {
		if err := validateWAArgs([]json.RawMessage{raw}, "chat_history", args); err == nil {
			t.Fatal("unknown field accepted")
		}
	}
	if err := validateWAArgs([]json.RawMessage{raw}, "chat_history", map[string]any{"options": map[string]any{"limit": 1}}); err != nil {
		t.Fatal(err)
	}
}

func TestWhatsAppSuccessRequiresConfirmation(t *testing.T) {
	for _, tc := range []struct{ raw, outcome, id string }{
		{`{}`, "unknown", ""}, {`{"isError":false,"content":[]}`, "unknown", ""},
		{`{"content":[{"type":"text","text":"sent"}]}`, "unknown", ""},
		{`{"isError":true,"structuredContent":{"id":"sent"}}`, "failed", ""},
		{`{"isError":null,"structuredContent":{"id":"sent"}}`, "unknown", ""},
		{`{"isError":false,"structuredContent":{"status":"queued"}}`, "unknown", ""},
		{`{"structuredContent":{"id":"sent"}}`, "unknown", ""},
		{`{"isError":false,"structuredContent":{"message_id":"sent","status":"queued"}}`, "unknown", ""},
		{`{"structuredContent":{"key":{"id":"sent"}}}`, "unknown", ""},
		{`{"structuredContent":{"status":"delivered","id":"sent"}}`, "executed", "sent"},
		{`{"structuredContent":{"status":"success","message_id":"sent"}}`, "executed", "sent"},
		{`{"structuredContent":{"status":"sent","key":{"id":"sent"}}}`, "executed", "sent"},
		{`{"structuredContent":{"id":"sent","status":" Rejected "}}`, "failed", ""},
	} {
		if got, id := waOutcome("chat_send_message", rpcReply{Result: json.RawMessage(tc.raw)}); got != tc.outcome || id != tc.id {
			t.Errorf("outcome %s: %s %q", tc.raw, got, id)
		}
	}
	if got, _ := waOutcome("chat_send_message", rpcReply{Error: json.RawMessage(`{"code":-32603}`)}); got != "failed" {
		t.Fatalf("JSON-RPC error: %s", got)
	}
}

func TestRejectCompositeWhatsAppSchemas(t *testing.T) {
	for _, keyword := range []string{"allOf", "anyOf", "oneOf", "not", "if", "then", "else", "$ref", "patternProperties"} {
		t.Run(keyword, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"name": "chat_history", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"nested": map[string]any{"type": "array", "items": map[string]any{keyword: true}}}}})
			if _, _, err := prepareWASchema(raw); err == nil {
				t.Fatal("schema composto aceito")
			}
		})
	}
}

func TestWhatsAppOutcomes(t *testing.T) {
	for _, tc := range []struct{ tool, result, outcome, id string }{
		{"message_reply", `{"structuredContent":{"status":"ok","message_uid":"reply-1"}}`, "executed", "reply-1"},
		{"chat_send_message", `{"structuredContent":{"status":"sent","message_uid":" "}}`, "unknown", ""},
		{"chat_send_message", `{"structuredContent":{"status":"queued","message_uid":"message-1"}}`, "unknown", ""},
		{"message_react", `{"structuredContent":{"status":"sent"}}`, "executed", ""},
		{"message_react", `{"structuredContent":{"status":"success"}}`, "executed", ""},
		{"message_react", `{"structuredContent":{"status":"queued","id":"reaction-1"}}`, "unknown", ""},
		{"message_react", `{"structuredContent":{"status":"ok","message_uid":"reaction-1"}}`, "executed", "reaction-1"},
		{"message_react", `{"structuredContent":{"status":"rejected"}}`, "failed", ""},
		{"message_react", `{"isError":true,"structuredContent":{"status":"ok"}}`, "failed", ""},
		{"message_reply", `{"structuredContent":{"status":"ok"}}`, "unknown", ""},
	} {
		if outcome, id := waOutcome(tc.tool, rpcReply{Result: json.RawMessage(tc.result)}); outcome != tc.outcome || id != tc.id {
			t.Errorf("%s %s: got (%q, %q), want (%q, %q)", tc.tool, tc.result, outcome, id, tc.outcome, tc.id)
		}
	}
}

// Write schemas exactly as announced.
func TestWhatsAppServerWriteSchemas(t *testing.T) {
	tools := map[string]string{
		"chat_send_message":             `{"type":"object","properties":{"chat_id":{"type":"string"},"text":{"type":"string"},"reply_to":{"type":"string"},"account":{"type":"string"}},"required":["chat_id","text"],"additionalProperties":false}`,
		"whatsapp_account_send_message": `{"type":"object","properties":{"phone":{"type":"string"},"text":{"type":"string"},"account":{"type":"string"}},"required":["phone","text"],"additionalProperties":false}`,
		"message_reply":                 `{"type":"object","properties":{"reply_to":{"type":"string"},"text":{"type":"string"},"chat_id":{"type":"string"},"account":{"type":"string"}},"required":["reply_to","text"],"additionalProperties":false}`,
		"message_react":                 `{"type":"object","properties":{"message_uid":{"type":"string"},"reaction":{"type":"string"},"account":{"type":"string"}},"required":["message_uid","reaction"],"additionalProperties":false}`,
	}
	for name, schema := range tools {
		raw := json.RawMessage(`{"name":"` + name + `","inputSchema":` + schema + `}`)
		if _, _, err := prepareWASchema(raw); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		args := map[string]any{}
		for _, field := range waWriteFields(name) {
			args[field] = "x"
		}
		if err := validateWAArgs([]json.RawMessage{raw}, name, args); err != nil {
			t.Fatalf("%s args: %v", name, err)
		}
	}
}

func TestVMLeaseKillsForegroundOnDisconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	// Exercise the exact remote lease script without requiring sudo or a host.
	cmd := exec.CommandContext(ctx, "bash", "-c", vmLeaseScript, "megamind-vm", "echo started; exec sleep 6", "60")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(input, "\n"); err != nil {
		t.Fatal(err)
	}
	scan := bufio.NewScanner(output)
	if !scan.Scan() || scan.Text() != "started" {
		t.Fatalf("foreground process did not start: %v", scan.Err())
	}
	start := time.Now()
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	// lint:testclock far from both: the fault it looks for takes much longer
	if err := cmd.Wait(); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("foreground process did not die promptly on EOF: %s, %v", time.Since(start), err)
	}
}

// leaseRun runs the remote lease script locally, feeding the lease like the server.
func leaseRun(t *testing.T, command, seconds string) (string, string, int, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", vmLeaseScript, "megamind-vm", command, seconds)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for ctx.Err() == nil {
			if _, err := io.WriteString(input, "\n"); err != nil {
				return
			}
			time.Sleep(time.Second)
		}
	}()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err = cmd.Run()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return stdout.String(), stderr.String(), code, time.Since(start)
}

func TestVMLeaseEndsCommandAtTimeLimit(t *testing.T) {
	// A child that ignores TERM is killed 5 s later; its exit says so.
	pidFile := filepath.Join(t.TempDir(), "pid")
	out, errOut, code, took := leaseRun(t, "echo started; (trap '' TERM; echo $BASHPID > "+pidFile+"; while :; do sleep 1; done) & sleep 30", "1")
	if code != 124 || !strings.Contains(errOut, vmTimeoutMarker) || !strings.Contains(out, "started") || took > 9*time.Second {
		t.Fatalf("timeout: code=%d took=%s stderr=%q", code, took, errOut)
	}
	r := sshResult{Stderr: errOut, ExitCode: &code}
	vmTimeoutResult(&r, time.Second)
	if !r.TimedOut || !strings.Contains(r.Problem, "encerrado no destino") {
		t.Fatalf("resultado: %+v", r)
	}
	// Exit codes and output of a command within its limit are kept.
	out, errOut, code, _ = leaseRun(t, "echo ok; exit 7", "10")
	if code != 7 || out != "ok\n" || errOut != "" {
		t.Fatalf("normal: code=%d out=%q err=%q", code, out, errOut)
	}
	r = sshResult{ExitCode: &code}
	if vmTimeoutResult(&r, 10*time.Second); r.TimedOut {
		t.Fatal("exit 7 tomado por timeout")
	}
	// Even exit 124 from the command itself is not a timeout without the marker.
	_, _, code, _ = leaseRun(t, "exit 124", "10")
	r = sshResult{ExitCode: &code}
	if vmTimeoutResult(&r, 10*time.Second); code != 124 || r.TimedOut {
		t.Fatalf("exit 124 do comando: %d %+v", code, r)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	if exec.Command("kill", "-0", strings.TrimSpace(string(raw))).Run() == nil {
		t.Fatal("processo que ignora TERM sobreviveu")
	}
}

// Commands are audited by their first word, a digest and their size; a Mac's
// files and addresses by a digest or the host. No output is kept.
func TestAuditStoresOnlyMetadata(t *testing.T) {
	targets, _ := testTargets(t)
	actor := Actor{Account: "acc_owner", Connection: "conn", Record: func(Command) error { return nil }}
	path, rawURL := "/private/Alice's notes.txt", "https://example.test:8443/private?token=abc#x"
	long := "echo abcdefghijklmnopqrstu+zz /usr/local/bin/my-long-command " + strings.Repeat("é ", 2200) + "original"
	for _, f := range []struct {
		tool, shell string
		args        map[string]any
		want, hmac  string
		size        int64
	}{
		{"mac_open", shellCmd("/usr/bin/open", rawURL), map[string]any{"url": rawURL}, "https://example.test", "", 0},
		{"mac_open", shellCmd("/usr/bin/open", "-a", "Safari"), map[string]any{"app": "Safari"}, "Safari", "", 0},
		{"mac_list_dir", shellCmd("/bin/ls", "-la", path), map[string]any{"caminho": path}, "", targets.commandHMAC(path), 0},
		{"mac_read_file", "x", map[string]any{"caminho": path}, "", targets.commandHMAC(path), 0},
		{"mac_exec", long, nil, "echo", targets.commandHMAC(long), int64(len(long))},
	} {
		e, err := targets.begin(t.Context(), actor, "mac", f.tool, f.shell, f.args)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		var signature sql.NullString
		var size sql.NullInt64
		if err := targets.db.QueryRow(`SELECT command,command_hmac,command_bytes FROM ssh_audit WHERE id=?`, e.id).Scan(&got, &signature, &size); err != nil || got != f.want || signature.String != f.hmac || size.Int64 != f.size {
			t.Fatalf("%s: %q %v %v %v", f.tool, got, signature, size, err)
		}
	}
}

func TestRedactionAndAuditRetention(t *testing.T) {
	const example = "echo ghp_abc github_pat_xyz sk-example AKIA0123456789ABCDEF 'Bearer hidden' password='secret value' senha=abc token=xyz fim"
	if redacted := redactSecrets(example); strings.Count(redacted, "[SEGREDO OCULTO]") != 8 || !strings.HasSuffix(redacted, " fim") {
		t.Fatalf("redação incompleta: %q", redacted)
	}
	targets, _ := testTargets(t)
	actor := Actor{Account: "acc_owner", Connection: "conn"}
	if _, err := targets.begin(t.Context(), actor, "mac", "mac_exec", example, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := targets.auditWA(t.Context(), actor, "whatsapp_chat_send_message", "chat", "hash", "executed"); err != nil {
		t.Fatal(err)
	}
	left := func() (n int) {
		if err := targets.db.QueryRow(`SELECT (SELECT COUNT(*) FROM ssh_audit)+(SELECT COUNT(*) FROM whatsapp_audit)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := targets.Expire(time.Now().Add(89 * 24 * time.Hour)); err != nil || left() != 2 {
		t.Fatalf("the audit was deleted early: %d %v", left(), err)
	}
	if err := targets.Expire(time.Now().Add(91 * 24 * time.Hour)); err != nil || left() != 0 {
		t.Fatalf("retention: %d %v", left(), err)
	}
	if _, err := targets.db.Exec(`DROP TABLE ssh_audit`); err != nil {
		t.Fatal(err)
	}
	if targets.Expire(time.Now()) == nil {
		t.Fatal("a failed cleanup is silent")
	}
}

// Arguments reach the machine as data: quoted words, never shell.
func TestCommandsAreQuoted(t *testing.T) {
	for _, f := range []struct {
		tool string
		args map[string]any
		want string // "" when refused
	}{
		{"vm_logs", map[string]any{"vm": "a", "container": "abc;false"}, ""},
		{"vm_logs", map[string]any{"vm": "a", "container": "-f"}, ""},
		{"vm_logs", map[string]any{"vm": "a", "container": "app", "since": "$(id)"}, ""},
		{"vm_logs", map[string]any{"vm": "a", "container": "app-web.1", "linhas": json.Number("501")}, ""},
		{"vm_logs", map[string]any{"vm": "a", "container": "app-web.1", "linhas": json.Number("500"), "since": "2h"}, "'docker' 'logs' '--tail' '500' '--since' '2h' '--' 'app-web.1'"},
		{"vm_status", map[string]any{"vm": "a", "comando": "id"}, ""},
		{"mac_list_dir", map[string]any{"caminho": "relative"}, ""},
		{"mac_list_dir", map[string]any{"caminho": "/a\nb"}, ""},
		{"mac_list_dir", map[string]any{"caminho": "/it's; id"}, `'/bin/ls' '-la' '/it'"'"'s; id'`},
		{"mac_open", map[string]any{"url": "file:///etc/passwd"}, ""},
		{"mac_open", map[string]any{"url": "https://u:p@example.test/"}, ""},
		{"mac_open", map[string]any{"app": "-a"}, ""},
		{"mac_open", map[string]any{"app": "Safari", "url": "https://example.test"}, ""},
		{"mac_open", map[string]any{"url": "https://example.test/'$(id)'"}, `'/usr/bin/open' 'https://example.test/'"'"'$(id)'"'"''`},
		{"mac_exec", map[string]any{"comando": "a\x00b"}, ""},
		{"mac_exec", map[string]any{"comando": "id", "timeout_segundos": json.Number("601")}, ""},
		{"mac_exec", map[string]any{"comando": "echo 'x'"}, `'/bin/bash' '-lc' 'echo '"'"'x'"'"''`},
	} {
		cmd, err := buildCommand(f.tool, f.args)
		if (err != nil) != (f.want == "") || f.want != "" && cmd.shell != f.want {
			t.Errorf("%s %v: %q %v", f.tool, f.args, cmd.shell, err)
		}
	}
}

func TestSettings(t *testing.T) {
	a, _ := TestMachine(t)
	b, _ := TestMachine(t)
	with := func(v map[string]any, extra ...any) map[string]any {
		out := map[string]any{}
		for k, x := range v {
			out[k] = x
		}
		for i := 0; i < len(extra); i += 2 {
			if out[extra[i].(string)] = extra[i+1]; extra[i+1] == nil {
				delete(out, extra[i].(string))
			}
		}
		return out
	}
	load := func(vms ...map[string]any) (*Targets, error) {
		raw, _ := json.Marshal(vms)
		t.Setenv("MEGAMIND_VMS_JSON", string(raw))
		return Load()
	}
	vmA, vmB := with(a, "id", "a", "empresa", "acme"), with(b, "id", "b", "empresa", "acme")
	if got, err := load(vmA, vmB); err != nil || len(got.VMs) != 2 || got.VMs[1].Ref() != "acme:b" || got.Personal() {
		t.Fatalf("%+v %v", got, err)
	}
	copied := filepath.Join(t.TempDir(), "same-key")
	raw, _ := os.ReadFile(a["key_file"].(string))
	_ = os.WriteFile(copied, raw, 0o600)
	for name, vms := range map[string][]map[string]any{
		"no key":               {vmA, with(vmB, "key_file", nil)},
		"same key, other file": {vmA, with(vmB, "key_file", copied)},
		"repeated":             {vmA, with(vmB, "id", "a")},
		"host key of another":  {with(vmA, "known_hosts_entry", b["known_hosts_entry"])},
		"option as host":       {with(vmA, "host", "-oProxyCommand=id")},
		"option as user":       {with(vmA, "user", "-l")},
		"unknown field":        {with(vmA, "password", "x")},
	} {
		if _, err := load(vms...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	t.Setenv("MEGAMIND_VMS_JSON", "")
	mac, _ := json.Marshal(with(a, "owners", []string{"Ana@Example.test"}))
	t.Setenv("MEGAMIND_MAC_JSON", string(mac))
	got, err := Load()
	if err != nil || !got.MacOwner("ana@example.test") || got.MacOwner("bob@example.test") || got.WhatsAppOwner("ana@example.test") || !got.Personal() {
		t.Fatalf("%+v %v", got, err)
	}
	for name, value := range map[string]string{"MEGAMIND_VM_OPERATORS_JSON": `{"acme":["not-an-email"]}`, "MEGAMIND_OWNERS_SYNC_HOOKS_JSON": `{"acme":"relative"}`, "MEGAMIND_WHATSAPP_JSON": `{}`} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := Load(); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// A command on a company's machine holds the lease of this server, which the
// machine reads from its input; the Mac's gets no input at all.
func TestOnlyVMCommandsHoldALease(t *testing.T) {
	input := make(chan string, 1)
	settings, _ := TestMachine(t, func(command string, channel ssh.Channel) {
		first := make([]byte, 1)
		n, _ := io.ReadFull(channel, first)
		input <- string(first[:n])
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
	})
	settings["owners"], settings["id"], settings["empresa"] = []string{"ana@example.com"}, "app", "acme"
	raw, _ := json.Marshal(settings)
	var vm VM
	var mac macConfig
	if json.Unmarshal(raw, &vm) != nil || json.Unmarshal(raw, &mac) != nil {
		t.Fatal("settings")
	}
	key, err := os.ReadFile(vm.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []*sshTarget{&vm.sshTarget, &mac.sshTarget} {
		if target.signer, err = ssh.ParsePrivateKey(key); err != nil {
			t.Fatal(err)
		}
		if err := target.validate(); err != nil {
			t.Fatal(err)
		}
	}
	targets, _ := testTargets(t)
	targets.mac = &mac
	actor := Actor{Account: "acc_owner", Connection: "conn", Record: func(Command) error { return nil },
		Admit: func(ctx context.Context) (context.Context, func(), error) { return ctx, func() {}, nil }}
	if r := targets.RunVM(t.Context(), actor, vm, "vm_exec", map[string]any{"comando": "id"}); r.Failed || <-input != "\n" {
		t.Fatalf("no lease: %+v", r)
	}
	if r := targets.RunMac(t.Context(), actor, "mac_exec", map[string]any{"comando": "id"}); r.Failed || <-input != "" {
		t.Fatalf("the Mac got input: %+v", r)
	}
}
