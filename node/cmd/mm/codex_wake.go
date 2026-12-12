package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
)

// Codex has no hook that can wake an idle session, but the Codex TUI is a
// client of its local app-server daemon. mm wakes a Codex thread the way a
// second app-server client would: turn/start on that thread over the
// daemon's control socket, which the TUI shows and the model runs (while a
// turn is active, turn/start steers it). The Codex hooks start this waiter
// detached; a newer waiter for the same mm session supersedes it.

func spawnCodexWaiter(sessionID, thread string) {
	if thread == "" || !hookUUID.MatchString(thread) {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(self, "deliver", "--harness", "codex", "--event", "codex-wake", "--session", sessionID, "--thread", thread)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	detachDaemon(cmd)
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

func codexControlSocket() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		h, _ := os.UserHomeDir()
		home = filepath.Join(h, ".codex")
	}
	return filepath.Join(home, "app-server-control", "app-server-control.sock")
}

func codexWake(ctx context.Context, client *api.Client, sessionID, thread string, maxWait time.Duration) error {
	path := "/v1/sessions/" + sessionID + "/deliveries"
	end := time.Now().Add(maxWait)
	for time.Now().Before(end) && ctx.Err() == nil {
		var d engine.Delivery
		err := client.Do(ctx, http.MethodGet, path+"?wait_s=25&waiter=1", nil, &d)
		var apiErr *api.Error
		if errors.As(err, &apiErr) && (apiErr.Code == "superseded" || apiErr.Code == "not_found") {
			return nil
		}
		if err != nil {
			time.Sleep(5 * time.Second)
			continue
		}
		if len(d.Items) == 0 {
			continue
		}
		if err := codexTurn(ctx, codexControlSocket(), thread, deliveryText(d.Items)); err != nil {
			// Not acknowledged: the next hook or waiter hands it out again.
			fmt.Fprintln(os.Stderr, "mm deliver: codex wake:", err)
			return nil
		}
		_ = client.Do(context.WithoutCancel(ctx), http.MethodPost, path+"/ack", map[string]string{"token": d.Token}, nil)
	}
	return nil
}

// codexTurn starts (or steers) a turn on thread with text as the input.
func codexTurn(ctx context.Context, socket, thread, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", base64.StdEncoding.EncodeToString(key))
	r := bufio.NewReader(conn)
	status, err := r.ReadString('\n')
	if err != nil || !strings.Contains(status, " 101 ") {
		return fmt.Errorf("codex app-server refused the connection")
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		if line == "\r\n" {
			break
		}
	}
	call := func(id int, method string, params any) error {
		msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
		if id > 0 {
			msg["id"] = id
		}
		b, _ := json.Marshal(msg)
		return wsWrite(conn, b)
	}
	await := func(id int) (json.RawMessage, error) {
		for {
			b, err := wsRead(r, conn)
			if err != nil {
				return nil, err
			}
			var m struct {
				ID     *int            `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(b, &m) != nil || m.ID == nil || *m.ID != id {
				continue
			}
			if m.Error != nil {
				return nil, errors.New(m.Error.Message)
			}
			return m.Result, nil
		}
	}
	if err := call(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "megamind-mm", "version": engine.Version}}); err != nil {
		return err
	}
	if _, err := await(1); err != nil {
		return err
	}
	_ = call(0, "initialized", nil)
	input := []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}}
	if err := call(2, "turn/start", map[string]any{"threadId": thread, "input": input}); err != nil {
		return err
	}
	_, err = await(2)
	return err
}

func wsWrite(w io.Writer, payload []byte) error {
	hdr := []byte{0x81}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n < 65536:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	mask := make([]byte, 4)
	_, _ = rand.Read(mask)
	hdr = append(hdr, mask...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	_, err := w.Write(append(hdr, masked...))
	return err
}

// wsRead returns the next complete text message, answering pings.
func wsRead(r *bufio.Reader, w io.Writer) ([]byte, error) {
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return nil, err
		}
		fin, op := h[0]&0x80 != 0, h[0]&0x0f
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > 16<<20 {
			return nil, errors.New("frame too large")
		}
		var mask [4]byte
		if h[1]&0x80 != 0 {
			if _, err := io.ReadFull(r, mask[:]); err != nil {
				return nil, err
			}
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}
		if h[1]&0x80 != 0 {
			for i := range data {
				data[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8:
			return nil, io.EOF
		case 0x9: // ping -> pong (masked, as a client)
			pong := []byte{0x8a, 0x80 | byte(len(data)&0x7f)}
			m := make([]byte, 4)
			pong = append(pong, m...)
			_, _ = w.Write(append(pong, data[:min(len(data), 125)]...))
			continue
		case 0xa:
			continue
		}
		msg = append(msg, data...)
		if fin {
			return msg, nil
		}
	}
}
