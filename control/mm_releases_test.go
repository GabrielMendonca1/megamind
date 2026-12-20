package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublicMMDownloads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MM_RELEASES_DIR", dir)
	if err := os.Mkdir(filepath.Join(dir, "1.2.3"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]string{"latest": "1.2.3\n", "1.2.3/SHA256SUMS": "fixture", "1.2.3/other": "private"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	h := (&site{requestSlots: make(chan struct{}, 4)}).handler()
	for _, tc := range []struct {
		path, cache, body string
		status            int
	}{
		{"/install.sh", "no-cache", "#!/bin/sh", 200}, {"/install.ps1", "no-cache", "PowerShell", 200}, {"/mm/latest", "no-cache", "1.2.3\n", 200}, {"/mm/1.2.3/SHA256SUMS", "public, max-age=31536000, immutable", "fixture", 200}, {"/mm/1.2.3/other", "", "", 404}, {"/mm/%2e%2e/SHA256SUMS", "", "", 404}, {"/mm/1.2.3%2f../SHA256SUMS", "", "", 404},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != tc.status || (tc.cache != "" && w.Header().Get("Cache-Control") != tc.cache) || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s: %d cache=%q body prefix=%q", tc.path, w.Code, w.Header().Get("Cache-Control"), w.Body.String()[:min(w.Body.Len(), 80)])
		}
	}
}

func TestMMReleaseRoutesDoNotRedirect(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MM_RELEASES_DIR", dir)
	if err := os.Mkdir(filepath.Join(dir, "1.2.3"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"latest": "1.2.3\n", "1.2.3/SHA256SUMS": "fixture"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	h := (&site{requestSlots: make(chan struct{}, 4)}).handler()
	for _, path := range []string{"/install.sh", "/install.ps1", "/mm/latest", "/mm/1.2.3/SHA256SUMS", "/mm//latest", "/mm/1.2.3/../latest", "/mm/1.2.3//SHA256SUMS", "//install.sh", "/mm/../install.ps1"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("If-Modified-Since", "Wed, 01 Jan 2200 00:00:00 GMT")
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code >= 300 && w.Code < 400 {
			t.Errorf("%s returned %d (Location %q)", path, w.Code, w.Header().Get("Location"))
		}
	}
}

// MM_MIN_VERSION reaches every mm through any answer of the site.
func TestMinMMHeader(t *testing.T) {
	h := (&site{requestSlots: make(chan struct{}, 4)}).handler()
	for env, want := range map[string]string{"": "", "0.4.0": "0.4.0", "not a version": ""} {
		t.Setenv("MM_MIN_VERSION", env)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/install.sh", nil))
		if got := w.Header().Get("Megamind-Min-Mm"); got != want {
			t.Errorf("MM_MIN_VERSION=%q: header %q, want %q", env, got, want)
		}
	}
}
