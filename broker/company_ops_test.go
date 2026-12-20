package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCompanyVMAdmissionAndRemoval(t *testing.T) {
	arca := makeHub(t, "arca")
	omni := makeHub(t, "omni")
	arca.access = "fixture-token"
	omni.access = "fixture-token"
	const p3 = "p3-creator"
	token := strings.Repeat("a", 32)
	otherToken := strings.Repeat("b", 32)
	events := make(chan string, 8)
	var enforced, active atomic.Bool
	active.Store(true)
	var revision atomic.Int64
	revision.Store(1)
	var checked atomic.Int64
	delivered := make(chan vmActivity, 16)
	var attempts atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/arca/broker/") {
			arca.serve(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "bad tenant token", 401)
			return
		}
		switch r.URL.Path {
		case "/api/arca/broker/check":
			var in struct {
				User string `json:"user"`
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil {
				http.Error(w, "bad body", 400)
				return
			}
			w.Header().Set("X-Megamind-Directory-Enforced", fmt.Sprint(enforced.Load()))
			checked.Add(1)
			sendJSON(w, 200, map[string]any{"active": active.Load() && in.User == p3, "rev": revision.Load()})
		case "/api/arca/broker/events":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: ready\ndata: {}\n\n")
			w.(http.Flusher).Flush()
			tick := time.NewTicker(200 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case line := <-events:
					fmt.Fprint(w, line)
				case <-tick.C:
					fmt.Fprint(w, ": heartbeat\n\n")
				}
				w.(http.Flusher).Flush()
			}
		case "/api/arca/broker/activity":
			var row vmActivity
			if json.NewDecoder(r.Body).Decode(&row) != nil {
				http.Error(w, "bad activity", 400)
				return
			}
			delivered <- row
			if attempts.Add(1) == 1 {
				http.Error(w, "try again", 503)
				return
			}
			w.WriteHeader(200)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()
	arca.Issuer = hub.URL
	arca.MCP = hub.URL + arca.Prefix + "/mcp"
	private, signer := testSSHKey(t)
	target, commands := fakeSSH(t, signer)
	target.KeyFile = writeTestKey(t, private)
	otherPrivate, _ := testSSHKey(t)
	other := target
	other.KeyFile = writeTestKey(t, otherPrivate)
	setJSON := func(name string, value any) { data, _ := json.Marshal(value); t.Setenv(name, string(data)) }
	setJSON("BROKER_COMPANIES_JSON", []company{arca.company, omni.company})
	setJSON("BROKER_HUB_SERVICE_TOKENS_JSON", map[string]string{"arca": token, "omni": otherToken})
	setJSON("BROKER_VM_OPERATORS_JSON", map[string][]string{"arca": {"arca-owner"}})
	setJSON("BROKER_VMS_JSON", []vmConfig{{sshTarget: target, ID: "app", Company: "arca", Label: "ARCA app"}, {sshTarget: other, ID: "app", Company: "omni"}})
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/test.sqlite")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(c)
	if err != nil {
		t.Fatal(err)
	}
	defer b.db.Close()
	member := seedRemoteGrant(t, b, arca.company, p3)
	legacy := seedRemoteGrant(t, b, arca.company, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Start the same long-lived subscriber used by main. Use an explicit done
	// channel so test shutdown does not race DB cleanup.
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = b.followVMEvents(ctx, arca.company) }()
	defer func() { cancel(); <-stopped }()
	handler := b.handler()
	type result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	rpc := func(auth, name string, args map[string]any) result {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": callParams{Name: name, Arguments: args}})
		req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+auth)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var payload struct {
			Result *result `json:"result"`
		}
		if json.Unmarshal(w.Body.Bytes(), &payload) != nil || payload.Result == nil {
			return result{IsError: true}
		}
		return *payload.Result
	}
	if got := rpc(member, "vms", nil); !got.IsError {
		t.Fatal("non-operator gained legacy visibility")
	}
	if got := rpc(legacy, "vms", nil); got.IsError {
		t.Fatal("legacy operator lost visibility")
	}
	enforced.Store(true)
	if got := rpc(member, "vms", nil); got.IsError || len(got.Content) != 1 || !strings.Contains(got.Content[0].Text, "arca:app") || strings.Contains(got.Content[0].Text, "omni:app") {
		t.Fatalf("unexpected VM visibility: %+v", got)
	}
	run := func(vm, command string) result {
		return rpc(member, "vm_exec", map[string]any{"vm": vm, "comando": command})
	}
	if !run("omni:app", "echo inaccessible").IsError {
		t.Fatal("cross-company VM admitted")
	}
	done := make(chan result, 1)
	go func() { done <- run("arca:app", "sleep fake token=fixture-secret") }()
	select {
	case command := <-commands:
		if !strings.Contains(command, "sleep fake") || !strings.Contains(command, "megamind-vm") {
			t.Fatalf("unsupervised command: %s", command)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("active member never reached SSH")
	}
	active.Store(false)
	revision.Store(2)
	events <- fmt.Sprintf("id: 1\nevent: member_removed\ndata: {\"user\":%q,\"rev\":2}\n\n", p3)
	select {
	case got := <-done:
		if !got.IsError || !strings.Contains(got.Content[0].Text, "cancelada") {
			t.Fatalf("execution not cancelled: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("removal did not cancel SSH")
	}
	if !run("arca:app", "echo removed").IsError {
		t.Fatal("removed member admitted")
	}
	active.Store(true)
	revision.Store(2)
	if !run("arca:app", "echo stale").IsError {
		t.Fatal("stale live response admitted")
	}
	revision.Store(3)
	// The fake SSH peer closes immediately after exit-status. Some runs race
	// that close against the lease heartbeat and report EOF after execution.
	_ = run("arca:app", "echo reactivated")
	select {
	case command := <-commands:
		if !strings.Contains(command, "echo reactivated") {
			t.Fatal("unexpected SSH command")
		}
	case <-time.After(time.Second):
		t.Fatal("newer live revision never reached SSH")
	}
	if checked.Load() < 6 {
		t.Fatal("membership checks were not live")
	}
	b.deliverVMActivity(ctx, arca.company)
	b.deliverVMActivity(ctx, arca.company)
	first, second := <-delivered, <-delivered
	if first.ID == "" || first.ID != second.ID || first.Preview != "sleep" || len(first.HMAC) != 64 {
		t.Fatalf("activity lost idempotency or redaction: %+v / %+v", first, second)
	}
	if first.Phase != "start" || first.Company != "arca" || first.User != p3 || first.VM != "arca:app" || first.Execution != first.ID || first.Command != "sleep fake token=fixture-secret" {
		t.Fatal("incomplete start audit event")
	}
	finished := <-delivered
	if finished.Phase != "finish" || finished.Execution != first.ID || finished.ID == first.ID || finished.Ended == "" || finished.Command != first.Command {
		t.Fatal("incomplete finish audit event")
	}
	if _, err := b.db.Exec(`DELETE FROM vm_exec_audit`); err == nil {
		t.Fatal("audit ledger permitted deletion")
	}
	req := httptest.NewRequest("GET", "/service/arca/vms", nil)
	req.Header.Set("Authorization", "Bearer "+otherToken)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("wrong tenant service credential: %d", w.Code)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "ARCA app") || strings.Contains(w.Body.String(), "omni:app") {
		t.Fatalf("bad tenant VM projection: %s", w.Body.String())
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
	if err := cmd.Wait(); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("foreground process did not die promptly on EOF: %s, %v", time.Since(start), err)
	}
}

// leaseRun runs the remote lease script locally, feeding the lease like the broker.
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
