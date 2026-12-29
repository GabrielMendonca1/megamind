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
	// No route takes more than four segments after the company.
	raw := strings.SplitN(r.URL.EscapedPath(), "/", 8)
	if len(raw) < 4 || len(raw) > 7 || raw[0] != "" || raw[1] != "hub" {
		return proxyRoute{}, false
	}
	parts := raw[2:]
	for i, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\%") || strings.ContainsFunc(decoded, unicode.IsControl) {
			return proxyRoute{}, false
		}
		parts[i] = decoded
	}
	out := proxyRoute{company: parts[0]}
	segments := parts[1:]
	// No decoded segment contains a slash. Match the method and exact
	// path together, and check the four variable paths segment by segment.
	switch r.Method + " " + strings.Join(segments, "/") {
	case "POST mcp", "GET mcp":
		out.limit = proxyRPCBody
	case "GET events":
		out.events = true
	case "POST send", "POST chat":
		out.limit = proxyUploadBody
	case "PUT devices/ssh-key", "POST devices/ssh-cert", "PUT board/offers", "POST telemetry":
		out.limit = proxySmallBody
	case "GET devices/ssh-profile", "GET devices/ssh-ca", "GET ops", "GET board", "GET chat/channels",
		"GET me/requests", "GET me/mentions", "GET me/operator-grants", "GET me/operator-audit":
	default:
		switch {
		case r.Method == "GET" && len(segments) == 4 && segments[2] == "attachments" &&
			(segments[0] == "chat" || segments[0] == "messages" || segments[0] == "requests"):
			out.attachment = true
		case r.Method == "GET" && len(segments) == 2 && segments[0] == "board":
		case r.Method == "POST" && len(segments) == 4 && segments[0] == "me" && segments[1] == "requests" && segments[3] == "reply":
			out.limit = proxySmallBody
		case r.Method == "DELETE" && len(segments) == 3 && segments[0] == "me" && segments[1] == "operator-grants":
		default:
			return proxyRoute{}, false
		}
	}
	for i, part := range segments {
		segments[i] = url.PathEscape(part)
	}
	out.path = "/" + strings.Join(segments, "/")
	return out, true
}

func isHubProxyPath(path string) bool { return path == "/hub" || strings.HasPrefix(path, "/hub/") }

func proxyFail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Megamind-Proxy", "mm")
	writeJSON(w, status, apiError{Error: code, Message: http.StatusText(status)})
}

func (s *Server) hubProxy(w http.ResponseWriter, r *http.Request) {
	owner := account(r)
	if strings.TrimSpace(owner) == "" {
		proxyFail(w, 400, "account_required")
		return
	}
	route, ok := matchProxyRoute(r)
	if !ok {
		proxyFail(w, 404, "not_found")
		return
	}
	lease, err := s.E.OpenHubProxy(r.Context(), owner, route.company)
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
	copyAllowed(req.Header, r.Header, proxyRequestHeaders, nominated)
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
		if total > proxyAttachmentBody || (err != nil && err != io.EOF) {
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
			if out.write(data[:send]) != nil {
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
func (out *proxyStream) write(p []byte) error {
	return out.run(func() error {
		_, err := out.w.Write(p)
		return err
	})
}

type proxyLimitedBody struct {
	io.ReadCloser
	tooLarge atomic.Bool
}

func (b *proxyLimitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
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

func copyAllowed(dst, src http.Header, names []string, nominated map[string]bool) {
	for _, name := range names {
		if values := src.Values(name); !nominated[strings.ToLower(name)] && len(values) > 0 {
			dst[name] = values
		}
	}
}

func copyProxyHeaders(w http.ResponseWriter, response *http.Response) {
	w.Header().Del("Megamind-Proxy")
	copyAllowed(w.Header(), response.Header, proxyReplyHeaders, connectionHeaders(response.Header))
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
		err := out.write(data)
		if err == nil {
			err = out.Flush()
		}
		return err == nil
	}
	buf := make([]byte, 4<<10)
	for {
		n, err := src.Read(buf)
		for _, b := range buf[:n] {
			crlf := previousCR && b == '\n'
			previousCR = b == '\r'
			if len(event) == proxyEventBody {
				return
			}
			event = append(event, b)
			if crlf && len(event) > 1 {
				continue // CR ended the line; keep LF in this frame
			}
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
