package remote

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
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

// WhatsAppTools are the tools the WhatsApp server announces now, as this server
// offers them; none when it does not answer.
func (t *Targets) WhatsAppTools(ctx context.Context, account string) []map[string]any {
	tools := t.cachedWATools()
	if tools == nil {
		release, ok := t.limit.acquire(t.whatsapp.address, account, time.Now())
		if !ok {
			return nil
		}
		defer release()
		ctx, cancel := context.WithTimeout(ctx, whatsappTimeout)
		defer cancel()
		m, close, err := t.openWhatsApp(ctx)
		if err != nil {
			return nil
		}
		defer close()
		if tools, err = t.fetchWATools(m); err != nil {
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

func (t *Targets) cachedWATools() []json.RawMessage {
	t.catalog.mu.Lock()
	defer t.catalog.mu.Unlock()
	if time.Now().Before(t.catalog.expires) {
		return t.catalog.tools
	}
	return nil
}

func (t *Targets) fetchWATools(m *stdioMCP) ([]json.RawMessage, error) {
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
	t.catalog.mu.Lock()
	t.catalog.tools, t.catalog.expires = tools, time.Now().Add(whatsappCatalogTTL)
	t.catalog.mu.Unlock()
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

func waObject(reply rpcReply, kind string) map[string]any {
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

// RunWhatsApp runs a whatsapp_* tool.
func (t *Targets) RunWhatsApp(ctx context.Context, a Actor, tool string, args map[string]any) Result {
	name := whatsappTools[tool]
	if name == "" {
		return refuse("Ferramenta desconhecida.")
	}
	write := whatsappWrites(name)
	if write {
		var err error
		if args, err = canonicalWA(name, args); err != nil {
			return refuse(err.Error())
		}
	}
	ctx, cancel := context.WithTimeout(ctx, whatsappTimeout)
	defer cancel()
	release, ok := t.limit.acquire(t.whatsapp.address, a.Account, time.Now())
	if !ok {
		return refuse("Limite de operações do WhatsApp atingido.")
	}
	defer release()
	ctx, done, err := a.Admit(ctx)
	if err != nil {
		return refuse(err.Error())
	}
	defer done()
	if write {
		if err := t.reserveWASend(ctx, time.Now()); err != nil {
			return refuse(err.Error())
		}
	}
	m, close, err := t.openWhatsApp(ctx)
	if err != nil {
		return refuse(errWhatsApp.Error())
	}
	defer close()
	tools := t.cachedWATools()
	if tools == nil {
		if tools, err = t.fetchWATools(m); err != nil {
			return refuse(err.Error())
		}
	}
	if err := validateWAArgs(tools, name, args); err != nil {
		return refuse(err.Error())
	}
	var auditID int64
	if write {
		if !waAccountExists(m, tools, args["account"].(string)) {
			return refuse("Conta remetente não encontrada.")
		}
		destination, err := resolveWA(m, tools, name, args)
		if err != nil {
			return refuse(err.Error())
		}
		if name == "chat_send_message" {
			args["chat_id"] = destination.Chat
			if err := validateWAArgs(tools, name, args); err != nil {
				return refuse(err.Error())
			}
		}
		if auditID, err = t.auditWA(ctx, a, tool, redactSecrets(destination.Recipient), digest(destination.Text), "unknown"); err != nil {
			return refuse("Não foi possível registrar o envio. Nada foi enviado.")
		}
	} else if auditID, err = t.auditWA(ctx, a, tool, "", "", "started"); err != nil {
		return refuse("Não foi possível registrar a operação.")
	}
	reply, err := m.request("tools/call", callParams{Name: name, Arguments: args})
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
	if len(remote) > 512 {
		remote = ""
	}
	save, stop := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
	defer stop()
	if _, err := t.db.ExecContext(save, `UPDATE whatsapp_audit SET outcome=?,remote_id=NULLIF(?,'') WHERE id=?`, outcome, redactSecrets(remote), auditID); err != nil {
		return refuse("Envio iniciado, mas não foi possível finalizar a auditoria. Confira o chat.")
	}
	switch {
	case write && (err != nil || outcome == "unknown" && reply.Error == nil):
		return refuse("Envio sem resultado confirmado. Confira o chat antes de repetir.")
	case err != nil:
		return refuse(errWhatsApp.Error())
	}
	return Result{Raw: reply.Result, RawError: reply.Error}
}

func waReadSucceeded(reply rpcReply) bool {
	var result *struct {
		IsError json.RawMessage `json:"isError"`
	}
	return reply.Error == nil && json.Unmarshal(reply.Result, &result) == nil && result != nil &&
		(result.IsError == nil || string(result.IsError) == "false")
}

func waOutcome(name string, reply rpcReply) (outcome, messageID string) {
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

func (t *Targets) waQuotaKey() string {
	host := strings.ToLower(strings.TrimSuffix(t.whatsapp.Host, "."))
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	return host + ":" + t.whatsapp.User
}

// reserveWASend counts an attempt, also when it is refused later.
func (t *Targets) reserveWASend(ctx context.Context, at time.Time) error {
	now := at.UnixMilli()
	row, err := t.db.ExecContext(ctx, `INSERT INTO whatsapp_sends(destination,at) SELECT ?1,?2
 WHERE (SELECT count(*) FROM whatsapp_sends WHERE destination=?1 AND at>?2-60000)<10 AND (SELECT count(*) FROM whatsapp_sends WHERE destination=?1 AND at>?2-3600000)<100`, t.waQuotaKey(), now)
	if err != nil {
		return errors.New("Não foi possível registrar o envio. Nada foi enviado.")
	}
	if n, _ := row.RowsAffected(); n != 1 {
		return errWARate
	}
	return nil
}

func (t *Targets) auditWA(ctx context.Context, a Actor, tool, recipient, text, outcome string) (int64, error) {
	row, err := t.db.ExecContext(ctx, `INSERT INTO whatsapp_audit(at,account,connection,tool,recipient,text_hash,outcome) VALUES(?,?,?,?,?,?,?)`, time.Now().Unix(), a.Account, a.Connection, tool, recipient, text, outcome)
	if err != nil {
		return 0, err
	}
	return row.LastInsertId()
}
