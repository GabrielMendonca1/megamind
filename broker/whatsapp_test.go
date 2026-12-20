package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestWhatsAppOverSSH(t *testing.T) {
	private, signer := testSSHKey(t)
	var sends, listCalls, preparations atomic.Int32
	target, _ := fakeSSH(t, signer, func(channel ssh.Channel) {
		scanner := bufio.NewScanner(channel)
		enc := json.NewEncoder(channel)
		stage := 0
		for scanner.Scan() {
			var req rpcRequest
			if json.Unmarshal(scanner.Bytes(), &req) != nil || req.JSONRPC != "2.0" {
				return
			}
			var result any
			switch req.Method {
			case "initialize":
				if stage != 0 || !bytes.Contains(req.Params, []byte("2025-06-18")) {
					return
				}
				stage = 1
				result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "serverInfo": map[string]string{"name": "fake-wa", "version": "1"}}
			case "notifications/initialized":
				if stage != 1 || req.ID != nil {
					return
				}
				stage = 2
				continue
			case "tools/list":
				if stage != 2 {
					return
				}
				listCalls.Add(1)
				makeTool := func(name string, props map[string]any) map[string]any {
					if props == nil {
						props = map[string]any{}
					}
					return map[string]any{"name": name, "inputSchema": map[string]any{"type": "object", "properties": props, "additionalProperties": false}}
				}
				str := map[string]any{"type": "string"}
				read := makeTool("chat_history", map[string]any{"chat_id": str, "options": map[string]any{"type": "object", "properties": map[string]any{"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 10}, "order": map[string]any{"enum": []string{"asc", "desc"}}}, "additionalProperties": false}})
				result = map[string]any{"tools": []any{read, makeTool("chat_send_message", map[string]any{"chat_id": str, "account": str, "text": map[string]any{"type": "string", "maxLength": 32}}), makeTool("whatsapp_accounts", nil), makeTool("chat_details", map[string]any{"chat_id": str, "account": str}), makeTool("search_messages", map[string]any{"bad": map[string]string{"$ref": "https://forbidden.example/schema"}})}}
			case "tools/call":
				if stage != 2 {
					return
				}
				var p callParams
				if json.Unmarshal(req.Params, &p) != nil {
					return
				}
				switch p.Name {
				case "chat_history":
					switch p.Arguments["chat_id"] {
					case "tool-error":
						result = textResult("histórico indisponível", true)
						break
					case "rpc-error":
						if enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32603, "message": "histórico indisponível"}}) != nil {
							return
						}
						continue
					case "chat-1":
						result = map[string]any{"content": []any{map[string]string{"type": "text", "text": "histórico preservado"}}, "structuredContent": map[string]any{"items": []string{"mensagem"}}}
					default:
						return
					}
				case "whatsapp_accounts":
					preparations.Add(1)
					result = remoteResult(map[string]any{"whatsapp_accounts": []map[string]string{{"account": "personal"}}}, false)
				case "chat_details":
					if p.Arguments["chat_id"] != "chat-1" {
						return
					}
					result = remoteResult(map[string]any{"chat": map[string]string{"id": "chat-1", "name": "Pessoa"}}, false)
				case "chat_send_message":
					if p.Arguments["chat_id"] != "chat-1" || p.Arguments["account"] != "personal" || len(p.Arguments) != 3 {
						return
					}
					sends.Add(1)
					if p.Arguments["text"] == "sem resposta" {
						return
					}
					if p.Arguments["text"] == "sem confirmação" {
						result = textResult("enfileirado (sem id confirmado)", false)
						break
					}
					status := "sent"
					if p.Arguments["text"] == "recusado" {
						status = "rejected"
					}
					result = map[string]any{"structuredContent": map[string]string{"status": status, "chat_id": "chat-1", "message_uid": "id-remoto", "sent_at": "2026-01-02T03:04:05Z"}, "content": []any{map[string]string{"type": "text", "text": "id-remoto"}}}
				default:
					return
				}
			default:
				return
			}
			// Interleaved notifications are not the answer to the current request.
			if enc.Encode(map[string]string{"jsonrpc": "2.0", "method": "notifications/message"}) != nil || enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) != nil {
				return
			}
		}
	})
	key, _ := ssh.MarshalPrivateKey(private, "fixture")
	file := t.TempDir() + "/key"
	if err := os.WriteFile(file, pem.EncodeToMemory(key), 0600); err != nil {
		t.Fatal(err)
	}
	arca := makeHub(t, "arca")
	arca.mu.Lock()
	arca.access = "fixture-token"
	arca.mu.Unlock()
	companies, _ := json.Marshal([]company{arca.company})
	target.KeyFile = file
	wa, _ := json.Marshal(whatsappConfig{target, "node /mnt/garime/pi/wa-mcp/server.js", []string{"arca:arca-owner"}})
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_PERSONAL_PUBLIC_URL", "https://broker.example/pessoal")
	t.Setenv("BROKER_PERSONAL_HUB", "arca")
	t.Setenv("BROKER_COMPANIES_JSON", string(companies))
	t.Setenv("BROKER_WHATSAPP_JSON", string(wa))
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
	owner := seedRemoteGrant(t, b, arca.company, "", b.personal)
	nonOwner := seedRemoteGrant(t, b, arca.company, "another-user", b.personal)
	mainOwner := seedRemoteGrant(t, b, arca.company, "")
	handler := b.handler()
	rpc := func(token, method, name string, args map[string]any) json.RawMessage {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "id": 7, "params": callParams{Name: name, Arguments: args}})
		path := "/pessoal/mcp"
		if token == mainOwner {
			path = "/mcp"
		}
		req := httptest.NewRequest("POST", path, bytes.NewReader(raw))
		if path == "/pessoal/mcp" {
			req.Header.Set("X-Megamind-Route", "pessoal")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		reply := jsonAs[hubReply](t, w.Body.Bytes())
		if w.Code != 200 || (reply.Result == nil && reply.Error == nil) {
			t.Fatalf("MCP: %d %s", w.Code, w.Body)
		}
		if reply.Error != nil {
			return reply.Error
		}
		return reply.Result
	}
	call := func(owner, name string, args map[string]any) (string, bool) {
		result := rpc(owner, "tools/call", name, args)
		data := jsonAs[struct {
			Error   bool `json:"isError"`
			Content []struct{ Text string }
		}](t, result)
		if len(data.Content) != 1 {
			t.Fatalf("resposta inválida: %s", result)
		}
		return data.Content[0].Text, data.Error
	}
	if data := rpc(mainOwner, "tools/list", "", nil); bytes.Contains(data, []byte("whatsapp_")) {
		t.Fatalf("WhatsApp no Megamind: %s", data)
	}
	if text, failed := call(mainOwner, "whatsapp_chat_history", nil); !failed || !strings.Contains(text, "desconhecida") {
		t.Fatalf("WhatsApp no Megamind: %s", text)
	}
	if data := rpc(nonOwner, "tools/list", "", nil); bytes.Contains(data, []byte("whatsapp_")) {
		t.Fatalf("WhatsApp visível a não-dono: %s", data)
	}
	if text, failed := call(nonOwner, "whatsapp_chat_history", nil); !failed || !strings.Contains(text, "não autorizado") {
		t.Fatalf("não-dono autorizado: %s", text)
	}
	for range 2 {
		data := rpc(owner, "tools/list", "", nil)
		assertHints(t, data, map[string][2]bool{"whatsapp_chat_history": {true, false}, "whatsapp_chat_send_message": {false, true}})
		for _, want := range []string{"whatsapp_chat_history", "whatsapp_chat_send_message", `"destructiveHint":true`, `"readOnlyHint":true`} {
			if !bytes.Contains(data, []byte(want)) {
				t.Fatalf("catálogo sem %s: %s", want, data)
			}
		}
		if bytes.Contains(data, []byte("whatsapp_search_messages")) {
			t.Fatalf("tool desconhecida exposta: %s", data)
		}
	}
	if listCalls.Load() != 1 {
		t.Fatalf("cache do catálogo: %d", listCalls.Load())
	}
	data := rpc(owner, "tools/call", "whatsapp_chat_history", map[string]any{"chat_id": "chat-1"})
	if !bytes.Contains(data, []byte(`"items":["mensagem"]`)) || !bytes.Contains(data, []byte("histórico preservado")) {
		t.Fatalf("leitura alterada: %s", data)
	}
	checkReadAudit := func(want string) {
		t.Helper()
		var outcome string
		if err := b.db.QueryRow(`SELECT outcome FROM whatsapp_send_audit WHERE tool='whatsapp_chat_history' ORDER BY id DESC LIMIT 1`).Scan(&outcome); err != nil || outcome != want {
			t.Fatalf("auditoria de leitura: %q, esperado %q (%v)", outcome, want, err)
		}
	}
	checkReadAudit("executed")
	for _, chat := range []string{"tool-error", "rpc-error", "sem-resposta"} {
		_ = rpc(owner, "tools/call", "whatsapp_chat_history", map[string]any{"chat_id": chat})
		checkReadAudit("failed")
	}

	for _, options := range []any{nil, "object", map[string]any{"limit": 11}, map[string]any{"limit": 1.5}, map[string]any{"order": "invalid"}, map[string]any{"unknown": true}} {
		if out, failed := call(owner, "whatsapp_chat_history", map[string]any{"chat_id": "chat-1", "options": options}); !failed || !strings.Contains(out, "schema") {
			t.Fatalf("schema de leitura: %s", out)
		}
	}
	const tool = "whatsapp_chat_send_message"
	args := func() map[string]any {
		return map[string]any{"account": "personal", "chat_id": "chat-1", "text": "texto não auditado"}
	}
	bad := args()
	bad["unexpected"] = true
	if out, failed := call(owner, tool, bad); !failed || !strings.Contains(out, "desconhecidos") {
		t.Fatalf("schema permissivo: %s", out)
	}
	if out, failed := call(nonOwner, tool, args()); !failed || !strings.Contains(out, "não autorizado") {
		t.Fatalf("envio não autorizado: %s", out)
	}
	arca.mu.Lock()
	arca.ownerOverride = "other-owner"
	arca.mu.Unlock()
	if out, failed := call(owner, tool, args()); !failed || !strings.Contains(out, "owner_id") {
		t.Fatalf("owner divergente não bloqueado: %s", out)
	}
	arca.mu.Lock()
	arca.ownerOverride = ""
	arca.mu.Unlock()
	if sends.Load() != 0 {
		t.Fatal("envio não autorizado")
	}
	oversize := args()
	oversize["text"] = strings.Repeat("a", 33)
	if out, failed := call(owner, tool, oversize); !failed || !strings.Contains(out, "schema") {
		t.Fatalf("schema de escrita: %s", out)
	}
	if _, err := b.db.Exec(`DELETE FROM whatsapp_destination_rate`); err != nil {
		t.Fatal(err)
	}
	b.remoteLimit.window = time.Time{}
	for range 10 {
		if out, failed := call(owner, tool, args()); failed || !strings.Contains(out, "id-remoto") {
			t.Fatalf("envio direto: %s", out)
		}
	}
	if out, failed := call(owner, tool, args()); !failed || !strings.Contains(out, "10 por minuto") {
		t.Fatalf("limite de envios: %s", out)
	}
	if sends.Load() != 10 {
		t.Fatalf("esperados 10 envios, houve %d", sends.Load())
	}
	var actor, recipient, textHash, outcome, remote string
	if err = b.db.QueryRow(`SELECT owner,recipient,text_hash,outcome,remote_id FROM whatsapp_send_audit WHERE tool=? LIMIT 1`, tool).Scan(&actor, &recipient, &textHash, &outcome, &remote); err != nil || actor != "arca:arca-owner" || recipient != "Pessoa (chat-1)" || textHash != hex.EncodeToString(digest("texto não auditado")) || outcome != "executed" || remote != "id-remoto" {
		t.Fatalf("auditoria inválida: %s %s %s %s %s %v", actor, recipient, textHash, outcome, remote, err)
	}
	disk, err := os.ReadFile(cfg.db)
	if err != nil || bytes.Contains(disk, []byte("texto não auditado")) {
		t.Fatal("conteúdo da mensagem na auditoria")
	}
	other := seedRemoteGrant(t, b, arca.company, "", b.personal)
	if _, err := b.db.Exec(`DELETE FROM grants WHERE id=(SELECT grant_id FROM tokens WHERE hash=?)`, digest(owner)); err != nil {
		t.Fatal(err)
	}
	if out, failed := call(other, tool, args()); !failed || !strings.Contains(out, "10 por minuto") || preparations.Load() != 10 {
		t.Fatalf("cota por destino ou reserva tardia: %s, %d", out, preparations.Load())
	}
	now := time.Now()
	if _, err = b.db.Exec(`UPDATE whatsapp_destination_rate SET at=?`, now.Add(-2*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for range 90 {
		if _, err = b.db.Exec(`INSERT INTO whatsapp_destination_rate(destination,at) VALUES(?,?)`, b.waQuotaKey(), now.Add(-2*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if out, failed := call(other, tool, args()); !failed || !strings.Contains(out, "100 por hora") || sends.Load() != 10 {
		t.Fatalf("limite horário: %s", out)
	}
	if _, err = b.db.Exec(`DELETE FROM whatsapp_destination_rate`); err != nil {
		t.Fatal(err)
	}
	unknown := args()
	unknown["text"] = "sem resposta"
	if out, failed := call(other, tool, unknown); !failed || !strings.Contains(out, "sem resultado confirmado") {
		t.Fatalf("resultado desconhecido: %s", out)
	}
	if err = b.db.QueryRow(`SELECT outcome FROM whatsapp_send_audit WHERE tool=? ORDER BY id DESC LIMIT 1`, tool).Scan(&outcome); err != nil || outcome != "unknown" {
		t.Fatalf("auditoria desconhecida: %q %v", outcome, err)
	}
	for _, tc := range []struct{ text, outcome string }{{"recusado", "failed"}, {"sem confirmação", "unknown"}} {
		data := args()
		data["text"] = tc.text
		_ = rpc(other, "tools/call", tool, data)
		if err = b.db.QueryRow(`SELECT outcome FROM whatsapp_send_audit WHERE tool=? ORDER BY id DESC LIMIT 1`, tool).Scan(&outcome); err != nil || outcome != tc.outcome {
			t.Fatalf("auditoria %s: %q %v", tc.text, outcome, err)
		}
	}

}

// Write schemas exactly as announced by /mnt/garime/pi/wa-mcp/server.js.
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
