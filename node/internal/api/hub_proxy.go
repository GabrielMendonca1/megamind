package api

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"megamind/node/internal/engine"
)

const (
	proxyRPCBody        = 1 << 20
	proxyUploadBody     = 25 << 20
	proxyAttachmentBody = 50 << 20
	proxySmallBody      = 64 << 10
	proxyReplyBody      = 1 << 20
	proxyEventBody      = 1 << 20
)

var proxyRequestHeaders = []string{"Content-Type", "Accept", "Mcp-Session-Id", "Mcp-Protocol-Version", "Last-Event-Id"}
var proxyReplyHeaders = []string{"Content-Type", "Mcp-Session-Id", "Mcp-Protocol-Version", "Retry-After", "Content-Disposition", "Content-Length", "Cache-Control"}

type proxyRoute struct {
	company, path      string
	limit              int64
	events, attachment bool
}

func matchProxyRoute(r *http.Request) (proxyRoute, bool) {
	raw := strings.Split(r.URL.EscapedPath(), "/")
	if len(raw) < 4 || raw[0] != "" || raw[1] != "hub" {
		return proxyRoute{}, false
	}
	parts := make([]string, len(raw)-2)
	for i, part := range raw[2:] {
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\%") || strings.ContainsFunc(decoded, unicode.IsControl) {
			return proxyRoute{}, false
		}
		parts[i] = decoded
	}
	out := proxyRoute{company: parts[0]}
	segments := parts[1:]
	switch {
	case len(segments) == 1 && segments[0] == "mcp" && (r.Method == http.MethodPost || r.Method == http.MethodGet):
		out.limit = proxyRPCBody
	case len(segments) == 1 && segments[0] == "events" && r.Method == http.MethodGet:
		out.events = true
	case len(segments) == 1 && (segments[0] == "send" || segments[0] == "chat") && r.Method == http.MethodPost:
		out.limit = proxyUploadBody
	case len(segments) == 4 && r.Method == http.MethodGet && (segments[0] == "chat" || segments[0] == "messages" || segments[0] == "requests") && segments[2] == "attachments":
		out.attachment = true
	case len(segments) == 2 && segments[0] == "devices" && segments[1] == "ssh-key" && r.Method == http.MethodPut:
		out.limit = proxySmallBody
	case len(segments) == 2 && segments[0] == "devices" && (segments[1] == "ssh-profile" || segments[1] == "ssh-ca") && r.Method == http.MethodGet:
	case len(segments) == 2 && segments[0] == "devices" && segments[1] == "ssh-cert" && r.Method == http.MethodPost:
		out.limit = proxySmallBody
	case len(segments) == 1 && segments[0] == "ops" && r.Method == http.MethodGet:
	case (len(segments) == 1 || len(segments) == 2) && segments[0] == "board" && r.Method == http.MethodGet:
	case len(segments) == 2 && segments[0] == "board" && segments[1] == "offers" && r.Method == http.MethodPut:
		out.limit = proxySmallBody
	case len(segments) == 2 && segments[0] == "me" && r.Method == http.MethodGet &&
		(segments[1] == "requests" || segments[1] == "mentions" || segments[1] == "operator-grants" || segments[1] == "operator-audit"):
	case len(segments) == 4 && segments[0] == "me" && segments[1] == "requests" && segments[3] == "reply" && r.Method == http.MethodPost:
		out.limit = proxySmallBody
	case len(segments) == 3 && segments[0] == "me" && segments[1] == "operator-grants" && r.Method == http.MethodDelete:
	case len(segments) == 1 && segments[0] == "telemetry" && r.Method == http.MethodPost:
		out.limit = proxySmallBody
	case len(segments) == 2 && segments[0] == "chat" && segments[1] == "channels" && r.Method == http.MethodGet:
	default:
		return proxyRoute{}, false
	}
	for _, part := range segments {
		out.path += "/" + url.PathEscape(part)
	}
	return out, true
}

func isHubProxyPath(path string) bool { return path == "/hub" || strings.HasPrefix(path, "/hub/") }

func proxyFail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Megamind-Proxy", "mm")
	writeJSON(w, status, apiError{Error: code, Message: http.StatusText(status)})
}

func (s *Server) hubProxy(w http.ResponseWriter, r *http.Request) {
	account := r.Header.Get("Megamind-Account")
	if strings.TrimSpace(account) == "" {
		proxyFail(w, 400, "account_required")
		return
	}
	route, ok := matchProxyRoute(r)
	if !ok {
		proxyFail(w, 404, "not_found")
		return
	}
	lease, err := s.E.OpenHubProxy(r.Context(), account, route.company)
	if errors.Is(err, engine.ErrHubProxyAccountChanged) {
		proxyFail(w, 409, "account_changed")
		return
	}
	if err != nil {
		proxyFail(w, 404, "not_found")
		return
	}
	defer lease.Close()
	if route.events && !lease.StartStream() {
		proxyFail(w, 429, "local_capacity")
		return
	}
	base := lease.Company.API() + route.path
	switch route.path {
	case "/mcp":
		base = lease.Company.MCPURL
	case "/events":
		base = lease.Company.EventsURL
	}
	dest, err := url.Parse(base)
	if err != nil {
		proxyFail(w, 502, "hub_unavailable")
		return
	}
	if r.URL.RawQuery != "" {
		if dest.RawQuery != "" {
			dest.RawQuery += "&"
		}
		dest.RawQuery += r.URL.RawQuery
	}
	var body *proxyLimitedBody
	var upstreamBody io.Reader
	if route.limit > 0 {
		if r.ContentLength > route.limit {
			proxyFail(w, 413, "request_too_large")
			return
		}
		if r.ContentLength != 0 {
			body = &proxyLimitedBody{ReadCloser: http.MaxBytesReader(nil, r.Body, route.limit)}
			upstreamBody = body
		}
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, dest.String(), upstreamBody)
	if err != nil {
		proxyFail(w, 502, "hub_unavailable")
		return
	}
	nominated := connectionHeaders(r.Header)
	if body != nil {
		req.ContentLength = r.ContentLength
		if nominated["content-length"] {
			req.ContentLength = -1
		}
	}
	req.Header["User-Agent"] = nil
	for _, name := range proxyRequestHeaders {
		if values := r.Header.Values(name); !nominated[strings.ToLower(name)] && len(values) > 0 {
			req.Header[name] = values
		}
	}
	response, err := lease.Do(req)
	if body != nil && body.tooLarge.Load() {
		if response != nil {
			response.Body.Close()
		}
		proxyFail(w, 413, "request_too_large")
		return
	}
	if err != nil {
		proxyFail(w, 502, "hub_unavailable")
		return
	}
	defer response.Body.Close()
	encoding := response.Header.Get("Content-Encoding")
	if encoding != "" && !strings.EqualFold(encoding, "identity") {
		proxyFail(w, 502, "invalid_hub_response")
		return
	}
	responseNominated := connectionHeaders(response.Header)
	for _, name := range proxyReplyHeaders {
		if responseNominated[strings.ToLower(name)] {
			continue
		}
		for _, value := range response.Header.Values(name) {
			if lease.ContainsBearer([]byte(value)) {
				proxyFail(w, 502, "invalid_hub_response")
				return
			}
		}
	}
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	// SSE only for a successful reply on an SSE-capable route, with a
	// Content-Type the hub did not nominate as hop-by-hop. Anything else
	// is bounded and scanned like an ordinary reply.
	sseRoute := route.events || route.path == "/mcp"
	if media == "text/event-stream" && sseRoute && !responseNominated["content-type"] && response.StatusCode >= 200 && response.StatusCode < 300 {
		if !lease.StartStream() {
			proxyFail(w, 429, "local_capacity")
			return
		}
		copyProxyHeaders(w, response)
		w.WriteHeader(response.StatusCode)
		streamProxyEvents(w, response.Body, lease)
		return
	}
	if route.attachment && response.StatusCode >= 200 && response.StatusCode < 300 {
		streamProxyReply(w, response, lease)
		return
	}
	if response.ContentLength > proxyReplyBody {
		proxyFail(w, 502, "upstream_too_large")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, proxyReplyBody+1))
	if len(raw) > proxyReplyBody {
		proxyFail(w, 502, "upstream_too_large")
		return
	}
	if err != nil || lease.ContainsBearer(raw) {
		proxyFail(w, 502, "invalid_hub_response")
		return
	}
	copyProxyHeaders(w, response)
	w.WriteHeader(response.StatusCode)
	if responseNominated["content-length"] && http.NewResponseController(w).Flush() != nil {
		return
	}
	_, _ = w.Write(raw)
}

// streamProxyReply forwards a successful attachment download. A known
// oversize length is refused before the status is sent. After that, any end
// other than the hub's clean EOF within proxyAttachmentBody (bearer found,
// body too large, upstream error, lease ended, write failed) aborts the
// connection, so the client sees a failed transfer, never a short success.
func streamProxyReply(w http.ResponseWriter, response *http.Response, lease *engine.HubProxy) {
	if response.ContentLength > proxyAttachmentBody {
		proxyFail(w, 502, "upstream_too_large")
		return
	}
	copyProxyHeaders(w, response)
	w.WriteHeader(response.StatusCode)
	out, finish := newProxyStream(w, lease.Context(), 30*time.Second)
	defer finish()
	if out.Flush() != nil {
		panic(http.ErrAbortHandler)
	}
	const flushBatch = 128 << 10
	overlap := lease.BearerOverlap()
	// buf[:held] is the unverified tail of the previous read; it is scanned
	// again together with the next read before it is forwarded.
	buf := make([]byte, overlap+64<<10)
	held, pending, first := 0, 0, true
	var total int64
	for {
		room := len(buf) - held
		n, err := response.Body.Read(buf[held:])
		total += int64(n)
		if total > proxyAttachmentBody {
			panic(http.ErrAbortHandler)
		}
		if err != nil && err != io.EOF {
			panic(http.ErrAbortHandler)
		}
		data := buf[:held+n]
		if n > 0 && lease.ContainsBearer(data) {
			panic(http.ErrAbortHandler)
		}
		send := len(data) - overlap
		if err == io.EOF {
			send = len(data)
		}
		if send > 0 {
			if _, werr := out.WriteNoFlush(data[:send]); werr != nil {
				panic(http.ErrAbortHandler)
			}
			held = copy(buf, data[send:])
			pending += send
		} else {
			held = len(data)
		}
		if pending > 0 && (first || pending >= flushBatch || err == io.EOF || n < room) {
			if out.Flush() != nil {
				panic(http.ErrAbortHandler)
			}
			pending, first = 0, false
		}
		if err == io.EOF {
			return
		}
	}
}

// A canceled lease sets an immediate write deadline to interrupt an in-flight
// write. Serialize deadline changes so a later write cannot undo cancellation.
type proxyStream struct {
	w          http.ResponseWriter
	controller *http.ResponseController
	ctx        context.Context
	timeout    time.Duration
	mu         sync.Mutex
	writing    bool
}

func newProxyStream(w http.ResponseWriter, ctx context.Context, timeout time.Duration) (*proxyStream, func()) {
	out := &proxyStream{w: w, controller: http.NewResponseController(w), ctx: ctx, timeout: timeout}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		out.mu.Lock()
		defer out.mu.Unlock()
		if out.writing {
			_ = out.controller.SetWriteDeadline(time.Now())
		}
	})
	return out, func() {
		if !stop() {
			<-done
		}
	}
}

func (out *proxyStream) run(write func() error) error {
	out.mu.Lock()
	if err := out.ctx.Err(); err != nil {
		out.mu.Unlock()
		return err
	}
	out.writing = true
	_ = out.controller.SetWriteDeadline(time.Now().Add(out.timeout))
	out.mu.Unlock()
	err := write()
	out.mu.Lock()
	defer out.mu.Unlock()
	out.writing = false
	if err == nil && out.ctx.Err() == nil {
		_ = out.controller.SetWriteDeadline(time.Time{})
	}
	return err
}
func (out *proxyStream) Flush() error { return out.run(out.controller.Flush) }
func (out *proxyStream) WriteNoFlush(p []byte) (n int, err error) {
	err = out.run(func() error {
		var e error
		n, e = out.w.Write(p)
		return e
	})
	return n, err
}
func (out *proxyStream) Write(p []byte) (n int, err error) {
	err = out.run(func() error {
		var e error
		n, e = out.w.Write(p)
		if e != nil {
			return e
		}
		return out.controller.Flush()
	})
	return n, err
}

type proxyLimitedBody struct {
	io.ReadCloser
	tooLarge atomic.Bool
}

func (b *proxyLimitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		b.tooLarge.Store(true)
	}
	return n, err
}

func connectionHeaders(h http.Header) map[string]bool {
	out := map[string]bool{}
	for _, v := range h.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			out[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	return out
}

func copyProxyHeaders(w http.ResponseWriter, response *http.Response) {
	w.Header().Del("Megamind-Proxy")
	nominated := connectionHeaders(response.Header)
	for _, name := range proxyReplyHeaders {
		if v := response.Header.Values(name); !nominated[strings.ToLower(name)] && len(v) > 0 {
			w.Header()[name] = v
		}
	}
	// Prevent the server from adding a date or sniffing an absent Content-Type.
	w.Header()["Date"] = nil
	if w.Header().Get("Content-Type") == "" {
		w.Header()["Content-Type"] = nil
	}
}

// Buffer only one SSE frame, so no bytes of a credential-bearing event can
// escape, even if the upstream split them across network reads.
func streamProxyEvents(w http.ResponseWriter, src io.Reader, lease *engine.HubProxy) {
	out, finish := newProxyStream(w, lease.Context(), 10*time.Second)
	defer finish()
	if out.Flush() != nil {
		return
	}
	var event []byte
	var lineHasData, previousCR bool
	flush := func(data []byte) bool {
		if lease.ContainsBearer(data) {
			return false
		}
		_, err := out.Write(data)
		return err == nil
	}
	buf := make([]byte, 4<<10)
	for {
		n, err := src.Read(buf)
		for _, b := range buf[:n] {
			if previousCR && b == '\n' {
				previousCR = false
				if len(event) == 0 {
					if !flush([]byte{'\n'}) {
						return
					}
					continue
				}
				if len(event) == proxyEventBody {
					return
				}
				event = append(event, b)
				continue
			}
			previousCR = b == '\r'
			if len(event) == proxyEventBody {
				return
			}
			event = append(event, b)
			if b != '\n' && b != '\r' {
				lineHasData = true
				continue
			}
			if !lineHasData {
				if !flush(event) {
					return
				}
				event = event[:0]
			}
			lineHasData = false
		}
		if err != nil {
			if err == io.EOF && len(event) > 0 {
				flush(event)
			}
			return
		}
	}
}
