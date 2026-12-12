package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/engine"
)

func downloadLease(t *testing.T) *engine.HubProxy {
	t.Helper()
	c, e, _, _ := start(t)
	signInMappedSession(t, c, t.TempDir())
	lease, err := e.OpenHubProxy(context.Background(), acc, "lumen")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Close)
	return lease
}

// chunkReader returns each chunk from its own Read call.
type chunkReader struct{ chunks [][]byte }

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[0])
	if r.chunks[0] = r.chunks[0][n:]; len(r.chunks[0]) == 0 {
		r.chunks = r.chunks[1:]
	}
	return n, nil
}

// streamDownload runs streamProxyReply and reports whether it aborted the
// connection.
func streamDownload(w http.ResponseWriter, body io.Reader, length int64, lease *engine.HubProxy) (aborted bool) {
	defer func() {
		if r := recover(); r != nil {
			if r != http.ErrAbortHandler {
				panic(r)
			}
			aborted = true
		}
	}()
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}}, Body: io.NopCloser(body), ContentLength: length}
	streamProxyReply(w, response, lease)
	return false
}

// leaseBearer recovers the bearer a lease adds to hub requests.
func leaseBearer(t *testing.T, lease *engine.HubProxy) string {
	t.Helper()
	var bearer string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}))
	defer hub.Close()
	req, _ := http.NewRequest("GET", hub.URL, nil)
	res, err := lease.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if bearer == "" {
		t.Fatal("no bearer")
	}
	return bearer
}

func TestHubProxyDownloadCatchesSplitBearer(t *testing.T) {
	lease := downloadLease(t)
	bearer := leaseBearer(t, lease)
	half := len(bearer) / 2
	for _, chunks := range [][]string{
		{"prefix-" + bearer[:half], bearer[half:] + "-suffix"},
		{bearer[:1], bearer[1:]},
		{strings.Repeat("p", 70<<10) + bearer[:half], bearer[half:]},
	} {
		parts := make([][]byte, len(chunks))
		for i, c := range chunks {
			parts[i] = []byte(c)
		}
		w := httptest.NewRecorder()
		aborted := streamDownload(w, &chunkReader{chunks: parts}, -1, lease)
		if !aborted || strings.Contains(w.Body.String(), bearer) {
			t.Fatalf("split bearer: aborted=%v, bearer forwarded=%v", aborted, strings.Contains(w.Body.String(), bearer))
		}
	}
	w := httptest.NewRecorder()
	clean := strings.Repeat("a", 100<<10)
	if streamDownload(w, &chunkReader{chunks: [][]byte{[]byte(clean[:7]), []byte(clean[7:])}}, -1, lease) || w.Body.String() != clean {
		t.Fatalf("clean download changed: %d bytes", w.Body.Len())
	}
}

func TestHubProxyDownloadRefusesKnownOversize(t *testing.T) {
	lease := downloadLease(t)
	w := httptest.NewRecorder()
	if streamDownload(w, strings.NewReader("small"), proxyAttachmentBody+1, lease) {
		t.Fatal("aborted instead of refusing")
	}
	var failure apiError
	if w.Code != 502 || w.Header().Get("Megamind-Proxy") != "mm" || json.Unmarshal(w.Body.Bytes(), &failure) != nil || failure.Error != "upstream_too_large" {
		t.Fatalf("known oversize: HTTP %d %q", w.Code, w.Body.String())
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// countingWriter discards the body and counts it.
type countingWriter struct {
	header http.Header
	code   int
	n      int64
}

func (w *countingWriter) Header() http.Header         { return w.header }
func (w *countingWriter) WriteHeader(code int)        { w.code = code }
func (w *countingWriter) Write(p []byte) (int, error) { w.n += int64(len(p)); return len(p), nil }
func (w *countingWriter) Flush()                      {}

func TestHubProxyDownloadAbortsUnknownOversize(t *testing.T) {
	lease := downloadLease(t)
	w := &countingWriter{header: http.Header{}}
	if !streamDownload(w, io.LimitReader(zeroReader{}, proxyAttachmentBody+1), -1, lease) || w.n > proxyAttachmentBody {
		t.Fatalf("oversize body of unknown length: forwarded %d bytes without aborting", w.n)
	}
	w = &countingWriter{header: http.Header{}}
	if streamDownload(w, io.LimitReader(zeroReader{}, proxyAttachmentBody), -1, lease) || w.n != proxyAttachmentBody {
		t.Fatalf("body at the limit: aborted or forwarded %d bytes", w.n)
	}
}

// Through the local API, an oversize download of unknown length fails on the
// client instead of ending as a short success.
func TestHubProxyOversizeDownloadFailsOnClient(t *testing.T) {
	c, hub := proxyFixture(t)
	hub.Lock(func() {
		hub.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.(http.Flusher).Flush() // no Content-Length: chunked
			block := make([]byte, 1<<20)
			for range proxyAttachmentBody/len(block) + 1 {
				if _, err := w.Write(block); err != nil {
					return
				}
			}
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := c.HTTP.Do(proxyRequest(t, c, ctx, "GET", "/hub/lumen/messages/one/attachments/blob.bin", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	n, err := io.Copy(io.Discard, res.Body)
	if err == nil {
		t.Fatalf("oversize download ended as a success after %d bytes", n)
	}
}
