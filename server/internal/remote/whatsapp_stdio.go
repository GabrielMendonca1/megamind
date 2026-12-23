package remote

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

const whatsappTimeout = 40 * time.Second
const maxWhatsAppLine = 4 << 20
const whatsAppProtocol = "2025-06-18"

var errWhatsApp = errors.New("O MCP de WhatsApp não respondeu corretamente.")

type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type callParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

type stdioMCP struct {
	encoder *json.Encoder
	scanner *bufio.Scanner
	id      int
}

func (t *Targets) openWhatsApp(ctx context.Context) (*stdioMCP, func(), error) {
	wa := t.whatsapp
	session, close, err := openSSH(ctx, wa.sshTarget, wa.signer)
	if err != nil {
		return nil, nil, errWhatsApp
	}
	fail := func() (*stdioMCP, func(), error) { close(); return nil, nil, errWhatsApp }
	in, err := session.StdinPipe()
	if err != nil {
		return fail()
	}
	out, err := session.StdoutPipe()
	if err != nil {
		return fail()
	}
	session.Stderr = io.Discard
	if err = session.Start(wa.Command); err != nil {
		return fail()
	}
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 4096), maxWhatsAppLine)
	m := &stdioMCP{encoder: json.NewEncoder(in), scanner: scanner}
	reply, err := m.request("initialize", map[string]any{"protocolVersion": whatsAppProtocol, "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "Megamind", "version": "1.0"}})
	var init struct {
		Protocol string `json:"protocolVersion"`
	}
	if err != nil || reply.Error != nil || json.Unmarshal(reply.Result, &init) != nil || init.Protocol != whatsAppProtocol {
		return fail()
	}
	if err = m.encoder.Encode(map[string]string{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return fail()
	}
	return m, close, nil
}

func (m *stdioMCP) request(method string, params any) (rpcReply, error) {
	m.id++
	if err := m.encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": m.id, "method": method, "params": params}); err != nil {
		return rpcReply{}, errWhatsApp
	}
	for m.scanner.Scan() {
		var response rpcReply
		if json.Unmarshal(m.scanner.Bytes(), &response) != nil || response.JSONRPC != "2.0" {
			return rpcReply{}, errWhatsApp
		}
		var id int
		if json.Unmarshal(response.ID, &id) != nil || id != m.id {
			continue
		}
		if (response.Result == nil) == (response.Error == nil) {
			return rpcReply{}, errWhatsApp
		}
		return response, nil
	}
	return rpcReply{}, errWhatsApp
}
