package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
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
	Space string `json:"space,omitempty"`
	// ReadOnly and Toolsets narrow the tool list (mm mcp --read-only,
	// --toolsets; MEGAMIND_MCP_READ_ONLY, MEGAMIND_MCP_TOOLSETS).
	ReadOnly    bool      `json:"-"`
	Toolsets    string    `json:"-"`
	Diagnostics io.Writer `json:"-"`
	// Redial finds the daemon again after it restarted (a self-update
	// moves it to a new port and token): the connection then re-attaches its
	// session and retries the call once. Nil keeps the first endpoint.
	Redial func(context.Context) (Endpoint, bool) `json:"-"`
}

func ValidHarness(h string) bool {
	return slices.Contains([]string{"pi", "claude-code", "codex", "gemini", "antigravity", "muse"}, h)
}

// RunStdio holds one mm session for a line-delimited MCP connection. The
// connection is bound to that session: the daemon reads it from the /mcp
// query, so no tool takes a session argument.
func RunStdio(ctx context.Context, ep Endpoint, session Session, in io.Reader, out io.Writer) (runErr error) {
	if !uuid.MatchString(session.ID) {
		session.ID = NewUUID()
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
	if json.Unmarshal(b, &opened) != nil || !uuid.MatchString(opened.ID) {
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
	var epMu sync.Mutex
	current := func() Endpoint { epMu.Lock(); defer epMu.Unlock(); return ep }
	// reconnect follows a restarted daemon: the new endpoint, this session
	// attached again under the same id.
	reconnect := func(ctx context.Context) bool {
		if session.Redial == nil {
			return false
		}
		next, ok := session.Redial(ctx)
		if !ok || next == current() {
			return false
		}
		attachCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, err := next.do(attachCtx, http.MethodPost, "/v1/sessions/attach", attachBody(session), ""); err != nil {
			return false
		}
		epMu.Lock()
		ep = next
		epMu.Unlock()
		return true
	}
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
				_, _ = current().do(tickCtx, http.MethodPut, path, raw(object{"busy": busy.Load()}), "")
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
		if _, err := current().do(closeCtx, http.MethodDelete, path, nil, ""); runErr == nil {
			runErr = err
		}
	}()

	mcpPath := "/mcp?" + stdioQuery(session)
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), maxRequest)
	protocol := ""
	for scan.Scan() {
		req, reply := parseRequest(scan.Bytes())
		var wire []byte
		if reply.Error != nil {
			wire = reply.wire(req.ID)
		} else {
			busy.Store(req.Method == "tools/call")
			requestCtx, cancel := context.WithTimeout(ctx, 70*time.Second)
			wire, err = current().do(requestCtx, http.MethodPost, mcpPath, scan.Bytes(), protocol)
			if daemonGone(err) && reconnect(requestCtx) {
				wire, err = current().do(requestCtx, http.MethodPost, mcpPath, scan.Bytes(), protocol)
			}
			cancel()
			busy.Store(false)
			if err != nil && len(req.ID) != 0 {
				wire = rpcError(-32603, "MCP daemon request failed").wire(req.ID)
			}
			if len(wire) != 0 && req.Method == "initialize" {
				protocol = negotiated(wire)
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

// daemonGone reports a daemon that is not there any more (restarted on a
// new port, or with a new token), as opposed to an answer it gave.
func daemonGone(err error) bool {
	if err == nil {
		return false
	}
	var failure *localError
	if errors.As(err, &failure) {
		return failure.status == http.StatusUnauthorized
	}
	return true
}

func stdioQuery(session Session) string {
	q := url.Values{"session": {session.ID}}
	if session.ReadOnly {
		q.Set("read_only", "true")
	}
	if session.Toolsets != "" {
		q.Set("toolsets", session.Toolsets)
	}
	return q.Encode()
}

func attachBody(session Session) json.RawMessage {
	body := object{"session_id": session.ID, "harness": session.Harness, "cwd": session.CWD, "pid": session.PID}
	if session.Space != "" {
		body["space"] = session.Space
	}
	return raw(body)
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

// NewUUID is a random (version 4) UUID.
func NewUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
