package main

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"

	"testing"
	"time"
)

func TestDCRAndPendingFlowLimits(t *testing.T) {
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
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
	h := b.handler()
	call := func(method, target, body, ip string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.RemoteAddr = ip + ":1234"
		if method == "POST" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	register := func(ip string) string {
		t.Helper()
		w := call("POST", "/oauth/register", `{"redirect_uris":["`+claude+`"]}`, ip)
		if w.Code != 201 {
			t.Fatalf("DCR: %d %s", w.Code, w.Body)
		}
		return jsonAs[registered](t, w.Body.Bytes()).ID
	}
	auth := func(id, ip string) int {
		q := url.Values{"client_id": {id}, "redirect_uri": {claude}, "response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {pkce}}
		return call("GET", "/oauth/authorize?"+q.Encode(), "", ip).Code
	}
	kept := register("192.0.2.1")
	protected := register("192.0.2.1")
	if auth(protected, "192.0.2.240") != 303 {
		t.Fatal("não abriu fluxo protegido")
	}
	oldest := register("192.0.2.1")
	if _, err = b.db.Exec(`INSERT INTO grants(id,client,expires) VALUES(?,?,?)`, randomSecret(), kept, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	for i := range pendingDCR {
		register("192.0.2." + strconv.Itoa(10+i/10))
	}
	var count int
	if err = b.db.QueryRow(`SELECT count(*) FROM clients`).Scan(&count); err != nil || count != pendingDCR+1 {
		t.Fatalf("limite DCR: %d %v", count, err)
	}
	if auth(oldest, "192.0.2.1") != 400 {
		t.Fatal("registro pendente mais antigo não foi removido")
	}
	expiring := register("192.0.2.2")
	if _, err = b.db.Exec(`UPDATE client_pending SET created=? WHERE client=?`, time.Now().Add(-time.Hour-time.Second).Unix(), expiring); err != nil {
		t.Fatal(err)
	}
	if auth(expiring, "192.0.2.1") != 400 {
		t.Fatal("DCR expirado foi aceito")
	}
	b.sweep(t.Context(), time.Now())
	if err = b.db.QueryRow(`SELECT count(*) FROM clients WHERE id=?`, expiring).Scan(&count); err != nil || count != 0 {
		t.Fatalf("limpeza DCR: %d %v", count, err)
	}
	for range 20 {
		if auth(kept, "192.0.2.1") != http.StatusSeeOther {
			t.Fatal("cliente ativo foi removido")
		}
	}
	if auth(kept, "192.0.2.2") != 429 {
		t.Fatal("limite por client_id não aplicado")
	}
	second := register("192.0.2.2")
	for range 10 {
		if auth(second, "192.0.2.1") != 303 {
			t.Fatal("limitado cedo por IP")
		}
	}
	if auth(second, "192.0.2.1") != 429 || auth(second, "192.0.2.2") != 303 {
		t.Fatal("limite por IP incorreto")
	}
	rows, err := b.db.Query(`SELECT id FROM clients c WHERE NOT EXISTS(SELECT 1 FROM grants WHERE client=c.id) AND c.id NOT IN (?,?)`, protected, second)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	for i, id := range ids {
		if auth(id, "192.0.3."+strconv.Itoa(10+i/10)) != 303 {
			t.Fatal("fluxo não foi aberto")
		}
	}
	w := call("POST", "/oauth/register", `{"redirect_uris":["`+claude+`"]}`, "192.0.4.1")
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("DCR sem capacidade: %d %s", w.Code, w.Body)
	}
	if auth(protected, "192.0.4.2") != 303 {
		t.Fatal("DCR despejou cliente com fluxo aberto")
	}

}

func TestRedactionAndAuditRetention(t *testing.T) {
	const example = "echo ghp_abc github_pat_xyz sk-example AKIA0123456789ABCDEF 'Bearer hidden' password='secret value' senha=abc token=xyz fim"
	redacted := redactSecrets(example)
	if strings.Count(redacted, "[SEGREDO OCULTO]") != 8 || !strings.HasSuffix(redacted, " fim") {
		t.Fatalf("redação incompleta: %q", redacted)
	}
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.db.Close()
	_, _, err = b.beginRemoteAudit(t.Context(), remoteActor{cfg.companies[0], "id"}, "target", "vm_exec", example, nil)
	if err != nil {
		t.Fatal(err)
	}
	fullCommand := "echo abcdefghijklmnopqrstu+zz /usr/local/bin/my-long-command " + strings.Repeat("é ", 2200) + "original"
	auditID, _, err := b.beginRemoteAudit(t.Context(), remoteActor{cfg.companies[0], "id"}, "target", "mac_exec", fullCommand, nil)
	if err != nil {
		t.Fatal(err)
	}
	var stored, signature string
	var size int
	if err = b.db.QueryRow(`SELECT command,command_hmac,command_bytes FROM ssh_audit WHERE id=?`, auditID).Scan(&stored, &signature, &size); err != nil || size != len(fullCommand) || stored != "echo" || signature != b.commandHMAC(fullCommand) || signature == b.commandHMAC(stored) {
		t.Fatalf("auditoria truncada/assinada incorretamente: comprimento=%d err=%v", len(stored), err)
	}
	if _, err = b.db.Exec(`INSERT INTO whatsapp_send_audit(timestamp,owner,tool,recipient,text_hash,outcome) VALUES(?,?,?,?,?,?)`, time.Now().Unix(), "arca:id", "whatsapp_chat_send_message", "chat", "hash", "executed"); err != nil {
		t.Fatal(err)
	}
	b.sweep(t.Context(), time.Now().Add(91*24*time.Hour))
	var remain int
	if err = b.db.QueryRow(`SELECT (SELECT COUNT(*) FROM ssh_audit)+(SELECT COUNT(*) FROM whatsapp_send_audit)`).Scan(&remain); err != nil || remain != 0 {
		t.Fatalf("retenção: %d %v", remain, err)
	}
	if _, err = b.db.Exec(`DROP TABLE ssh_audit`); err != nil {
		t.Fatal(err)
	}
	b.sweep(t.Context(), time.Now())
	rec := httptest.NewRecorder()
	b.handler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if got := jsonAs[map[string]any](t, rec.Body.Bytes())["audit_purge_errors_total"]; rec.Code != 200 || got != float64(1) {
		t.Fatalf("contador de expurgo: %d %v", rec.Code, got)
	}

}
