package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const whatsappCatalogTTL = 10 * time.Minute

var whatsappTools = map[string]string{
	"whatsapp_accounts": "whatsapp_accounts", "whatsapp_list_chats": "list_chats", "whatsapp_chat_details": "chat_details", "whatsapp_chat_history": "chat_history", "whatsapp_message_details": "message_details", "whatsapp_search_messages": "search_messages",
	"whatsapp_chat_send_message": "chat_send_message", "whatsapp_account_send_message": "whatsapp_account_send_message", "whatsapp_message_reply": "message_reply", "whatsapp_message_react": "message_react",
}

func whatsappWrites(name string) bool {
	switch name {
	case "chat_send_message", "whatsapp_account_send_message", "message_reply", "message_react":
		return true
	}
	return false
}

type waCatalog struct {
	mu      sync.Mutex
	tools   []json.RawMessage
	expires time.Time
}

func (b *broker) whatsappSchemas(ctx context.Context, access remoteAccess) []map[string]any {
	if b.remote.whatsapp == nil {
		return nil
	}
	if len(access.whatsapp) == 0 {
		return nil
	}
	tools := b.cachedWATools()
	if tools == nil {
		release, ok := b.remoteLimit.acquire(b.remote.whatsapp.address, access.principals, time.Now())
		if !ok {
			return nil
		}
		defer release()
		ctx, cancel := context.WithTimeout(ctx, whatsappTimeout)
		defer cancel()
		m, close, err := b.openWhatsApp(ctx)
		if err != nil {
			return nil
		}
		defer close()
		tools, err = b.fetchWATools(m)
		if err != nil {
			return nil
		}
	}
	var out []map[string]any
	for _, raw := range tools {
		tool, _, err := prepareWASchema(raw)
		if err != nil {
			log.Print("schema de ferramenta WhatsApp rejeitado")
			continue
		}
		name, _ := tool["name"].(string)
		for public, upstream := range whatsappTools {
			if name != upstream {
				continue
			}
			write := whatsappWrites(name)
			if write {
				tool["description"] = "Envia diretamente pelo WhatsApp pessoal do dono. Confira a conta remetente e o destino antes de chamar."
			}
			tool["name"] = public
			tool["annotations"] = map[string]bool{"readOnlyHint": !write, "destructiveHint": write, "openWorldHint": true}
			out = append(out, tool)
			break
		}
	}
	return out
}

func (b *broker) cachedWATools() []json.RawMessage {
	b.waCatalog.mu.Lock()
	defer b.waCatalog.mu.Unlock()
	if time.Now().Before(b.waCatalog.expires) {
		return b.waCatalog.tools
	}
	return nil
}

func (b *broker) fetchWATools(m *stdioMCP) ([]json.RawMessage, error) {
	var tools []json.RawMessage
	cursor := ""
	for i := 0; i < 16; i++ {
		params := map[string]string{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		reply, err := m.request("tools/list", params)
		var page struct {
			Tools []json.RawMessage `json:"tools"`
			Next  string            `json:"nextCursor"`
		}
		if err != nil || reply.Error != nil || json.Unmarshal(reply.Result, &page) != nil || len(tools)+len(page.Tools) > 256 {
			return nil, errWhatsApp
		}
		tools = append(tools, page.Tools...)
		if page.Next == "" {
			break
		}
		if i == 15 || page.Next == cursor {
			return nil, errWhatsApp
		}
		cursor = page.Next
	}
	b.waCatalog.mu.Lock()
	b.waCatalog.tools, b.waCatalog.expires = tools, time.Now().Add(whatsappCatalogTTL)
	b.waCatalog.mu.Unlock()
	return tools, nil
}

type waDestination struct{ Recipient, Chat, Text string }

func firstWAString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := m[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func waObject(reply hubReply, kind string) map[string]any {
	var result struct {
		IsError    bool                          `json:"isError"`
		Structured map[string]any                `json:"structuredContent"`
		Content    []struct{ Type, Text string } `json:"content"`
	}
	if reply.Error != nil || json.Unmarshal(reply.Result, &result) != nil || result.IsError {
		return nil
	}
	data := result.Structured
	if data == nil {
		for _, entry := range result.Content {
			if entry.Type == "text" && json.Unmarshal([]byte(entry.Text), &data) == nil && data != nil {
				break
			}
		}
	}
	if inner, ok := data[kind].(map[string]any); ok {
		return inner
	}
	return data
}

var waAddress = regexp.MustCompile(`^\+?[0-9]{5,16}$|^[A-Za-z0-9_.:+-]{1,128}@[A-Za-z0-9.-]{1,64}$`)
var errWARecipient = errors.New("Não foi possível resolver o destinatário, o chat ou o texto com segurança. Nenhuma mensagem foi enviada.")

func resolveWA(m *stdioMCP, tools []json.RawMessage, name string, args map[string]any) (waDestination, error) {
	account := args["account"].(string)
	chat, _ := args["chat_id"].(string)
	target, _ := args["phone"].(string)
	text, _ := args["text"].(string)
	if name == "message_react" {
		text = args["reaction"].(string)
	}
	p := waDestination{Text: text}
	lookup := func(tool, key, id, kind string) (map[string]any, error) {
		a := map[string]any{key: id}
		if account != "" {
			a["account"] = account
		}
		if err := validateWAArgs(tools, tool, a); err != nil {
			return nil, err
		}
		reply, err := m.request("tools/call", callParams{Name: tool, Arguments: a})
		if err != nil {
			return nil, err
		}
		return waObject(reply, kind), nil
	}
	if name == "message_reply" || name == "message_react" {
		id, _ := args["reply_to"].(string)
		if name == "message_react" {
			id = args["message_uid"].(string)
		}
		detail, err := lookup("message_details", "message_uid", id, "message")
		if err != nil {
			return p, err
		}
		resolved := firstWAString(detail, "chat_id", "chatId", "chat", "remote_jid", "remoteJid")
		if resolved == "" || (chat != "" && chat != resolved) {
			return p, errWARecipient
		}
		chat = resolved
	}
	if chat == "" && name == "whatsapp_account_send_message" {
		if !waAddress.MatchString(target) {
			return p, errWARecipient
		}
		p.Recipient, p.Chat = target, target
		return p, nil
	}
	if chat == "" || (target != "" && target != chat) {
		return p, errWARecipient
	}
	detail, err := lookup("chat_details", "chat_id", chat, "chat")
	if err != nil {
		return p, err
	}
	identifier := firstWAString(detail, "chat_id", "chatId", "id", "jid", "chat_jid", "remote_jid", "remoteJid")
	if identifier == "" {
		return p, errWARecipient
	}
	p.Chat = identifier
	p.Recipient = firstWAString(detail, "name", "title", "subject", "display_name", "displayName", "label")
	if p.Recipient != "" && p.Recipient != identifier {
		p.Recipient += " (" + identifier + ")"
	} else {
		p.Recipient = identifier
	}
	if len(p.Chat) > 512 || len(p.Recipient) > 1024 {
		return p, errWARecipient
	}
	return p, nil
}

func waAccountExists(m *stdioMCP, tools []json.RawMessage, id string) bool {
	if validateWAArgs(tools, "whatsapp_accounts", nil) != nil {
		return false
	}
	reply, err := m.request("tools/call", callParams{Name: "whatsapp_accounts", Arguments: nil})
	if err != nil || reply.Error != nil {
		return false
	}
	var result struct {
		IsError    bool            `json:"isError"`
		Structured json.RawMessage `json:"structuredContent"`
		Content    []struct{ Type, Text string }
	}
	if json.Unmarshal(reply.Result, &result) != nil || result.IsError {
		return false
	}
	find := func(raw []byte) bool {
		var data any
		if decodeValue(raw, &data) != nil {
			return false
		}
		if obj, ok := data.(map[string]any); ok {
			data = obj["whatsapp_accounts"]
			if data == nil {
				data = obj["accounts"]
			}
		}
		entries, _ := data.([]any)
		n := 0
		for _, entry := range entries {
			account, ok := entry.(map[string]any)
			if ok && firstWAString(account, "account", "account_id", "id", "accountId") == id {
				n++
			}
		}
		return n == 1
	}
	if result.Structured != nil {
		return find(result.Structured)
	}
	for _, c := range result.Content {
		if c.Type == "text" && find([]byte(c.Text)) {
			return true
		}
	}
	return false
}

func (b *broker) whatsappCall(ctx context.Context, w http.ResponseWriter, id json.RawMessage, grant string, companies []company, p callParams) {
	fail := func(message string) { rpcResult(w, id, textResult(message, true)) }
	access := b.remotePermissions(ctx, grant, companies)
	name := whatsappTools[p.Name]
	if len(access.whatsapp) == 0 || name == "" {
		fail("WhatsApp não autorizado para este conector.")
		return
	}
	write := whatsappWrites(name)
	if write {
		args, err := canonicalWA(name, p.Arguments)
		if err != nil {
			fail(err.Error())
			return
		}
		p.Arguments = args
	}
	ctx, cancel := context.WithTimeout(ctx, whatsappTimeout)
	defer cancel()
	wa := b.remote.whatsapp
	release, ok := b.remoteLimit.acquire(wa.address, access.principals, time.Now())
	if !ok {
		fail("Limite de operações do WhatsApp atingido.")
		return
	}
	defer release()
	actor, err := b.liveRemoteActor(ctx, grant, access.whatsapp)
	if err != nil {
		fail(err.Error())
		return
	}
	if write {
		if err := b.reserveWASend(ctx, grant, time.Now()); err != nil {
			fail(err.Error())
			return
		}
	}
	m, close, err := b.openWhatsApp(ctx)
	if err != nil {
		fail(errWhatsApp.Error())
		return
	}
	defer close()
	tools := b.cachedWATools()
	if tools == nil {
		tools, err = b.fetchWATools(m)
		if err != nil {
			fail(err.Error())
			return
		}
	}
	if err := validateWAArgs(tools, name, p.Arguments); err != nil {
		fail(err.Error())
		return
	}
	var auditID int64
	if write {
		if !waAccountExists(m, tools, p.Arguments["account"].(string)) {
			fail("Conta remetente não encontrada.")
			return
		}
		destination, err := resolveWA(m, tools, name, p.Arguments)
		if err != nil {
			fail(err.Error())
			return
		}
		if name == "chat_send_message" {
			p.Arguments["chat_id"] = destination.Chat
			if err := validateWAArgs(tools, name, p.Arguments); err != nil {
				fail(err.Error())
				return
			}
		}
		auditID, err = b.beginWASend(ctx, actor, p.Name, destination, time.Now())
		if err != nil {
			fail(err.Error())
			return
		}
	} else {
		row, auditErr := b.db.ExecContext(ctx, `INSERT INTO whatsapp_send_audit(timestamp,owner,tool,recipient,text_hash,outcome) VALUES(?,?,?,'','','started')`, time.Now().Unix(), actor.key(), p.Name)
		if auditErr != nil {
			fail("Não foi possível registrar a operação.")
			return
		}
		auditID, auditErr = row.LastInsertId()
		if auditErr != nil {
			fail("Não foi possível registrar a operação.")
			return
		}

	}
	reply, err := m.request("tools/call", callParams{Name: name, Arguments: p.Arguments})
	outcome, remote := "failed", ""
	if write {
		if err != nil {
			outcome = "unknown"
		} else {
			outcome, remote = waOutcome(name, reply)
		}
	} else if err == nil && waReadSucceeded(reply) {
		outcome = "executed"
	}
	{
		if len(remote) > 512 {
			remote = ""
		}
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
		defer cancel()
		if _, saveErr := b.db.ExecContext(save, `UPDATE whatsapp_send_audit SET outcome=?,remote_id=NULLIF(?,'') WHERE id=?`, outcome, redactSecrets(remote), auditID); saveErr != nil {
			fail("Envio iniciado, mas não foi possível finalizar a auditoria. Confira o chat.")
			return
		}
	}
	if err != nil || (outcome == "unknown" && reply.Error == nil && write) {
		if write {
			fail("Envio sem resultado confirmado. Confira o chat antes de repetir.")
		} else {
			fail(errWhatsApp.Error())
		}
		return
	}
	if reply.Error != nil {
		rpcFailure(w, id, reply.Error)
		return
	}
	rpcResult(w, id, reply.Result)
}

func waReadSucceeded(reply hubReply) bool {
	var result *struct {
		IsError json.RawMessage `json:"isError"`
	}
	return reply.Error == nil && json.Unmarshal(reply.Result, &result) == nil && result != nil &&
		(result.IsError == nil || string(result.IsError) == "false")
}

func waOutcome(name string, reply hubReply) (outcome, messageID string) {
	if reply.Error != nil {
		return "failed", ""
	}
	var result struct {
		IsError    json.RawMessage `json:"isError"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	if json.Unmarshal(reply.Result, &result) != nil {
		return "unknown", ""
	}
	if string(result.IsError) == "true" {
		return "failed", ""
	}
	var structured map[string]any
	if json.Unmarshal(result.Structured, &structured) != nil {
		return "unknown", ""
	}
	status := strings.ToLower(strings.TrimSpace(firstWAString(structured, "status")))
	switch status {
	case "failed", "error", "rejected":
		return "failed", ""
	case "sent", "ok", "delivered", "success":
	default:
		return "unknown", ""
	}
	if result.IsError != nil && string(result.IsError) != "false" {
		return "unknown", ""
	}
	id := firstWAString(structured, "message_uid", "id", "message_id")
	if id == "" {
		key, _ := structured["key"].(map[string]any)
		id = firstWAString(key, "id")
	}
	if id == "" && name != "message_react" {
		return "unknown", ""
	}
	return "executed", id
}

var errWARate = errors.New("Limite de envios do WhatsApp atingido: 10 por minuto e 100 por hora.")
var errWAAudit = errors.New("Não foi possível registrar o envio. Nada foi enviado.")

func (b *broker) waQuotaKey() string {
	target := b.remote.whatsapp
	host := strings.ToLower(strings.TrimSuffix(target.Host, "."))
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	return "whatsapp:" + host + ":" + target.User
}

func (b *broker) reserveWASend(ctx context.Context, grant string, at time.Time) error {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return errWAAudit
	}
	defer tx.Rollback()
	now := at.UnixMilli()
	var minute, hour int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN at>? THEN 1 END),COUNT(*) FROM whatsapp_destination_rate WHERE destination=? AND at>?`, now-60000, b.waQuotaKey(), now-3600000).Scan(&minute, &hour)
	if err != nil {
		return errWAAudit
	}
	if minute >= 10 || hour >= 100 {
		return errWARate
	}
	row, err := tx.ExecContext(ctx, `INSERT INTO whatsapp_destination_rate(destination,at) SELECT ?,? WHERE EXISTS (SELECT 1 FROM grants WHERE id=? AND expires>?)`, b.waQuotaKey(), now, grant, at.Unix())
	if err != nil {
		return errWAAudit
	}
	if n, _ := row.RowsAffected(); n != 1 {
		return errWAAudit
	}
	if tx.Commit() != nil {
		return errWAAudit
	}
	return nil
}

func (b *broker) beginWASend(ctx context.Context, actor remoteActor, tool string, p waDestination, at time.Time) (int64, error) {
	row, err := b.db.ExecContext(ctx, `INSERT INTO whatsapp_send_audit(timestamp,owner,tool,recipient,text_hash,outcome) VALUES(?,?,?,?,?,'unknown')`, at.Unix(), actor.key(), tool, redactSecrets(p.Recipient), hex.EncodeToString(digest(p.Text)))
	if err != nil {
		return 0, errWAAudit
	}
	id, err := row.LastInsertId()
	if err != nil {
		return 0, errWAAudit
	}
	return id, nil
}
