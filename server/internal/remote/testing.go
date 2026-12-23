//go:build testing

package remote

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// A machine for the tests of this package and of the server.

func testKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer) {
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

func writeKey(t *testing.T, key ed25519.PrivateKey) string {
	t.Helper()
	block, err := ssh.MarshalPrivateKey(key, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	file := t.TempDir() + "/ssh"
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

// TestMachine starts an SSH server and answers its target, as an operator
// writes it in a setting, and the commands it gets. "sleep fake" never ends,
// "large fake" writes 70 KiB and "exit 7" fails.
func TestMachine(t *testing.T, handler ...func(string, ssh.Channel)) (map[string]any, chan string) {
	t.Helper()
	key, signer := testKey(t)
	_, host := testKey(t)
	target, commands := serveSSH(t, signer, []ssh.Signer{host}, handler...)
	target.KeyFile = writeKey(t, key)
	raw, _ := json.Marshal(target)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out, commands
}

// The first host key is the one pinned by the client.
func serveSSH(t *testing.T, user ssh.Signer, hostKeys []ssh.Signer, handler ...func(string, ssh.Channel)) (sshTarget, chan string) {
	t.Helper()
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != "testuser" || !bytes.Equal(key.Marshal(), user.PublicKey().Marshal()) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, nil
	}}
	for _, k := range hostKeys {
		cfg.AddHostKey(k)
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
			clients.Go(func() { serveSSHConn(conn, cfg, commands, handler) })
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
	host, rawPort, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(rawPort)
	return sshTarget{Host: host, Port: port, User: "testuser", KnownHostsEntry: knownhosts.Line([]string{ln.Addr().String()}, hostKeys[0].PublicKey())}, commands
}

func serveSSHConn(conn net.Conn, cfg *ssh.ServerConfig, commands chan string, handler []func(string, ssh.Channel)) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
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
			if len(handler) > 0 {
				handler[0](exec.Command, channel)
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
			// The lease keeps writing: drain it until the client closes.
			_, _ = io.Copy(io.Discard, channel)
			return
		}
	}
}

// WhatsAppFixture is a WhatsApp MCP server behind SSH.
type WhatsAppFixture struct {
	Target                 map[string]any
	Sends, Lists, Prepared atomic.Int32
}

func waText(text string, failed bool) map[string]any {
	return map[string]any{"isError": failed, "content": []map[string]string{{"type": "text", "text": text}}}
}

func waJSON(v any, failed bool) map[string]any {
	raw, _ := json.Marshal(v)
	return waText(string(raw), failed)
}

func TestWhatsApp(t *testing.T) *WhatsAppFixture {
	f := &WhatsAppFixture{}
	f.Target, _ = TestMachine(t, func(_ string, channel ssh.Channel) {
		scanner := bufio.NewScanner(channel)
		enc := json.NewEncoder(channel)
		stage := 0
		for scanner.Scan() {
			var req struct {
				JSONRPC, Method string
				ID, Params      json.RawMessage
			}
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
				f.Lists.Add(1)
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
						result = waText("histórico indisponível", true)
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
					f.Prepared.Add(1)
					result = waJSON(map[string]any{"whatsapp_accounts": []map[string]string{{"account": "personal"}}}, false)
				case "chat_details":
					if p.Arguments["chat_id"] != "chat-1" {
						return
					}
					result = waJSON(map[string]any{"chat": map[string]string{"id": "chat-1", "name": "Pessoa"}}, false)
				case "chat_send_message":
					if p.Arguments["chat_id"] != "chat-1" || p.Arguments["account"] != "personal" || len(p.Arguments) != 3 {
						return
					}
					f.Sends.Add(1)
					if p.Arguments["text"] == "sem resposta" {
						return
					}
					if p.Arguments["text"] == "sem confirmação" {
						result = waText("enfileirado (sem id confirmado)", false)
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
	f.Target["command"] = "node wa-mcp/server.js"
	return f
}
