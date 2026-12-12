package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func appReleasesFixture(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("APP_RELEASES_DIR", dir)
	if err := os.MkdirAll(filepath.Join(dir, "app", "1.2.3", "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	latest := `{"version":"1.2.3","targets":{"macos-aarch64":{"url":"https://example/app-releases/app/1.2.3/megamind-app-macos-aarch64.tar.gz","sha256":"00"}}}`
	for name, b := range map[string]string{
		"app/latest.json":                             latest,
		"app/install.sh":                              "#!/bin/sh",
		"app/1.2.3/manifest.json":                     latest,
		"app/1.2.3/changelog.md":                      "# 1.2.3",
		"app/1.2.3/megamind-app-macos-aarch64.tar.gz": "tarball",
		"app/1.2.3/.hidden":                           "private",
		"app/1.2.3/sub/x":                             "nested",
		"secret":                                      "outside app/",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPublicAppReleases(t *testing.T) {
	appReleasesFixture(t)
	h := (&site{requestSlots: make(chan struct{}, 4)}).handler()
	immutable := "public, max-age=31536000, immutable"
	for _, tc := range []struct {
		path, cache, ctype, body string
		status                   int
	}{
		{"/app-releases/app/latest.json", "no-cache", "application/json", `"version":"1.2.3"`, 200},
		{"/app-releases/app/install.sh", "no-cache", "text/x-shellscript; charset=utf-8", "#!/bin/sh", 200},
		{"/app-releases/app/install.ps1", "", "", "", 404},
		{"/app-releases/app/1.2.3/manifest.json", immutable, "application/json", `"targets"`, 200},
		{"/app-releases/app/1.2.3/changelog.md", immutable, "text/markdown; charset=utf-8", "# 1.2.3", 200},
		{"/app-releases/app/1.2.3/megamind-app-macos-aarch64.tar.gz?src=install", immutable, "application/gzip", "tarball", 200},
		{"/app-releases/app/1.2.3/missing.tar.gz", "", "", "", 404},
		{"/app-releases/app/1.2.3/.hidden", "", "", "", 404},
		{"/app-releases/app/1.2.3/sub", "", "", "", 404},
		{"/app-releases/app/1.2.3/sub/x", "", "", "", 404},
		{"/app-releases/app/latest/manifest.json", "", "", "", 404},
		{"/app-releases/app/%2e%2e/secret", "", "", "", 404},
		{"/app-releases/app/1.2.3%2f..%2f..%2fsecret", "", "", "", 404},
		{"/app-releases/app/1.2.3/..%2f..%2fsecret", "", "", "", 404},
		{"/app-releases/app/1.2.3/../../secret", "", "", "", 404},
		{"/app-releases/secret", "", "", "", 404},
		{"/app-releases/app/", "", "", "", 404},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != tc.status || (tc.cache != "" && w.Header().Get("Cache-Control") != tc.cache) ||
			(tc.ctype != "" && w.Header().Get("Content-Type") != tc.ctype) || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s: %d cache=%q type=%q body prefix=%q", tc.path, w.Code, w.Header().Get("Cache-Control"), w.Header().Get("Content-Type"), w.Body.String()[:min(w.Body.Len(), 80)])
		}
	}
}

func TestAppReleasesLatestMustBeValid(t *testing.T) {
	appReleasesFixture(t)
	h := (&site{requestSlots: make(chan struct{}, 4)}).handler()
	for _, body := range []string{"", "{", `{"version":"../x"}`, `{"targets":{}}`} {
		if err := os.WriteFile(filepath.Join(os.Getenv("APP_RELEASES_DIR"), "app", "latest.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/app-releases/app/latest.json", nil))
		if w.Code != 404 {
			t.Errorf("latest.json %q: %d", body, w.Code)
		}
	}
}

func TestAppReleasesCoreRedirect(t *testing.T) {
	appReleasesFixture(t)
	h := (&site{requestSlots: make(chan struct{}, 4)}).handler()
	for path, want := range map[string]string{
		"/app-releases/core/latest.json":                    "https://releases.herdr.dev/core/latest.json",
		"/app-releases/core/0.1.20/herdr-core-linux.tar.gz": "https://releases.herdr.dev/core/0.1.20/herdr-core-linux.tar.gz",
		"/app-releases/core/install.sh?src=app":             "https://releases.herdr.dev/core/install.sh?src=app",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 302 || w.Header().Get("Location") != want {
			t.Errorf("%s: %d Location=%q", path, w.Code, w.Header().Get("Location"))
		}
	}
	for _, path := range []string{"/app-releases/core/", "/app-releases/core/..%2fapp/latest.json", "/app-releases/core/a/../b", "/app-releases/core//x", "/app-releases/core/.env", "/app-releases/core/%2e%2e/x"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 404 {
			t.Errorf("%s: %d Location=%q", path, w.Code, w.Header().Get("Location"))
		}
	}
}

func TestAppReleaseRoutesDoNotRedirect(t *testing.T) {
	appReleasesFixture(t)
	h := (&site{requestSlots: make(chan struct{}, 4)}).handler()
	for _, path := range []string{"/app-releases/app/latest.json", "/app-releases/app/1.2.3/changelog.md", "/app-releases//app/latest.json", "/app-releases/app/1.2.3/../latest.json", "/app-releases/app/1.2.3//changelog.md", "/app-releases/./app/latest.json", "/x/../app-releases/app/latest.json"} {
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
