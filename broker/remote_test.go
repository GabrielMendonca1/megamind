package main

import (
	"bytes"
	"context"

	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func testSSHKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, signer
}

func fakeSSH(t *testing.T, userKey ssh.Signer, stdio ...func(ssh.Channel)) (sshTarget, chan string) {
	t.Helper()
	_, hostKey := testSSHKey(t)
	return fakeSSHWithHostKeys(t, userKey, []ssh.Signer{hostKey}, stdio...)
}

// The first host key is the one pinned by the client.
func fakeSSHWithHostKeys(t *testing.T, userKey ssh.Signer, hostKeys []ssh.Signer, stdio ...func(ssh.Channel)) (sshTarget, chan string) {
	t.Helper()
	var handler func(string, ssh.Channel)
	if len(stdio) > 0 {
		handler = func(_ string, ch ssh.Channel) { stdio[0](ch) }
	}
	return serveTestSSH(t, userKey, hostKeys, handler)
}

func serveTestSSH(t *testing.T, userKey ssh.Signer, hostKeys []ssh.Signer, handler func(string, ssh.Channel)) (sshTarget, chan string) {
	t.Helper()
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != "testuser" || !bytes.Equal(key.Marshal(), userKey.PublicKey().Marshal()) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, nil
	}}
	for _, hostKey := range hostKeys {
		cfg.AddHostKey(hostKey)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	commands := make(chan string, 32)
	var clients sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer clients.Wait()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			clients.Go(func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				wire, channels, requests, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				defer wire.Close()
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					if incoming.ChannelType() != "session" {
						_ = incoming.Reject(ssh.UnknownChannelType, "session required")
						continue
					}
					channel, requests, err := incoming.Accept()
					if err != nil {
						return
					}
					defer channel.Close()
					for req := range requests {
						var exec struct{ Command string }
						if req.Type != "exec" || ssh.Unmarshal(req.Payload, &exec) != nil {
							_ = req.Reply(false, nil)
							continue
						}
						_ = req.Reply(true, nil)
						if handler != nil {
							handler(exec.Command, channel)
							return
						}
						commands <- exec.Command
						if strings.Contains(exec.Command, "sleep fake") {
							continue
						}
						if strings.Contains(exec.Command, "large fake") {
							_, _ = channel.Write(bytes.Repeat([]byte{'x'}, 70<<10))
						} else {
							_, _ = io.WriteString(channel, "saída efêmera\n")
						}
						code := uint32(0)
						if strings.Contains(exec.Command, "exit 7") {
							code = 7
						}
						_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
						return
					}
				}
			})
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
	host, rawPort, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(rawPort)
	target := sshTarget{Host: host, Port: port, User: "testuser", KnownHostsEntry: knownhosts.Line([]string{ln.Addr().String()}, hostKeys[0].PublicKey())}
	return target, commands
}

func TestSSHNegotiatesPinnedHostKey(t *testing.T) {
	_, user := testSSHKey(t)
	_, pinned := testSSHKey(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecdsaHost, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := fakeSSHWithHostKeys(t, user, []ssh.Signer{pinned, ecdsaHost})
	if err := target.validate(); err != nil {
		t.Fatal(err)
	}
	result := runSSH(t.Context(), target, user, "status", sshOutputLimit)
	if result.Problem != "" || result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("pin ED25519 com dois algoritmos: %+v", result)
	}

	t.Run("pin divergente", func(t *testing.T) {
		_, wrong := testSSHKey(t)
		target := target
		target.hostKey = wrong.PublicKey()
		result := runSSH(t.Context(), target, user, "status", sshOutputLimit)
		want := "chave de host não confere com a fixada (esperado " + ssh.FingerprintSHA256(wrong.PublicKey()) + ")"
		if result.Problem != want || result.ExitCode != nil {
			t.Fatalf("diagnóstico do pin: %+v", result)
		}
	})
	t.Run("autenticação recusada", func(t *testing.T) {
		_, wrong := testSSHKey(t)
		result := runSSH(t.Context(), target, wrong, "status", sshOutputLimit)
		if result.Problem != "autenticação recusada para testuser" || result.ExitCode != nil {
			t.Fatalf("diagnóstico da autenticação: %+v", result)
		}
	})
}

func TestSSHFailureDiagnostics(t *testing.T) {
	t.Run("TCP recusado", func(t *testing.T) {
		_, signer := testSSHKey(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		target := sshTarget{address: ln.Addr().String(), hostKey: signer.PublicKey()}
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
		result := runSSH(t.Context(), target, signer, "status", sshOutputLimit)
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

func TestAuthorizedRemoteTools(t *testing.T) {
	private, signer := testSSHKey(t)
	target, commands := fakeSSH(t, signer)
	wrong := target
	_, wrongKey := testSSHKey(t)
	wrong.KnownHostsEntry = knownhosts.Line([]string{net.JoinHostPort(wrong.Host, strconv.Itoa(wrong.Port))}, wrongKey.PublicKey())
	target.KeyFile = writeTestKey(t, private)
	wrongPrivate, _ := testSSHKey(t)
	wrong.KeyFile = writeTestKey(t, wrongPrivate)
	omniPrivate, _ := testSSHKey(t)
	omniTarget := target
	omniTarget.KeyFile = writeTestKey(t, omniPrivate)
	macPrivate, macSigner := testSSHKey(t)
	macTarget, macCommands := fakeSSH(t, macSigner)
	macTarget.KeyFile = writeTestKey(t, macPrivate)
	arca, omni := makeHub(t, "arca"), makeHub(t, "omni")
	for _, h := range []*fakeHub{arca, omni} {
		h.mu.Lock()
		h.access = "fixture-token"
		h.mu.Unlock()
	}
	setJSON := func(name string, data any) { raw, _ := json.Marshal(data); t.Setenv(name, string(raw)) }
	setJSON("BROKER_COMPANIES_JSON", []company{arca.company, omni.company})
	setJSON("BROKER_VMS_JSON", []vmConfig{{sshTarget: target, ID: "app", Company: "arca"}, {sshTarget: wrong, ID: "pin", Company: "arca"}, {sshTarget: omniTarget, ID: "app", Company: "omni"}})
	setJSON("BROKER_MAC_JSON", macConfig{sshTarget: macTarget, Owners: []string{"arca:arca-owner"}})
	setJSON("BROKER_VM_OPERATORS_JSON", map[string][]string{"arca": {"arca-owner"}, "omni": {"omni-owner"}})
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_PERSONAL_PUBLIC_URL", "https://broker.example/pessoal")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(c)
	if err != nil {
		t.Fatal(err)
	}
	defer b.db.Close()
	handler := b.handler()
	personalOperator := seedRemoteGrant(t, b, arca.company, "", b.personal)
	personalNonOwner := seedRemoteGrant(t, b, arca.company, "not-operator", b.personal)
	operator := seedRemoteGrant(t, b, arca.company, "")
	nonOperator := seedRemoteGrant(t, b, arca.company, "not-operator")
	notOwner := seedRemoteGrant(t, b, omni.company, "")
	rpc := func(token, method, name string, args map[string]any) json.RawMessage {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": callParams{Name: name, Arguments: args}})
		path := "/mcp"
		if token == personalOperator || token == personalNonOwner {
			path = "/pessoal/mcp"
		}
		req := httptest.NewRequest("POST", path, bytes.NewReader(raw))
		if path == "/pessoal/mcp" {
			req.Header.Set("X-Megamind-Route", "pessoal")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("MCP status: %d", w.Code)
		}
		got := jsonAs[struct{ Result json.RawMessage }](t, w.Body.Bytes())
		if got.Result == nil {
			t.Fatalf("MCP sem resultado: %s", w.Body)
		}
		return got.Result
	}
	list := func(token string) []string {
		result := jsonAs[struct{ Tools []struct{ Name string } }](t, rpc(token, "tools/list", "", nil))
		names := []string{}
		for _, tool := range result.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
	call := func(token, name string, args map[string]any) (string, bool) {
		out := jsonAs[struct {
			Error   bool `json:"isError"`
			Content []struct{ Text string }
		}](t, rpc(token, "tools/call", name, args))
		if len(out.Content) != 1 {
			t.Fatalf("conteúdo inválido: %+v", out)
		}
		return out.Content[0].Text, out.Error
	}
	for range 32 {
		b.hubCalls <- struct{}{}
	}
	for range 4 {
		b.identityCalls <- struct{}{}
	}
	released := make(chan struct{})
	go func() { time.Sleep(100 * time.Millisecond); <-b.identityCalls; close(released) }()
	out, fail := call(operator, "vm_status", map[string]any{"vm": "arca:app"})
	<-released
	for range 3 {
		<-b.identityCalls
	}
	for range 32 {
		<-b.hubCalls
	}
	if fail {
		t.Fatalf("pool de identidade não isolado ou sem espera: %s", out)
	}
	if cmd := <-commands; cmd != vmStatusCommand {
		t.Fatalf("vm_status: %s", cmd)
	}
	assertHints(t, rpc(operator, "tools/list", "", nil), map[string][2]bool{"vms": {true, false}, "vm_status": {true, false}, "vm_logs": {true, false}, "vm_exec": {false, true}, "empresas": {true, false}, "read_inbox": {true, false}, "reply_request": {false, false}})
	assertHints(t, rpc(personalOperator, "tools/list", "", nil), map[string][2]bool{"mac_list_dir": {true, false}, "mac_read_file": {true, false}, "mac_exec": {false, true}, "mac_open": {false, true}})
	if names := list(operator); !slices.Contains(names, "vm_exec") || slices.ContainsFunc(names, isPersonalTool) {
		t.Fatalf("Megamind tools: %v", names)
	}
	if names := list(personalOperator); len(names) != 4 || !slices.Contains(names, "mac_exec") {
		t.Fatalf("Pessoal tools: %v", names)
	}
	if out, fail := call(operator, "mac_exec", nil); !fail || !strings.Contains(out, "desconhecida") {
		t.Fatalf("Mac no Megamind: %s", out)
	}
	if out, fail := call(personalOperator, "vms", nil); !fail || !strings.Contains(out, "desconhecida") {
		t.Fatalf("VM no Pessoal: %s", out)
	}
	if names := list(nonOperator); slices.ContainsFunc(names, isRemoteTool) {
		t.Fatalf("tools SSH visíveis a não operador: %v", names)
	}
	if names := list(notOwner); !slices.Contains(names, "vm_exec") || slices.Contains(names, "mac_exec") {
		t.Fatalf("permissão Mac: %v", names)
	}
	if out, fail := call(operator, "vms", nil); fail || !strings.Contains(out, "arca:app") || strings.Contains(out, "omni:") {
		t.Fatalf("escopo de VMs: %s", out)
	}
	for _, tc := range []struct{ token, tool, vm string }{{operator, "vm_status", "omni:app"}, {nonOperator, "vm_status", "arca:app"}, {personalNonOwner, "mac_exec", ""}} {
		if out, fail := call(tc.token, tc.tool, map[string]any{"vm": tc.vm}); !fail || !strings.Contains(out, "autorizad") {
			t.Fatalf("chamada deveria ser negada: %s", out)
		}
	}
	for _, name := range []string{"vms", "vm_status", "mac_list_dir", "mac_exec"} {
		args := map[string]any{}
		switch name {
		case "vm_status":
			args["vm"] = "arca:app"
		case "mac_list_dir":
			args["caminho"] = "/tmp"
		case "mac_exec":
			args["comando"] = "echo not-run"
		}
		arca.mu.Lock()
		arca.ownerOverride = "other-owner"
		arca.mu.Unlock()
		token := operator
		if isPersonalTool(name) {
			token = personalOperator
		}
		if out, fail := call(token, name, args); !fail {
			t.Fatalf("%s permitiu identidade divergente: %s", name, out)
		}
		arca.mu.Lock()
		arca.ownerOverride = ""
		arca.mu.Unlock()
	}
	if out, fail := call(operator, "vm_status", map[string]any{"vm": "arca:pin"}); !fail || !strings.Contains(out, "chave de host") {
		t.Fatalf("pin incorreto não rejeitado: %s", out)
	}
	if out, fail := call(operator, "vm_logs", map[string]any{"vm": "arca:app", "container": "abc;false"}); !fail {
		t.Fatalf("container inválido não foi rejeitado: %s", out)
	}
	select {
	case cmd := <-commands:
		t.Fatalf("SSH executou chamada negada: %s", cmd)
	default:
	}
	if out, fail := call(operator, "vm_logs", map[string]any{"vm": "arca:app", "container": "app-web.1", "linhas": 500, "since": "2h"}); fail {
		t.Fatal(out)
	}
	if cmd := <-commands; cmd != "'docker' 'logs' '--tail' '500' '--since' '2h' '--' 'app-web.1'" {
		t.Fatalf("comando de logs: %s", cmd)
	}
	out, fail = call(operator, "vm_exec", map[string]any{"vm": "arca:app", "comando": "large fake; echo ghp_fixture_segredo senha=redactme; exit 7"})
	large := jsonAs[sshResult](t, []byte(out))
	if !fail || large.ExitCode == nil || *large.ExitCode != 7 || !large.Truncated || large.Warning == "" || len(large.Stdout) != 64<<10 || large.Bytes != 70<<10 {
		t.Fatalf("limites da saída: tamanho=%d total=%d código=%v", len(large.Stdout), large.Bytes, large.ExitCode)
	}
	if cmd := <-commands; cmd != shellCmd("sudo", "-n", "bash", "-c", vmLeaseScript, "megamind-vm", "large fake; echo ghp_fixture_segredo senha=redactme; exit 7", "60") {
		t.Fatalf("comando não delegado ao sudo: %s", cmd)
	}
	start := time.Now()
	out, fail = call(personalOperator, "mac_exec", map[string]any{"comando": "sleep fake", "timeout_segundos": 1})
	if !fail || !strings.Contains(out, "Tempo limite") || time.Since(start) > 4*time.Second {
		t.Fatalf("timeout não aplicado: %s", out)
	}
	if cmd := <-macCommands; cmd != "'/bin/bash' '-lc' 'sleep fake'" {
		t.Fatalf("exec do Mac deveria ser sem sudo: %s", cmd)
	}
	if out, fail := call(personalOperator, "mac_open", map[string]any{"url": "file:///etc/passwd"}); !fail {
		t.Fatalf("mac_open aceitou protocolo inválido: %s", out)
	}
	disk, err := os.ReadFile(c.db)
	if err != nil || bytes.Contains(disk, []byte("saída efêmera")) {
		t.Fatal("saída SSH não deve existir no SQLite")
	}
	var count, exit, size, duration int
	var who, empresa, vm, command, tool, stamp string
	err = b.db.QueryRow(`SELECT timestamp,hub_user,empresa,vm,tool,command,exit_code,output_bytes,duration_ms FROM ssh_audit WHERE tool='vm_exec'`).Scan(&stamp, &who, &empresa, &vm, &tool, &command, &exit, &size, &duration)
	if err != nil || who != "arca-owner" || empresa != "arca" || vm != "arca:app" || tool != "vm_exec" || command != "large" || exit != 7 || size != 70<<10 || duration < 0 || stamp == "" {
		t.Fatalf("auditoria inválida: %v", err)
	}
	if err := b.db.QueryRow(`SELECT count(*) FROM ssh_audit WHERE tool='mac_exec' AND duration_ms>=900 AND exit_code IS NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("auditoria de timeout: %d, %v", count, err)
	}
	arca.mu.Lock()
	arca.revoked = true
	arca.mu.Unlock()
	if out, fail := call(operator, "vm_status", map[string]any{"vm": "arca:app"}); !fail || !strings.Contains(out, "Reconecte") {
		t.Fatalf("revogação não cortou SSH: %s", out)
	}
}

func TestSSHConcurrencyAndRateLimits(t *testing.T) {
	limiter := &remoteLimiter{}
	users := []string{"arca:owner"}
	now := time.Now()
	take := func(target string) func() {
		t.Helper()
		done, ok := limiter.acquire(target, users, now)
		if !ok {
			t.Fatal("slot recusado")
		}
		return done
	}
	reject := func(target string) {
		t.Helper()
		if done, ok := limiter.acquire(target, users, now); ok {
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

func seedRemoteGrant(t *testing.T, b *broker, c company, user string, connectors ...connector) string {
	t.Helper()
	conn := b.megamind()
	if len(connectors) > 0 {
		conn = connectors[0]
	}
	ctx := context.WithValue(t.Context(), connectorKey{}, conn)
	client := randomSecret()
	if _, err := b.db.Exec(`INSERT INTO clients(id,name,redirects,refresh,audience) VALUES(?,?,?,?,?)`, client, "SSH tool fixture", `["`+claude+`"]`, false, conn.resource()); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`INSERT INTO client_pending(client,created) VALUES(?,?)`, client, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	// Verify the same server-derived owner_id that the OAuth callback stores.
	who := b.identify(t.Context(), c, "fixture-token")
	if who.UserID != c.ID+"-owner" {
		t.Fatalf("owner_id do hub não encontrado: %+v", who)
	}
	if user != "" {
		who.UserID = user
	}
	req := httptest.NewRequestWithContext(ctx, "GET", "/oauth/hub-callback", nil)
	code, err := b.saveFlow(req, &flow{client: client, redirect: claude, challenge: pkce, links: map[string]hubLink{c.ID: {Access: "fixture-token", Identity: who}}})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := b.redeem(ctx, client, code, claude, verifier)
	if err != nil {
		t.Fatal(err)
	}
	return tok.Access
}

func assertHints(t *testing.T, raw []byte, expected map[string][2]bool) {
	t.Helper()
	catalog := jsonAs[struct {
		Tools []struct {
			Name        string
			Annotations map[string]bool
		}
	}](t, raw)
	found := map[string]bool{}
	for _, tool := range catalog.Tools {
		want, ok := expected[tool.Name]
		if !ok {
			continue
		}
		read, hasRead := tool.Annotations["readOnlyHint"]
		destructive, hasDestructive := tool.Annotations["destructiveHint"]
		if !hasRead || !hasDestructive || read != want[0] || destructive != want[1] {
			t.Fatalf("annotations %s: %v", tool.Name, tool.Annotations)
		}
		found[tool.Name] = true
	}
	if len(found) != len(expected) {
		t.Fatalf("tools ausentes: esperado %v, encontrado %v", expected, found)
	}
}

func TestExplicitSSHKeysRequireDistinctKeysForAllTargets(t *testing.T) {
	key, signer := testSSHKey(t)
	target, _ := fakeSSH(t, signer)
	write := func(raw []byte, name string) string {
		t.Helper()
		file := t.TempDir() + "/" + name
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	encoded := func(key ed25519.PrivateKey) []byte {
		t.Helper()
		p, err := ssh.MarshalPrivateKey(key, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(p)
	}
	raw := encoded(key)
	a, b := target, target
	a.KeyFile = write(raw, "a")
	use := func() {
		data, _ := json.Marshal([]vmConfig{{sshTarget: a, ID: "a", Company: "arca"}, {sshTarget: b, ID: "b", Company: "arca"}})
		t.Setenv("BROKER_VMS_JSON", string(data))
	}
	use()
	if _, err := loadRemote(map[string]bool{"arca": true}); err == nil || !strings.Contains(err.Error(), "todos os alvos") {
		t.Fatalf("fallback misturado: %v", err)
	}
	b.KeyFile = write(raw, "different-file")
	use()
	if _, err := loadRemote(map[string]bool{"arca": true}); err == nil || !strings.Contains(err.Error(), "distinta") {
		t.Fatalf("chave duplicada em arquivos distintos: %v", err)
	}
	second, _ := testSSHKey(t)
	b.KeyFile = write(encoded(second), "b")
	use()
	if _, err := loadRemote(map[string]bool{"arca": true}); err != nil {
		t.Fatal(err)
	}
}

func writeTestKey(t *testing.T, key ed25519.PrivateKey) string {
	t.Helper()
	pemBlock, err := ssh.MarshalPrivateKey(key, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	file := t.TempDir() + "/ssh"
	if err := os.WriteFile(file, pem.EncodeToMemory(pemBlock), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}
