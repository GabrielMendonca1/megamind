//go:build testing

package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWhatsAppOverSSH(t *testing.T) {
	fake := TestWhatsApp(t)
	fake.Target["owners"] = []string{"ana@example.test"}
	raw, _ := json.Marshal(fake.Target)
	t.Setenv("MEGAMIND_WHATSAPP_JSON", string(raw))
	targets, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	audited, path := testTargets(t)
	targets.Use(audited.db, []byte("fixture"))
	var refused error
	actor := Actor{Account: "acc_ana", Connection: "conn", Admit: func(ctx context.Context) (context.Context, func(), error) { return ctx, func() {}, refused }}
	call := func(tool string, args map[string]any) Result {
		// As the endpoint decodes them.
		raw, _ := json.Marshal(args)
		var decoded map[string]any
		_ = decodeValue(raw, &decoded)
		return targets.RunWhatsApp(t.Context(), actor, tool, decoded)
	}
	for range 2 {
		tools, _ := json.Marshal(targets.WhatsAppTools(t.Context(), "acc_ana"))
		for _, want := range []string{"whatsapp_chat_history", "whatsapp_chat_send_message", `"destructiveHint":true`, `"readOnlyHint":true`} {
			if !bytes.Contains(tools, []byte(want)) {
				t.Fatalf("catalog without %s: %s", want, tools)
			}
		}
		if bytes.Contains(tools, []byte("whatsapp_search_messages")) {
			t.Fatalf("a tool with a remote schema is offered: %s", tools)
		}
	}
	if fake.Lists.Load() != 1 {
		t.Fatalf("the catalog is not cached: %d", fake.Lists.Load())
	}
	if got := call("whatsapp_chat_history", map[string]any{"chat_id": "chat-1"}); got.Failed || !bytes.Contains(got.Raw, []byte(`"items":["mensagem"]`)) || !bytes.Contains(got.Raw, []byte("histórico preservado")) {
		t.Fatalf("a read changed: %+v", got)
	}
	last := func(tool string) (outcome string) {
		t.Helper()
		if err := targets.db.QueryRow(`SELECT outcome FROM whatsapp_audit WHERE tool=? ORDER BY id DESC LIMIT 1`, tool).Scan(&outcome); err != nil {
			t.Fatal(err)
		}
		return
	}
	if got := last("whatsapp_chat_history"); got != "executed" {
		t.Fatal(got)
	}
	for _, chat := range []string{"tool-error", "rpc-error", "sem-resposta"} {
		call("whatsapp_chat_history", map[string]any{"chat_id": chat})
		if got := last("whatsapp_chat_history"); got != "failed" {
			t.Fatalf("%s: %s", chat, got)
		}
	}
	targets.limit.window = time.Time{}
	for _, options := range []any{nil, "object", map[string]any{"limit": 11}, map[string]any{"limit": 1.5}, map[string]any{"order": "invalid"}, map[string]any{"unknown": true}} {
		if got := call("whatsapp_chat_history", map[string]any{"chat_id": "chat-1", "options": options}); !got.Failed || !strings.Contains(got.Text, "schema") {
			t.Fatalf("%v: %+v", options, got)
		}
	}
	const tool = "whatsapp_chat_send_message"
	send := func(text string, extra ...string) Result {
		args := map[string]any{"account": "personal", "chat_id": "chat-1", "text": text}
		for _, k := range extra {
			args[k] = true
		}
		targets.limit.window = time.Time{}
		return call(tool, args)
	}
	if got := send("x", "unexpected"); !got.Failed || !strings.Contains(got.Text, "desconhecidos") {
		t.Fatalf("%+v", got)
	}
	refused = errors.New("ended")
	if got := send("x"); !got.Failed || got.Text != "ended" || fake.Sends.Load() != 0 {
		t.Fatalf("sent for a connection that ended: %+v", got)
	}
	refused = nil
	if got := send(strings.Repeat("a", 33)); !got.Failed || !strings.Contains(got.Text, "schema") {
		t.Fatalf("%+v", got)
	}
	clear := func() {
		t.Helper()
		if _, err := targets.db.Exec(`DELETE FROM whatsapp_sends`); err != nil {
			t.Fatal(err)
		}
	}
	clear()
	for range 10 {
		if got := send("texto não auditado"); got.Failed || !bytes.Contains(got.Raw, []byte("id-remoto")) {
			t.Fatalf("%+v", got)
		}
	}
	// The limit is of the WhatsApp, for whoever uses it, and is checked before
	// anything reaches it.
	prepared := fake.Prepared.Load()
	actor.Account, actor.Connection = "acc_bob", "other"
	if got := send("x"); !got.Failed || !strings.Contains(got.Text, "10 por minuto") || fake.Sends.Load() != 10 || fake.Prepared.Load() != prepared {
		t.Fatalf("%+v, %d sent", got, fake.Sends.Load())
	}
	var account, recipient, text, outcome, remote string
	if err := targets.db.QueryRow(`SELECT account,recipient,text_hash,outcome,remote_id FROM whatsapp_audit WHERE tool=? LIMIT 1`, tool).Scan(&account, &recipient, &text, &outcome, &remote); err != nil ||
		account != "acc_ana" || recipient != "Pessoa (chat-1)" || text != digest("texto não auditado") || outcome != "executed" || remote != "id-remoto" {
		t.Fatalf("audit: %s %s %s %s %s %v", account, recipient, text, outcome, remote, err)
	}
	if disk, err := os.ReadFile(path); err != nil || bytes.Contains(disk, []byte("texto não auditado")) {
		t.Fatal("the text of a message is on disk")
	}
	clear()
	old := time.Now().Add(-2 * time.Minute).UnixMilli()
	for range 100 {
		if _, err := targets.db.Exec(`INSERT INTO whatsapp_sends VALUES(?,?)`, targets.waQuotaKey(), old); err != nil {
			t.Fatal(err)
		}
	}
	if got := send("x"); !got.Failed || !strings.Contains(got.Text, "100 por hora") || fake.Sends.Load() != 10 {
		t.Fatalf("%+v", got)
	}
	clear()
	if got := send("sem resposta"); !got.Failed || !strings.Contains(got.Text, "sem resultado confirmado") || last(tool) != "unknown" {
		t.Fatalf("%+v", got)
	}
	for text, want := range map[string]string{"recusado": "failed", "sem confirmação": "unknown"} {
		if send(text); last(tool) != want {
			t.Fatalf("%s: %s", text, last(tool))
		}
	}
}
