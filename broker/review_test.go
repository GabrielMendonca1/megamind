package main

import (
	"context"
	"time"

	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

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

func TestRemovedSSHKeyFallback(t *testing.T) {
	t.Setenv("BROKER_SSH_KEY_FILE", "")
	if _, err := loadRemote(nil); err == nil || !strings.Contains(err.Error(), "BROKER_SSH_KEY_FILE") {
		t.Fatalf("obsolete env accepted: %v", err)
	}
}

func reviewBroker(t *testing.T, hubs ...company) *broker {
	t.Helper()
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	if len(hubs) != 0 {
		data, _ := json.Marshal(hubs)
		t.Setenv("BROKER_COMPANIES_JSON", string(data))
	}
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.db.Close() })
	return b
}

func TestReservedHelloRefreshAfterOrdinaryPoolRefusal(t *testing.T) {
	hub := makeHub(t, "arca")
	hub.mu.Lock()
	hub.access = "fixture-token"
	hub.refresh = "fixture-refresh"
	hub.mu.Unlock()
	b := reviewBroker(t, hub.company)
	token := seedRemoteGrant(t, b, hub.company, "")
	var grant string
	if err := b.db.QueryRow(`SELECT grant_id FROM tokens WHERE hash=?`, digest(token)).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	link, err := b.getLink(t.Context(), grant, hub.company)
	if err != nil {
		t.Fatal(err)
	}
	link.Refresh = "fixture-refresh"
	link.Client = hub.client
	link.TokenEndpoint = hub.Issuer + "/discovered/token"
	sealed, err := b.seal(grant, hub.company, link)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.db.Exec(`UPDATE links SET sealed=? WHERE grant_id=?`, sealed, grant); err != nil {
		t.Fatal(err)
	}
	hub.mu.Lock()
	hub.expired = true
	hub.mu.Unlock()
	// A regular call reaches the hub and gets 401 just before the pool fills.
	if _, status := b.hubRPC(t.Context(), hub.company, link.Access, "ping", nil); status != http.StatusUnauthorized {
		t.Fatalf("status = %d", status)
	}
	for range maxHubCalls {
		b.hubCalls <- struct{}{}
	}
	for range cap(b.refreshCalls[0]) {
		b.refreshCalls[0] <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err = b.refreshLink(ctx, grant, hub.company, link.Access); err != errHubBusy {
		t.Fatalf("recusa local mal classificada: %v", err)
	}
	for range cap(b.refreshCalls[0]) {
		<-b.refreshCalls[0]
	}
	actor, err := b.liveRemoteActor(t.Context(), grant, []remoteActor{{hub.company, "arca-owner"}})
	if err != nil || actor.id != "arca-owner" {
		t.Fatalf("hello reservado falhou: %v", err)
	}
	hub.mu.Lock()
	attempts := hub.refreshAttempts
	hub.mu.Unlock()
	if attempts != 1 {
		t.Fatalf("refresh deve chegar ao hub apenas pelo pool reservado: %d", attempts)
	}
	var count int
	if err = b.db.QueryRow(`SELECT count(*) FROM hub_refresh_backoff`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("recusa local gravou backoff: %d %v", count, err)
	}
}

func TestAuditMigratesLegacyPreview(t *testing.T) {
	b := reviewBroker(t)
	if _, err := b.db.Exec(`ALTER TABLE ssh_audit DROP COLUMN metadata_only; ALTER TABLE ssh_audit DROP COLUMN command_bytes; INSERT INTO ssh_audit(timestamp,hub_user,empresa,vm,tool,command,command_hmac) VALUES('time','user','arca','host','vm_exec','git status very-private','existing-hmac')`); err != nil {
		t.Fatal(err)
	}
	if err := b.migrateSSHAudit(); err != nil {
		t.Fatal(err)
	}
	var command, signature string
	var size sql.NullInt64
	if err := b.db.QueryRow(`SELECT command,command_hmac,command_bytes FROM ssh_audit`).Scan(&command, &signature, &size); err != nil || command != "git" || signature != "existing-hmac" || size.Valid {
		t.Fatalf("migração: %q %q %v %v", command, signature, size, err)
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
		if got, id := waOutcome("chat_send_message", hubReply{Result: json.RawMessage(tc.raw)}); got != tc.outcome || id != tc.id {
			t.Errorf("outcome %s: %s %q", tc.raw, got, id)
		}
	}
	if got, _ := waOutcome("chat_send_message", hubReply{Error: json.RawMessage(`{"code":-32603}`)}); got != "failed" {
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

func TestMacAuditStoresOnlyMetadata(t *testing.T) {
	b := reviewBroker(t)
	actor := remoteActor{b.companies[0], "owner"}
	path := "/private/Alice's notes.txt"
	rawURL := "https://example.test:8443/private?token=abc#x"
	openURL := shellCmd("/usr/bin/open", rawURL)
	directory := shellCmd("/bin/ls", "-la", path)
	file := "[ -f " + shellCmd(path) + " ] && " + shellCmd("/usr/bin/head", "-c", "262145", path)
	fixtures := []struct {
		tool, shell string
		args        map[string]any
		want, hmac  string
	}{
		{"mac_open", openURL, map[string]any{"url": rawURL}, "https://example.test", ""},
		{"mac_open", shellCmd("/usr/bin/open", "-a", "Safari"), map[string]any{"app": "Safari"}, "Safari", ""},
		{"mac_list_dir", directory, map[string]any{"caminho": path}, "", b.commandHMAC(path)},
		{"mac_read_file", file, map[string]any{"caminho": path}, "", b.commandHMAC(path)},
	}
	check := func(id int64, want, hmac string) {
		t.Helper()
		var got string
		var signature sql.NullString
		var size sql.NullInt64
		if err := b.db.QueryRow(`SELECT command,command_hmac,command_bytes FROM ssh_audit WHERE id=?`, id).Scan(&got, &signature, &size); err != nil || got != want || signature.String != hmac || signature.Valid != (hmac != "") || size.Valid {
			t.Fatalf("auditoria Mac: %q, HMAC válido %t, tamanho %v, erro %v", got, signature.Valid, size, err)
		}
	}
	for _, f := range fixtures {
		id, _, err := b.beginRemoteAudit(t.Context(), actor, "mac", f.tool, f.shell, f.args)
		if err != nil {
			t.Fatal(err)
		}
		check(id, f.want, f.hmac)
	}
	if _, err := b.db.Exec(`DELETE FROM ssh_audit; ALTER TABLE ssh_audit DROP COLUMN metadata_only`); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures {
		if _, err := b.db.Exec(`INSERT INTO ssh_audit(timestamp,hub_user,empresa,vm,tool,command) VALUES('time','owner','arca','mac',?,?)`, f.tool, f.shell); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.migrateSSHAudit(); err != nil {
		t.Fatal(err)
	}
	for i, f := range fixtures {
		check(int64(i+1), f.want, f.hmac)
	}
}

func TestWhatsAppGarimeOutcomes(t *testing.T) {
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
		if outcome, id := waOutcome(tc.tool, hubReply{Result: json.RawMessage(tc.result)}); outcome != tc.outcome || id != tc.id {
			t.Errorf("%s %s: got (%q, %q), want (%q, %q)", tc.tool, tc.result, outcome, id, tc.outcome, tc.id)
		}
	}
}
