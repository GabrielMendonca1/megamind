package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"slices"

	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"megamind/node/internal/engine"
	"megamind/node/internal/fake"
)

func proxyFixture(t *testing.T) (*Client, *fake.Server) {
	t.Helper()
	c, _, hub, _ := start(t)
	signInMappedSession(t, c, t.TempDir())
	return c, hub
}
func proxyRequest(t *testing.T, c *Client, ctx context.Context, method, path string, body io.Reader) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, method, c.Endpoint.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+c.Endpoint.Token)
	r.Header.Set("Megamind-Account", acc)
	return r
}

func TestHubProxyMCPAndBoundaries(t *testing.T) {
	c, hub := proxyFixture(t)
	var calls atomic.Int32
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if auth == c.Endpoint.Token || auth == "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Client-Only") != "" {
				t.Error("client headers reached the hub")
			}
			if r.URL.Query().Has("redirect") {
				http.Redirect(w, r, "/api/lumen/mcp?followed=1", http.StatusTemporaryRedirect)
				return
			}
			if r.URL.Query().Has("echo") {
				fmt.Fprint(w, auth)
				return
			}
			if r.URL.Query().Has("followed") {
				t.Error("followed hub redirect")
			}
			if r.Method == "POST" && (r.Header.Get("Mcp-Protocol-Version") != "2025-06-18" || r.Header.Get("Mcp-Session-Id") != "local-fixture" || r.Header.Get("Accept") != "application/json" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Last-Event-Id") != "7" || r.ContentLength < 1) {
				t.Error("allowed request header missing")
			}
			w.Header().Set("Mcp-Session-Id", "hub-fixture")
			w.Header().Set("Mcp-Protocol-Version", "2025-06-18")
			w.Header().Set("Retry-After", "3")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Set-Cookie", "do-not-forward=1")
			w.Header().Set("X-Hub-Only", "1")
			body, _ := io.ReadAll(r.Body)
			if r.Method == "GET" {
				body = []byte(`{"get":true}`)
			}
			w.Write(body)
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hello","arguments":{"kinds":["message"],"hidden":true,"agent_protocol":"v7"}}}`,
	} {
		req := proxyRequest(t, c, ctx, "POST", "/hub/lumen/mcp", strings.NewReader(body))
		for k, v := range map[string]string{"Cookie": "client=1", "X-Client-Only": "1", "Mcp-Protocol-Version": "2025-06-18", "Mcp-Session-Id": "local-fixture", "Accept": "application/json", "Content-Type": "application/json", "Last-Event-Id": "7"} {
			req.Header.Set(k, v)
		}
		res, err := c.HTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || string(got) != body || res.Header.Get("Mcp-Session-Id") != "hub-fixture" || res.Header.Get("Mcp-Protocol-Version") != "2025-06-18" || res.Header.Get("Retry-After") != "3" || res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Set-Cookie") != "" || res.Header.Get("X-Hub-Only") != "" {
			t.Fatalf("proxy MCP: status=%d headers=%v body=%s", res.StatusCode, res.Header, got)
		}
	}
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/hub/lumen/mcp", 200}, {"/hub/lumen/mcp?redirect=1", 307}, {"/hub/lumen/mcp?echo=1", 502},
		{"/hub/lumen/unknown", 404}, {"/hub/foreign/mcp", 404}, {"/hub/lumen/messages/a/attachments/%2E%2E", 404}, {"/hub/lumen/messages/a/attachments/a%2fb", 404}, {"/hub/lumen/../lumen/mcp", 404},
	} {
		res, err := c.HTTP.Do(proxyRequest(t, c, ctx, "GET", tc.path, nil))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.code || res.Header.Get("Location") != "" {
			t.Errorf("%s: HTTP %d (want %d)", tc.path, res.StatusCode, tc.code)
		}
	}
	if calls.Load() != 5 {
		t.Fatalf("upstream calls: %d", calls.Load())
	}
}

func TestHubProxyStreamsMultipartAndDownloadsAttachment(t *testing.T) {
	c, hub := proxyFixture(t)
	arrived := make(chan struct{}, 1)
	const contentType = "multipart/form-data; boundary=fixture"
	const first = "--fixture\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\n"
	const last = "abc\r\n--fixture--\r\n"
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				w.Header().Set("Content-Disposition", `attachment; filename="fixture.txt"`)
				fmt.Fprint(w, "download")
				return
			}
			if r.Header.Get("Content-Type") != contentType {
				t.Error("multipart boundary lost")
			}
			prefix := make([]byte, len(first))
			if _, err := io.ReadFull(r.Body, prefix); err != nil || string(prefix) != first {
				t.Error("initial multipart chunk lost")
			}
			arrived <- struct{}{}
			rest, err := io.ReadAll(r.Body)
			if err != nil || string(rest) != last {
				t.Error("multipart tail lost")
			}
			w.WriteHeader(http.StatusCreated)
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	for _, route := range []string{"send", "chat"} {
		reader, writer := io.Pipe()
		req := proxyRequest(t, c, ctx, "POST", "/hub/lumen/"+route, reader)
		req.Header.Set("Content-Type", contentType)
		done := make(chan error, 1)
		go func() {
			res, err := c.HTTP.Do(req)
			if err == nil {
				res.Body.Close()
				if res.StatusCode != 201 {
					err = fmt.Errorf("upload status %d", res.StatusCode)
				}
			}
			done <- err
		}()
		go func() { _, _ = io.WriteString(writer, first) }()
		select {
		case <-arrived:
		case err := <-done:
			writer.Close()
			t.Fatalf("upload finished before hub saw first chunk: %v", err)
		case <-ctx.Done():
			writer.Close()
			t.Fatal("hub did not receive chunk before end of upload")
		}
		_, _ = io.WriteString(writer, last)
		writer.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, route := range []string{"chat", "messages", "requests"} {
		res, err := c.HTTP.Do(proxyRequest(t, c, ctx, "GET", "/hub/lumen/"+route+"/item/attachments/fixture.txt", nil))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || string(b) != "download" || res.Header.Get("Content-Disposition") != `attachment; filename="fixture.txt"` {
			t.Fatalf("download %s: HTTP %d %q", route, res.StatusCode, b)
		}
	}
}

func TestHubProxySSEFlushCapacityAndBearerRefusal(t *testing.T) {
	c, hub := proxyFixture(t)
	leak := make(chan struct{})
	protected := make(chan struct{}, 1)
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: fixture\ndata: ready\n\n")
			w.(http.Flusher).Flush()
			if r.URL.Query().Has("echo") {
				select {
				case <-leak:
					fmt.Fprintf(w, "data: %s\n\n", strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
			<-r.Context().Done()
			if r.URL.Query().Has("echo") {
				protected <- struct{}{}
			}
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var bodies []io.ReadCloser
	defer func() {
		for _, b := range bodies {
			b.Close()
		}
	}()
	for i := 0; i < 8; i++ {
		path := "/hub/lumen/events"
		if i == 0 {
			path += "?echo=1"
		}
		res, err := c.HTTP.Do(proxyRequest(t, c, ctx, "GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("SSE %d: HTTP %d", i, res.StatusCode)
		}
		if i == 0 {
			stream := bufio.NewReader(res.Body)
			for _, want := range []string{"event: fixture\n", "data: ready\n", "\n"} {
				line, err := stream.ReadString('\n')
				if err != nil || line != want {
					t.Fatalf("unflushed SSE: %q (%v)", line, err)
				}
			}
			close(leak)
			if line, err := stream.ReadString('\n'); err != io.EOF || line != "" {
				t.Fatal("SSE did not suppress bearer and end")
			}
			select {
			case <-protected:
			case <-ctx.Done():
				t.Fatal("upstream SSE not closed")
			}
			// Replace the closed secret-bearing stream in the capacity count.
			res2, err := c.HTTP.Do(proxyRequest(t, c, ctx, "GET", "/hub/lumen/events", nil))
			if err != nil {
				t.Fatal(err)
			}
			bodies = append(bodies, res2.Body)
			if res2.StatusCode != 200 {
				t.Fatalf("replacement stream: %d", res2.StatusCode)
			}
		}
	}
	res, err := c.HTTP.Do(proxyRequest(t, c, ctx, "GET", "/hub/lumen/events", nil))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 429 || res.Header.Get("Megamind-Proxy") != "mm" {
		t.Fatalf("SSE capacity: HTTP %d, marker %q", res.StatusCode, res.Header.Get("Megamind-Proxy"))
	}
}

func TestHubProxyEventStreamsEndOnAccountSwitch(t *testing.T) {
	const other = "acc_bbbbbbbbbbbbbbbbbbbb"
	c, _, hub, _ := start(t)
	hub.Lock(func() { hub.Members[other] = []string{"lumen"} })
	signInMappedSession(t, c, t.TempDir())
	var login struct {
		URL string `json:"authorize_url"`
	}
	sessionCall(t, c, "POST", "/v1/account/login", map[string]bool{"open_browser": false}, &login)
	if err := hub.Authorize(other, login.URL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for {
		var st struct {
			Account struct{ ID string }
			Login   struct{ State string }
		}
		sessionCall(t, c, "GET", "/v1/status", nil, &st)
		if st.Account.ID == other && st.Login.State == "done" {
			break
		}
		if ctx.Err() != nil || st.Login.State == "failed" {
			t.Fatalf("fixture login: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	folder := t.TempDir()
	mapSessionProject(t, c, other, "site", folder)
	openSession(t, c, sessionA, folder, "pi", os.Getpid())
	closed := make(chan struct{})
	byeStarted, finishBye := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finishBye) })
	defer release()
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/lumen/mcp" {
				var call struct{ Params struct{ Name string } }
				_ = json.NewDecoder(r.Body).Decode(&call)
				if call.Params.Name == "bye" {
					close(byeStarted)
					<-finishBye
				}
			}
			if !r.URL.Query().Has("switch_fixture") {
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"items":[]}}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: before switch\r\r")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(closed)
		})
	})
	open := proxyRequest(t, c, ctx, "GET", "/hub/lumen/events?switch_fixture=1", nil)
	open.Header.Set("Megamind-Account", other)
	res, err := c.HTTP.Do(open)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	frame := make([]byte, len("data: before switch\r\r"))
	if _, err := io.ReadFull(res.Body, frame); err != nil || string(frame) != "data: before switch\r\r" {
		t.Fatalf("CR-framed event was not flushed: %q (%v)", frame, err)
	}
	switched := make(chan error, 1)
	go func() { switched <- c.Do(ctx, "POST", "/v1/account/switch", map[string]string{"account": acc}, nil) }()
	select {
	case <-byeStarted:
	case <-ctx.Done():
		t.Fatal("switch did not reach old account bye")
	}
	requestSent := make(chan struct{})
	req := proxyRequest(t, c, ctx, "GET", "/hub/lumen/mcp", nil)
	req.Header.Set("Megamind-Account", other)
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { close(requestSent) }}))
	queued := make(chan proxyResult, 1)
	go func() { queued <- readProxyResult(c, req) }()
	select {
	case <-requestSent:
	case <-ctx.Done():
		t.Fatal("queued request not sent")
	}
	release()
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	if result := <-queued; !result.isFailure(409, "account_changed") {
		t.Errorf("queued request: %+v", result)
	}
	reconnect := proxyRequest(t, c, ctx, "GET", "/hub/lumen/events", nil)
	reconnect.Header.Set("Megamind-Account", other)
	assertProxyFailure(t, c, reconnect, 409, "account_changed")
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("old hub still streaming after switch")
	}
	if _, err := res.Body.Read(frame); err != io.EOF {
		t.Fatalf("old local stream stayed open: %v", err)
	}
}

func TestHubProxySSEGlobalCapacity(t *testing.T) {
	c, _, hub, _ := start(t)
	companies := []string{"lumen", "alpha", "bravo", "charlie", "delta"}
	hub.Lock(func() {
		for _, slug := range companies {
			hub.Names[slug] = slug
		}
		hub.Members[acc] = companies
	})
	signInMappedSession(t, c, t.TempDir())
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: ready\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for i := range 32 {
		res, err := c.HTTP.Do(proxyRequest(t, c, ctx, "GET", "/hub/"+companies[i/8]+"/events", nil))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("event stream %d: HTTP %d", i, res.StatusCode)
		}
	}
	assertProxyFailure(t, c, proxyRequest(t, c, ctx, "GET", "/hub/delta/events", nil), 429, "local_capacity")
}

func TestHubProxySSHAndOpsAllowlist(t *testing.T) {
	c, hub := proxyFixture(t)
	var calls atomic.Int32
	const keyBody = `{"public_key":"fixture"}`
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Method == http.MethodPut {
				b, err := io.ReadAll(r.Body)
				if err != nil || r.Header.Get("Content-Type") != "application/json" || string(b) != keyBody {
					t.Error("SSH key JSON was not forwarded")
				}
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"path": %q}`, r.URL.Path)
		})
	})
	for _, tc := range []struct{ method, path string }{{"PUT", "/devices/ssh-key"}, {"GET", "/devices/ssh-profile"}, {"GET", "/devices/ssh-ca"}, {"POST", "/devices/ssh-cert"}, {"GET", "/ops"}} {
		var body io.Reader
		if tc.method == "PUT" {
			body = strings.NewReader(keyBody)
		}
		req := proxyRequest(t, c, context.Background(), tc.method, "/hub/lumen"+tc.path, body)
		req.Header.Set("Content-Type", "application/json")
		res, err := c.HTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var got struct{ Path string }
		err = json.NewDecoder(res.Body).Decode(&got)
		res.Body.Close()
		if res.StatusCode != 200 || err != nil || got.Path != "/api/lumen"+tc.path {
			t.Errorf("%s: status=%d path=%q err=%v", tc.path, res.StatusCode, got.Path, err)
		}
	}
	assertProxyFailure(t, c, proxyRequest(t, c, context.Background(), "GET", "/hub/lumen/sessions/fixture/history", nil), 404, "not_found")
	req := proxyRequest(t, c, context.Background(), "PUT", "/hub/lumen/devices/ssh-key", strings.NewReader(strings.Repeat("x", (64<<10)+1)))
	res, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 413 || calls.Load() != 5 {
		t.Fatalf("oversized SSH key: HTTP %d, hub calls=%d", res.StatusCode, calls.Load())
	}
}

func TestHubProxyMarksOnlyLocalErrors(t *testing.T) {
	c, hub := proxyFixture(t)
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("transport") {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					conn.Close()
				}
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			if r.URL.Query().Has("echo") {
				fmt.Fprint(w, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
				return
			}
			w.Header().Set("Megamind-Proxy", "spoof")
			w.WriteHeader(403)
			fmt.Fprint(w, "hub body")
		})
	})
	for _, tc := range []struct {
		path, code string
		status     int
		origin     bool
	}{
		{"/hub/lumen/mcp", "browser_origin", 403, true}, {"/hub/unknown/mcp", "not_found", 404, false}, {"/hub/lumen/not-allowed", "not_found", 404, false}, {"/hub/lumen/mcp?echo=1", "invalid_hub_response", 502, false}, {"/hub/lumen/mcp?transport=1", "hub_unavailable", 502, false},
	} {
		req := proxyRequest(t, c, context.Background(), "GET", tc.path, nil)
		if tc.origin {
			req.Header.Set("Origin", "https://fixture.test")
		}
		res, err := c.HTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]string
		err = json.NewDecoder(res.Body).Decode(&got)
		res.Body.Close()
		if res.StatusCode != tc.status || res.Header.Get("Megamind-Proxy") != "mm" || err != nil || len(got) != 2 || got["error"] != tc.code || got["message"] == "" {
			t.Errorf("%s: status=%d marker=%q body=%v error=%v", tc.path, res.StatusCode, res.Header.Get("Megamind-Proxy"), got, err)
		}
	}
	missing := proxyRequest(t, c, context.Background(), "GET", "/hub/lumen/mcp", nil)
	missing.Header.Del("Megamind-Account")
	assertProxyFailure(t, c, missing, 400, "account_required")
	res, err := c.HTTP.Do(proxyRequest(t, c, context.Background(), "GET", "/hub/lumen/mcp", nil))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 403 || res.Header.Get("Megamind-Proxy") != "" || string(got) != "hub body" {
		t.Fatalf("hub error not transparent: HTTP %d %q", res.StatusCode, got)
	}
}

func TestHubProxyRotationEndsCompanySSE(t *testing.T) {
	c, hub := proxyFixture(t)
	stopped := make(chan struct{})
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: ready\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(stopped)
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := c.HTTP.Do(proxyRequest(t, c, ctx, "GET", "/hub/lumen/events", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("events: %d", res.StatusCode)
	}
	sessionCall(t, c, "POST", "/v1/companies/lumen/rotate", nil, nil)
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("rotated hub stream stayed open")
	}
	if _, err := io.ReadAll(res.Body); err != nil {
		t.Fatalf("local stream did not end: %v", err)
	}
}

func TestHubProxyStreamsBinaryAndBoundsText(t *testing.T) {
	c, hub := proxyFixture(t)
	release := make(chan struct{})
	// The proxy holds back a bearer-length tail until the next read, so the
	// prefix is longer than a bearer.
	first := "binary-prefix" + strings.Repeat("p", 256)
	const tailSize = 33 << 20
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.URL.Path, "/attachments/") {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `"`+strings.Repeat("x", 1<<20)+`"`)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			fmt.Fprint(w, first)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			var block [32 << 10]byte
			for i := 0; i < tailSize/len(block); i++ {
				if _, err := w.Write(block[:]); err != nil {
					return
				}
			}
		})
	})
	res, err := c.HTTP.Do(proxyRequest(t, c, context.Background(), "GET", "/hub/lumen/mcp", nil))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 502 {
		t.Errorf("oversize JSON: HTTP %d", res.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	res, err = c.HTTP.Do(proxyRequest(t, c, ctx, "GET", "/hub/lumen/messages/one/attachments/blob.bin", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	head := make([]byte, 128)
	_, err = io.ReadFull(res.Body, head)
	if err != nil || string(head) != first[:len(head)] || res.StatusCode != 200 {
		t.Fatalf("binary prefix: status=%d, %q (%v)", res.StatusCode, head, err)
	}
	close(release)
	if n, err := io.Copy(io.Discard, res.Body); err != nil || n != int64(len(first)-len(head)+tailSize) {
		t.Fatalf("binary tail: %d (%v)", n, err)
	}
}

type proxyResult struct {
	status int
	marker string
	body   string
	err    error
}

func readProxyResult(c *Client, r *http.Request) proxyResult {
	res, err := c.HTTP.Do(r)
	if err != nil {
		return proxyResult{err: err}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	return proxyResult{res.StatusCode, res.Header.Get("Megamind-Proxy"), string(raw), err}
}
func (p proxyResult) isFailure(status int, code string) bool {
	var failure apiError
	return p.err == nil && p.status == status && p.marker == "mm" && json.Unmarshal([]byte(p.body), &failure) == nil && failure.Error == code && failure.Message != ""
}
func assertProxyFailure(t *testing.T, c *Client, r *http.Request, status int, code string) {
	t.Helper()
	if got := readProxyResult(c, r); !got.isFailure(status, code) {
		t.Fatalf("want %d %s: %+v", status, code, got)
	}
}

func TestHubProxyScansAllRepliesExceptSuccessfulDownloads(t *testing.T) {
	c, hub := proxyFixture(t)
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.URL.Query().Has("large") {
				fmt.Fprint(w, strings.Repeat("x", (1<<20)+1))
				return
			}
			if r.URL.Query().Has("error") {
				w.WriteHeader(404)
			}
			fmt.Fprint(w, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		})
	})
	for _, route := range []string{"/hub/lumen/mcp", "/hub/lumen/ops", "/hub/lumen/devices/ssh-profile", "/hub/lumen/messages/one/attachments/blob.bin?error"} {
		if got := readProxyResult(c, proxyRequest(t, c, context.Background(), "GET", route, nil)); !got.isFailure(502, "invalid_hub_response") {
			t.Errorf("%s: want a local bearer refusal, got HTTP %d", route, got.status)
		}
	}
	for _, route := range []string{"/hub/lumen/mcp?large", "/hub/lumen/ops?large"} {
		got := readProxyResult(c, proxyRequest(t, c, context.Background(), "GET", route, nil))
		if !got.isFailure(502, "upstream_too_large") {
			t.Errorf("%s: want local size refusal, got HTTP %d", route, got.status)
		}
	}
}

func TestHubProxyStripsConnectionNominatedHeaders(t *testing.T) {
	c, hub := proxyFixture(t)
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Content-Type") != "" || r.Header.Get("Mcp-Session-Id") != "" || r.ContentLength >= 0 {
				t.Error("request forwarded connection-specific headers")
			}
			if r.Header.Get("Accept") != "application/json" || r.Header.Get("Megamind-Account") != "" {
				t.Error("request lost Accept or forwarded local account")
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Add("Connection", "mcp-protocol-version, Cache-Control")
			w.Header().Add("Connection", "retry-after")
			w.Header().Set("Mcp-Protocol-Version", "fixture")
			w.Header().Set("Retry-After", "7")
			w.Header().Set("Cache-Control", "private")
			w.Header().Set("Mcp-Session-Id", "keep")
			fmt.Fprint(w, `{}`)
		})
	})
	req := proxyRequest(t, c, context.Background(), "POST", "/hub/lumen/mcp", strings.NewReader(`{}`))
	req.Header.Add("Connection", "Content-Type, McP-SeSsIoN-iD")
	req.Header.Add("Connection", "Content-Length")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Session-Id", "drop")
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Mcp-Protocol-Version") != "" || res.Header.Get("Retry-After") != "" || res.Header.Get("Cache-Control") != "" || res.Header.Get("Mcp-Session-Id") != "keep" {
		t.Fatalf("response HTTP %d %v", res.StatusCode, res.Header)
	}
}

func TestHubProxyHeaderDeadlineReleasesSSESlot(t *testing.T) {
	c, _, hub, _ := startWithOptions(t, nil, func(opt *engine.Options) { opt.HubProxyHeaderTimeout = 300 * time.Millisecond })
	signInMappedSession(t, c, t.TempDir())
	entered := make(chan struct{}, 8)
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("stall") {
				entered <- struct{}{}
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: ok\n\n")
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan proxyResult, 8)
	for range 8 {
		req := proxyRequest(t, c, ctx, "GET", "/hub/lumen/events?stall", nil)
		go func() { done <- readProxyResult(c, req) }()
	}
	for range 8 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("missing upstream stream")
		}
	}
	for range 8 {
		if got := <-done; !got.isFailure(502, "hub_unavailable") {
			t.Fatalf("header deadline: %+v", got)
		}
	}
	if got := readProxyResult(c, proxyRequest(t, c, ctx, "GET", "/hub/lumen/events", nil)); got.status != 200 {
		t.Fatalf("slot not released: %+v", got)
	}
}

func TestHubProxyRotationInterruptsBlockedBinaryWrite(t *testing.T) {
	c, e, hub, layout := start(t)
	signInMappedSession(t, c, t.TempDir())
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			fmt.Fprint(w, "binary fixture")
		})
	})
	req := proxyRequest(t, c, context.Background(), "GET", "/hub/lumen/messages/one/attachments/blob.bin", nil)
	srv := &Server{E: e, Layout: layout, endpoint: c.Endpoint, host: req.Host}
	w := &blockedProxyWriter{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), interrupt: make(chan struct{})}
	stop := sync.OnceFunc(func() { close(w.interrupt) })
	defer stop()
	w.stop = stop
	done := make(chan struct{})
	aborted := false
	started := time.Now()
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				if r != http.ErrAbortHandler {
					panic(r)
				}
				aborted = true
			}
		}()
		srv.Handler().ServeHTTP(w, req)
	}()
	select {
	case <-w.writing:
	case <-time.After(2 * time.Second):
		t.Fatal("write did not begin")
	}
	deadline := w.writeDeadline.Load()
	sessionCall(t, c, "POST", "/v1/companies/lumen/rotate", nil, nil)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("rotation did not interrupt blocked write")
		stop()
		<-done
	}
	if !aborted {
		t.Error("interrupted download did not abort the connection")
	}
	if d := time.Unix(0, deadline).Sub(started); d < 29*time.Second || d > 32*time.Second {
		t.Errorf("binary write deadline = %v", d)
	}
}

type blockedProxyWriter struct {
	*httptest.ResponseRecorder
	writing, interrupt chan struct{}
	writeDeadline      atomic.Int64
	stop               func()
}

func (w *blockedProxyWriter) SetWriteDeadline(at time.Time) error {
	if at.IsZero() {
		return nil
	}
	if time.Until(at) < time.Second {
		w.stop()
	} else {
		w.writeDeadline.Store(at.UnixNano())
	}
	return nil
}
func (w *blockedProxyWriter) Write(p []byte) (int, error) {
	close(w.writing)
	<-w.interrupt
	return 0, context.DeadlineExceeded
}

// Only a successful reply on an SSE-capable route (events, mcp) streams as
// SSE; an error or another route labelled text/event-stream is bounded
// like any other reply (review 2026-12-06).
func TestHubProxySSEOnlyForSuccessfulSSERoutes(t *testing.T) {
	c, hub := proxyFixture(t)
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if r.URL.Query().Has("hide") {
				w.Header().Set("Connection", "Content-Type")
			}
			if !r.URL.Query().Has("ok") {
				w.WriteHeader(404)
			}
			for range 70 {
				fmt.Fprint(w, "data: "+strings.Repeat("x", 16<<10)+"\n\n")
			}
		})
	})
	for _, route := range []string{"/hub/lumen/messages/one/attachments/blob.bin", "/hub/lumen/events", "/hub/lumen/ops?ok", "/hub/lumen/mcp?ok&hide"} {
		if got := readProxyResult(c, proxyRequest(t, c, context.Background(), "GET", route, nil)); !got.isFailure(502, "upstream_too_large") {
			t.Errorf("%s: want the 1 MiB cap, got HTTP %d", route, got.status)
		}
	}
}

func TestHubProxyV2(t *testing.T) {
	c, hub := proxyFixture(t)
	var calls atomic.Int32
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Query().Has("leak") {
				fmt.Fprint(w, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
				return
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			fmt.Fprintf(w, "%s %s %d", r.Method, r.URL.RequestURI(), len(b))
		})
	})
	for _, tc := range []struct{ method, path, wrong string }{
		{"GET", "/me/requests?box=inbox&cursor=x%2Fy", "POST"}, {"POST", "/me/requests/item-1/reply", "GET"},
		{"GET", "/me/mentions?limit=10", "POST"}, {"GET", "/me/operator-grants", "POST"},
		{"DELETE", "/me/operator-grants/actor:pb:target", "GET"}, {"GET", "/me/operator-audit?limit=5", "POST"},
		{"POST", "/telemetry", "GET"}, {"GET", "/chat/channels", "POST"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			path := "/hub/lumen" + tc.path
			req := func(method, path string, body io.Reader) *http.Request {
				return proxyRequest(t, c, t.Context(), method, path, body)
			}
			before := calls.Load()
			noAccount := req(tc.method, path, nil)
			noAccount.Header.Del("Megamind-Account")
			assertProxyFailure(t, c, noAccount, 400, "account_required")
			assertProxyFailure(t, c, req(tc.wrong, path, nil), 404, "not_found")
			var body io.Reader
			size := 0
			if tc.method == "POST" {
				size = 64 << 10
				body = strings.NewReader(strings.Repeat("x", size))
				assertProxyFailure(t, c, req(tc.method, path, strings.NewReader(strings.Repeat("x", size+1))), 413, "request_too_large")
			}
			if calls.Load() != before {
				t.Fatal("rejected request reached hub")
			}
			got := readProxyResult(c, req(tc.method, path, body))
			want := fmt.Sprintf("%s /api/lumen%s %d", tc.method, tc.path, size)
			if got.err != nil || got.status != 200 || got.body != want {
				t.Fatalf("want %q: %+v", want, got)
			}
			separator := "?"
			if strings.Contains(path, "?") {
				separator = "&"
			}
			assertProxyFailure(t, c, req(tc.method, path+separator+"leak", nil), 502, "invalid_hub_response")
		})
	}
	for _, path := range []string{"/me/requests/a/b/reply", "/me/requests/a%2Fb/reply", "/me/requests/%2e%2e/reply", "/me/requests/a%252Fb/reply", "/me/requests/a%5Cb/reply"} {
		assertProxyFailure(t, c, proxyRequest(t, c, t.Context(), "POST", "/hub/lumen"+path, nil), 404, "not_found")
	}
	for _, path := range []string{"/me/operator-grants/%2e%2e", "/me/operator-grants/a%2Fb", "/me/operator-grants/a/b"} {
		assertProxyFailure(t, c, proxyRequest(t, c, t.Context(), "DELETE", "/hub/lumen"+path, nil), 404, "not_found")
	}
	var status engine.StatusView
	if err := c.Do(t.Context(), "GET", "/v1/status", nil, &status); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"hub_proxy_v1", "hub_proxy_v2"} {
		if !slices.Contains(status.Features, f) {
			t.Fatalf("status lacks %s", f)
		}
	}
}

// The routes of the company board, and nothing beside them.
func TestHubProxyBoard(t *testing.T) {
	c, hub := proxyFixture(t)
	var got []string
	var mu sync.Mutex
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			got = append(got, r.Method+" "+r.URL.RequestURI()+" "+string(b))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.Method == "POST" {
				w.WriteHeader(409)
				io.WriteString(w, `{"error":{"code":"already_taken","message":"bob already has this task.","taken_by":{"id":"u"}}}`)
				return
			}
			io.WriteString(w, `{"items":[],"next_cursor":null}`)
		})
	})
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/hub/lumen/board?project=site&state=open&limit=20&cursor=abc", "", 200},
		{"GET", "/hub/lumen/board/post00000000001", "", 200},
		{"PUT", "/hub/lumen/board/offers", `{"enabled":false}`, 200},
		{"POST", "/hub/lumen/me/requests/post00000000001/reply", `{"status":"accepted"}`, 409},
	} {
		res, err := c.HTTP.Do(proxyRequest(t, c, t.Context(), tc.method, tc.path, strings.NewReader(tc.body)))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != tc.status || tc.status == 409 && !strings.Contains(string(b), `"taken_by":{"id":"u"}`) {
			t.Fatalf("%s %s: HTTP %d %s", tc.method, tc.path, res.StatusCode, b)
		}
		want := tc.method + " " + strings.Replace(tc.path, "/hub/lumen", "/api/lumen", 1) + " " + tc.body
		if last := got[len(got)-1]; last != want {
			t.Fatalf("the hub got %q, want %q", last, want)
		}
	}
	for _, tc := range [][2]string{{"POST", "/board"}, {"PUT", "/board"}, {"PUT", "/board/post00000000001"}, {"DELETE", "/board/post00000000001"}, {"GET", "/board/a/b"}} {
		assertProxyFailure(t, c, proxyRequest(t, c, t.Context(), tc[0], "/hub/lumen"+tc[1], nil), 404, "not_found")
	}
}
