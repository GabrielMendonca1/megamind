//go:build testing

package megamind_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/stretchr/testify/require"
)

func TestOmniTimeReport(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	omniProjectsFile(t, omniProjectsSample)
	omniJSON(t, a.request("POST", "/api/omni/projects/sync", omniAdminToken(t, a), nil), 200)
	today := time.Now().UTC().Format("2006-01-02")
	day := func(seconds float64) map[string]any {
		return map[string]any{"date": today, "repo_key": "github.com/omni-tech/infra", "seconds": seconds}
	}
	args := func(days ...any) map[string]any { return map[string]any{"days": days} }
	input := args(day(3600))
	omniJSON(t, a.request("POST", "/api/omni/mcp", a.token, omniCall("time_report", input)), 401)
	omniJSON(t, a.request("POST", "/api/omni/mcp", "", omniCall("time_report", input)), 401)
	require.Equal(t, float64(1), a.tool(t, token, "time_report", input)["reported"])
	a.tool(t, token, "time_report", input)
	rows, err := a.app.FindAllRecords("mm_time_entries")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, deviceID, rows[0].GetString("device"))
	require.Equal(t, a.user.Id, rows[0].GetString("owner"))
	require.Equal(t, "mainframe", rows[0].GetString("project"))
	id := rows[0].Id
	// Concurrent retries remain a single absolute value, not a sum.
	var wg sync.WaitGroup
	responses := make([]*httptest.ResponseRecorder, 4)
	for i := range responses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			responses[i] = a.request("POST", "/api/omni/mcp", token, omniCall("time_report", args(day(1800.5))))
		}(i)
	}
	wg.Wait()
	for _, r := range responses {
		result := omniJSON(t, r, 200)["result"].(map[string]any)
		require.NotEqual(t, true, result["isError"])
	}
	rows, err = a.app.FindAllRecords("mm_time_entries")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, id, rows[0].Id)
	require.Equal(t, 1800.5, rows[0].GetFloat("seconds"))
	// Concurrent first submissions also share one unique row.
	fresh := day(120)
	fresh["repo_key"] = "github.com/omni-tech/pi"
	for i := range responses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			responses[i] = a.request("POST", "/api/omni/mcp", token, omniCall("time_report", args(fresh)))
		}(i)
	}
	wg.Wait()
	for _, r := range responses {
		result := omniJSON(t, r, 200)["result"].(map[string]any)
		require.NotEqual(t, true, result["isError"])
	}
	freshRows, err := a.app.FindRecordsByFilter("mm_time_entries", "project = 'pi'", "", 10, 0)
	require.NoError(t, err)
	require.Len(t, freshRows, 1)
	require.Equal(t, 120.0, freshRows[0].GetFloat("seconds"))
	// Canonical project id and repo identity address the same daily row; zero clears.
	a.tool(t, token, "time_report", args(map[string]any{"date": today, "project_id": "mainframe", "seconds": 0}))
	row, err := a.app.FindRecordById("mm_time_entries", id)
	require.NoError(t, err)
	require.Zero(t, row.GetFloat("seconds"))
	second, _ := a.enroll(t)
	a.tool(t, second, "time_report", input)
	rows, err = a.app.FindAllRecords("mm_time_entries")
	require.NoError(t, err)
	require.Len(t, rows, 3)
	for _, bad := range []map[string]any{
		{"seconds": -1}, {"seconds": 86401}, {"seconds": "60"}, {"seconds": nil},
		{"date": "2026-02-30"}, {"date": time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")},
		{"date": time.Now().UTC().AddDate(0, 0, -90).Format("2006-01-02")},
		{"repo_key": "https://github.com/omni-tech/infra"}, {"repo_key": ""}, {"owner": "spoof"}, {"project_id": nil},
	} {
		d := day(60)
		for k, v := range bad {
			d[k] = v
		}
		require.Equal(t, "invalid_request", a.toolError(t, token, "time_report", args(d)))
	}
	d := day(60)
	delete(d, "seconds")
	require.Equal(t, "invalid_request", a.toolError(t, token, "time_report", args(d)))
	require.Equal(t, "invalid_request", a.toolError(t, token, "time_report", args()))
	many := make([]any, 401)
	for i := range many {
		many[i] = day(60)
	}
	require.Equal(t, "invalid_request", a.toolError(t, token, "time_report", args(many...)))
	require.Equal(t, "invalid_request", a.toolError(t, token, "time_report", args(day(10), day(20))))
	d = day(60)
	d["project_id"] = "pi"
	require.Equal(t, "invalid_request", a.toolError(t, token, "time_report", args(d)))
	d = day(60)
	d["repo_key"] = "github.com/unknown/repo"
	require.Equal(t, "not_found", a.toolError(t, token, "time_report", args(day(50), d)))
	row, err = a.app.FindRecordById("mm_time_entries", id)
	require.NoError(t, err)
	require.Zero(t, row.GetFloat("seconds"), "batch must roll back")
	d = day(86400)
	d["date"] = time.Now().UTC().AddDate(0, 0, -89).Format("2006-01-02")
	a.tool(t, token, "time_report", args(d))
	// Other human partners see the report, but devices and anonymous callers cannot read collections.
	other, err := beszelTests.CreateUserWithRole(a.app, "time-partner@example.com", "password123", "user")
	require.NoError(t, err)
	otherToken, err := other.NewAuthToken()
	require.NoError(t, err)
	path := "/api/collections/mm_time_entries/records"
	require.Equal(t, float64(4), omniJSON(t, a.request("GET", path, otherToken, nil), 200)["totalItems"])
	require.Equal(t, float64(0), omniJSON(t, a.request("GET", path, "", nil), 200)["totalItems"])
	require.Equal(t, float64(0), omniJSON(t, a.request("GET", path, token, nil), 200)["totalItems"])
	omniJSON(t, a.request("POST", path, a.token, day(60)), 403)
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	require.Equal(t, "forbidden", a.toolError(t, token, "time_report", input))
	omniJSON(t, a.request("POST", "/api/omni/devices/"+deviceID+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("POST", "/api/omni/mcp", token, omniCall("time_report", input)), 401)
}

type omniBrokenUpload struct{}

func (omniBrokenUpload) Read([]byte) (int, error) { return 0, errors.New("interrupted upload") }

func TestOmniDesktopUpdates(t *testing.T) {
	a := newOmniTestAPI(t)
	token, deviceID := a.enroll(t)
	dir := t.TempDir()
	t.Setenv("OMNI_DESKTOP_UPDATES_DIR", dir)
	t.Setenv("OMNI_DESKTOP_PUBLISH_TOKEN", "")
	path := "/api/omni/desktop/updates/stable/Omni-1.0.exe"
	omniJSON(t, a.request("PUT", path, "publisher", "original"), 401)
	t.Setenv("OMNI_DESKTOP_PUBLISH_TOKEN", "publisher")
	for _, auth := range []string{"", a.token, token, "wrong"} {
		omniJSON(t, a.request("PUT", path, auth, "original"), 401)
	}
	require.Equal(t, 204, a.request("PUT", path, "publisher", "0123456789").Code)
	for _, auth := range []string{"", a.token, "publisher"} {
		omniJSON(t, a.request("GET", path, auth, nil), 401)
	}
	get := a.request("GET", path, token, nil)
	require.Equal(t, 200, get.Code)
	require.Equal(t, "0123456789", get.Body.String())
	require.Contains(t, get.Header().Get("Cache-Control"), "private")
	request := func(method, url, auth string, body io.Reader, headers map[string]string, size int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://mainframe.example"+url, body)
		req.Header.Set("Authorization", "Bearer "+auth)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if size >= 0 {
			req.ContentLength = size
		}
		rec := httptest.NewRecorder()
		a.mux.ServeHTTP(rec, req)
		return rec
	}
	partial := request("GET", path, token, nil, map[string]string{"Range": "bytes=2-5"}, -1)
	require.Equal(t, 206, partial.Code)
	require.Equal(t, "2345", partial.Body.String())
	require.Equal(t, "bytes 2-5/10", partial.Header().Get("Content-Range"))
	require.Equal(t, 416, request("GET", path, token, nil, map[string]string{"Range": "bytes=100-"}, -1).Code)
	require.Equal(t, 304, request("GET", path, token, nil, map[string]string{"If-Modified-Since": get.Header().Get("Last-Modified")}, -1).Code)
	require.Equal(t, 413, request("PUT", path, "publisher", strings.NewReader("bad"), nil, 601<<20).Code)
	require.Equal(t, 503, request("PUT", path, "publisher", omniBrokenUpload{}, nil, -1).Code)
	require.Equal(t, "0123456789", a.request("GET", path, token, nil).Body.String())
	files, err := os.ReadDir(filepath.Join(dir, "stable"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	// Upload is not subject to the JSON group's 512 KiB limit.
	large := strings.Repeat("x", 600<<10)
	require.Equal(t, 204, a.request("PUT", path, "publisher", large).Code)
	require.Equal(t, large, a.request("GET", path, token, nil).Body.String())
	for _, file := range []string{"latest.yml", "latest-mac.yml", "Omni-1.zip", "Omni-1.dmg", "Omni-1.exe.blockmap"} {
		p := "/api/omni/desktop/updates/beta/" + file
		require.Equal(t, 204, a.request("PUT", p, "publisher", "artifact").Code)
		r := a.request("GET", p, token, nil)
		require.Equal(t, 200, r.Code)
		if strings.HasSuffix(file, ".yml") {
			require.Equal(t, "private, no-cache", r.Header().Get("Cache-Control"))
		}
	}
	for _, suffix := range []string{"Stable/a.exe", strings.Repeat("a", 33) + "/a.exe", "stable/a.txt", "stable/custom.yml", "stable/a..exe", "stable/.hidden.exe", "stable/a%5C.exe", "stable/%2e%2e%2fsecret.exe", "stable/%2Fsecret.exe", "stable/a%00.exe"} {
		for _, method := range []string{"GET", "PUT"} {
			auth := token
			if method == "PUT" {
				auth = "publisher"
			}
			r := a.request(method, "/api/omni/desktop/updates/"+suffix, auth, "bad")
			require.Equal(t, 400, r.Code, suffix)
		}
	}
	// os.Root confines filesystem access even if local files/channels are symlinks.
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.exe"), []byte("secret"), 0600))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "escape")))
	require.Equal(t, 404, a.request("GET", "/api/omni/desktop/updates/escape/secret.exe", token, nil).Code)
	require.Equal(t, 503, a.request("PUT", "/api/omni/desktop/updates/escape/secret.exe", "publisher", "bad").Code)
	content, err := os.ReadFile(filepath.Join(outside, "secret.exe"))
	require.NoError(t, err)
	require.Equal(t, "secret", string(content))
	require.Equal(t, 404, a.request("GET", "/api/omni/desktop/updates/stable/missing.exe", token, nil).Code)
	omniJSON(t, a.request("POST", "/api/omni/devices/"+deviceID+"/revoke", a.token, nil), 200)
	omniJSON(t, a.request("GET", path, token, nil), 401)
}

// omniArtifactReader generates a constant artifact without allocating its size.
type omniArtifactReader struct{}

func (omniArtifactReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func TestOmniDesktopLargeUploads(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	dir := t.TempDir()
	t.Setenv("OMNI_DESKTOP_UPDATES_DIR", dir)
	t.Setenv("OMNI_DESKTOP_PUBLISH_TOKEN", "publisher")
	// The scratch image does not provision /tmp. Publishing must only need
	// writable space in OMNI_DESKTOP_UPDATES_DIR, not PocketBase's replay cache.
	t.Setenv("TMPDIR", filepath.Join(dir, "missing-tmp"))
	for _, size := range []int64{20 << 20, 40 << 20} {
		for _, knownLength := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d/known=%t", size>>20, knownLength), func(t *testing.T) {
				path := "/api/omni/desktop/updates/stable/large.exe"
				req := httptest.NewRequest("PUT", "https://mainframe.example"+path, io.LimitReader(omniArtifactReader{}, size))
				if knownLength {
					req.ContentLength = size
				}
				req.Header.Set("Authorization", "Bearer publisher")
				rec := httptest.NewRecorder()
				a.mux.ServeHTTP(rec, req)
				require.Equal(t, 204, rec.Code, rec.Body.String())
				info, err := os.Stat(filepath.Join(dir, "stable", "large.exe"))
				require.NoError(t, err)
				require.Equal(t, size, info.Size())
				req = httptest.NewRequest("GET", "https://mainframe.example"+path, nil)
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", size-1024, size-1))
				rec = httptest.NewRecorder()
				a.mux.ServeHTTP(rec, req)
				require.Equal(t, 206, rec.Code, rec.Body.String())
				require.Equal(t, fmt.Sprintf("bytes %d-%d/%d", size-1024, size-1, size), rec.Header().Get("Content-Range"))
				require.Equal(t, strings.Repeat("x", 1024), rec.Body.String())
			})
		}
	}
}

// Delay the first response write beyond the server's original deadline.
type omniSlowResponse struct {
	http.ResponseWriter
	delay bool
}

func (w *omniSlowResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *omniSlowResponse) Write(p []byte) (int, error) {
	if w.delay {
		w.delay = false
		time.Sleep(250 * time.Millisecond)
	}
	return w.ResponseWriter.Write(p)
}

type omniSlowArtifact struct{ delayed bool }

func (r *omniSlowArtifact) Read(p []byte) (int, error) {
	if !r.delayed {
		r.delayed = true
		time.Sleep(250 * time.Millisecond)
	}
	return omniArtifactReader{}.Read(p)
}

func TestOmniDesktopTransferDeadlines(t *testing.T) {
	a := newOmniTestAPI(t)
	token, _ := a.enroll(t)
	dir := t.TempDir()
	t.Setenv("OMNI_DESKTOP_UPDATES_DIR", dir)
	t.Setenv("OMNI_DESKTOP_PUBLISH_TOKEN", "publisher")
	t.Setenv("OMNI_TRUSTED_PROXY_CIDRS", "127.0.0.0/8,::1/128")
	// Short equivalents of PocketBase's five-minute deadlines. Set them at
	// handler entry so TLS handshakes and test app setup cannot consume them.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := http.NewResponseController(w)
		if err := c.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Error(err)
		}
		if err := c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Error(err)
		}
		a.mux.ServeHTTP(&omniSlowResponse{ResponseWriter: w, delay: r.Method == "GET"}, r)
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	path := "/api/omni/desktop/updates/stable/slow.zip"
	req, err := http.NewRequest("PUT", server.URL+path, io.LimitReader(&omniSlowArtifact{}, 20<<20))
	require.NoError(t, err)
	req.ContentLength = 20 << 20
	req.Header.Set("Authorization", "Bearer publisher")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Expect", "100-continue")
	res, err := client.Do(req)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 204, res.StatusCode)
	// A sparse 200 MiB artifact exercises ServeContent sizing/ranges without
	// allocating or downloading 200 MiB into the test process.
	f, err := os.OpenFile(filepath.Join(dir, "stable", "slow.zip"), os.O_WRONLY, 0600)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(200<<20))
	require.NoError(t, f.Close())
	req, err = http.NewRequest("GET", server.URL+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Range", "bytes=0-1023")
	res, err = client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	content, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, 206, res.StatusCode)
	require.Equal(t, "bytes 0-1023/209715200", res.Header.Get("Content-Range"))
	require.Equal(t, strings.Repeat("x", 1024), string(content))
}

func TestOmniDesktopUploadStreamingLimit(t *testing.T) {
	a := newOmniTestAPI(t)
	dir := t.TempDir()
	t.Setenv("OMNI_DESKTOP_UPDATES_DIR", dir)
	t.Setenv("OMNI_DESKTOP_PUBLISH_TOKEN", "publisher")
	t.Setenv("TMPDIR", filepath.Join(dir, "missing-tmp"))
	path := "/api/omni/desktop/updates/stable/limited.exe"
	require.Equal(t, 204, a.request("PUT", path, "publisher", "original").Code)
	req := httptest.NewRequest("PUT", "https://mainframe.example"+path, io.LimitReader(omniArtifactReader{}, (600<<20)+1))
	req.Header.Set("Authorization", "Bearer publisher")
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	body := omniJSON(t, rec, 413)
	require.Equal(t, "payload_too_large", body["error"].(map[string]any)["code"])
	content, err := os.ReadFile(filepath.Join(dir, "stable", "limited.exe"))
	require.NoError(t, err)
	require.Equal(t, "original", string(content))
	files, err := os.ReadDir(filepath.Join(dir, "stable"))
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func TestOmniDesktopUploadReadErrors(t *testing.T) {
	a := newOmniTestAPI(t)
	dir := t.TempDir()
	t.Setenv("OMNI_DESKTOP_UPDATES_DIR", dir)
	t.Setenv("OMNI_DESKTOP_PUBLISH_TOKEN", "publisher")
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"incomplete", io.ErrUnexpectedEOF, 400, "invalid_request"},
		{"timeout", os.ErrDeadlineExceeded, 408, "request_timeout"},
		{"storage", errors.New("private filesystem error"), 503, "upstream_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("PUT", "https://mainframe.example/api/omni/desktop/updates/stable/broken.exe", omniUploadErrorReader{tc.err})
			req.Header.Set("Authorization", "Bearer publisher")
			rec := httptest.NewRecorder()
			a.mux.ServeHTTP(rec, req)
			body := omniJSON(t, rec, tc.status)
			require.Equal(t, tc.code, body["error"].(map[string]any)["code"])
			require.NotContains(t, rec.Body.String(), tc.err.Error())
			files, err := os.ReadDir(filepath.Join(dir, "stable"))
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

type omniUploadErrorReader struct{ err error }

func (r omniUploadErrorReader) Read([]byte) (int, error) { return 0, r.err }
