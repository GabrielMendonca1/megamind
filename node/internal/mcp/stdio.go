package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"crypto/rand"
)

// Session describes the client process that owns the stdio connection.
type Session struct {
	ID          string `json:"session_id"`
	Harness     string `json:"harness"`
	CWD         string `json:"cwd"`
	PID         int    `json:"pid"`
	HubPresence string `json:"hub_presence,omitempty"`
	// Space is the launch hint MEGAMIND_SPACE ("<company>:<space_id>").
	Space       string    `json:"space,omitempty"`
	Diagnostics io.Writer `json:"-"`
}

func ValidHarness(h string) bool {
	return slices.Contains([]string{"pi", "claude-code", "codex", "gemini", "antigravity", "muse"}, h)
}

// RunStdio holds one mm session for a line-delimited MCP connection. The
// generated session is implicitly supplied to every call that needs it.
func RunStdio(ctx context.Context, ep Endpoint, session Session, in io.Reader, out io.Writer) (runErr error) {
	if !uuidPattern.MatchString(session.ID) {
		session.ID = newUUID()
	}
	session.HubPresence = "mm"
	if !ValidHarness(session.Harness) {
		return errors.New("unsupported MCP harness")
	}
	// Attach: the client's hooks (mm deliver) may have opened this client
	// process's session already; both then use the same session.
	openCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	b, err := ep.do(openCtx, http.MethodPost, "/v1/sessions/attach", attachBody(session), "")
	var older *localError
	if errors.As(err, &older) && older.status == http.StatusBadRequest && session.Space != "" {
		// An older daemon refuses the unknown field; the hint is optional.
		session.Space = ""
		b, err = ep.do(openCtx, http.MethodPost, "/v1/sessions/attach", attachBody(session), "")
	}
	if errors.As(err, &older) && (older.status == http.StatusNotFound || older.status == http.StatusMethodNotAllowed) && older.Code != "not_found" {
		session.Space = ""
		b, err = ep.do(openCtx, http.MethodPost, "/v1/sessions", raw(session), "")
	}
	cancel()
	if err != nil {
		return err
	}
	var opened struct {
		ID  string                        `json:"session_id"`
		Hub struct{ State, Error string } `json:"hub"`
	}
	if json.Unmarshal(b, &opened) != nil || !uuidPattern.MatchString(opened.ID) {
		return errors.New("invalid session response from mm daemon")
	}
	session.ID = opened.ID
	if session.Diagnostics != nil && (opened.Hub.State == "failed" || opened.Hub.State == "local_only") {
		if opened.Hub.Error != "" {
			fmt.Fprintf(session.Diagnostics, "mm mcp: hub presence %s (%q)\n", opened.Hub.State, opened.Hub.Error)
		} else {
			fmt.Fprintf(session.Diagnostics, "mm mcp: hub presence %s\n", opened.Hub.State)
		}
	}
	path := sessionPath(session.ID)
	heartCtx, stopHeart := context.WithCancel(ctx)
	heartDone := make(chan struct{})
	var busy atomic.Bool
	go func() {
		defer close(heartDone)
		ticks := time.NewTicker(30 * time.Second)
		defer ticks.Stop()
		for {
			select {
			case <-heartCtx.Done():
				return
			case <-ticks.C:
				tickCtx, cancel := context.WithTimeout(heartCtx, 5*time.Second)
				_, _ = ep.do(tickCtx, http.MethodPut, path, raw(object{"busy": busy.Load()}), "")
				cancel()
			}
		}
	}()
	defer func() {
		stopHeart()
		<-heartDone
		// EOF and signal cancellation both need a final close request.
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := ep.do(closeCtx, http.MethodDelete, path, nil, ""); runErr == nil {
			runErr = err
		}
	}()

	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), maxRequest)
	protocol := ""
	for scan.Scan() {
		req, reply := parseRequest(scan.Bytes())
		var wire []byte
		if reply.Error != nil {
			wire = reply.wire(req.ID)
		} else {
			body := scan.Bytes()
			if req.Method == "tools/call" && len(req.ID) != 0 {
				if bound, errReply := bindStdioCall(req, session.ID); errReply.Result != nil || errReply.Error != nil {
					wire = errReply.wire(req.ID)
				} else {
					body = bound
				}
			}
			if wire == nil {
				busy.Store(req.Method == "tools/call")
				requestCtx, cancel := context.WithTimeout(ctx, 70*time.Second)
				wire, err = ep.do(requestCtx, http.MethodPost, "/mcp", body, protocol)
				cancel()
				busy.Store(false)
				if err != nil && len(req.ID) != 0 {
					wire = rpcError(-32603, "MCP daemon request failed").wire(req.ID)
				}
				if len(wire) != 0 {
					if req.Method == "initialize" {
						protocol = negotiated(wire)
					}
					if req.Method == "tools/list" {
						wire = stdioList(wire)
					}
				}
			}
		}
		if len(wire) > 0 {
			// Compact to one line even if the daemon changes JSON formatting.
			var compact json.RawMessage = wire
			if _, err := out.Write(append(raw(compact), '\n')); err != nil {
				return err
			}
		}
	}
	return scan.Err()
}

func attachBody(session Session) json.RawMessage {
	body := object{"session_id": session.ID, "harness": session.Harness, "cwd": session.CWD, "pid": session.PID}
	if session.Space != "" {
		body["space"] = session.Space
	}
	return raw(body)
}

func bindStdioCall(req request, id string) ([]byte, Reply) {
	var p CallParams
	if json.Unmarshal(req.Params, &p) != nil || p.Name == "" {
		return nil, rpcError(-32602, "Invalid params")
	}
	key := sessionArgument(p.Name)
	if key != "" {
		if p.Arguments == nil {
			p.Arguments = map[string]json.RawMessage{}
		}
		if _, specified := p.Arguments[key]; specified && arg(p.Arguments, key) != id {
			if slices.Contains(connectionBoundTools, p.Name) {
				return nil, toolError("not_your_session", "This connection can only act for its own session.", nil)
			}
			return nil, unknownSession()
		}
		p.Arguments[key] = raw(id)
	}
	req.Params = raw(p)
	return raw(req), Reply{}
}

func negotiated(wire []byte) string {
	var r struct {
		Result struct {
			Protocol string `json:"protocolVersion"`
		}
	}
	if json.Unmarshal(wire, &r) == nil && supported(r.Result.Protocol) {
		return r.Result.Protocol
	}
	return ""
}

func stdioList(wire []byte) []byte {
	var r struct {
		ID json.RawMessage
		Reply
	}
	var catalog struct {
		Tools []object `json:"tools"`
	}
	if json.Unmarshal(wire, &r) != nil || json.Unmarshal(r.Result, &catalog) != nil {
		return wire
	}
	for _, t := range catalog.Tools {
		name, _ := t["name"].(string)
		key := sessionArgument(name)
		if key == "" {
			continue
		}
		if input, ok := t["inputSchema"].(map[string]any); ok {
			if required, ok := input["required"].([]any); ok {
				input["required"] = slices.DeleteFunc(required, func(v any) bool { return v == key })
			}
			if props, ok := input["properties"].(map[string]any); ok {
				delete(props, key)
			}
		}
	}
	return success(catalog).wire(r.ID)
}

var uuidPattern = uuid

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
