package account

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func releaseFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "1.2.3"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"latest": "1.2.3\n", "1.2.3/SHA256SUMS": "fixture", "1.2.3/mm-darwin-arm64": "binary", "1.2.3/other": "private"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(dir, "1.2.3", "SHA256SUMS.sig")); err != nil {
		t.Fatal(err)
	}
	f.s.MMReleases = dir
	return f
}

// Signed out, on the server's own address: a team installs mm from its server.
func TestPublicMMDownloads(t *testing.T) {
	f := releaseFixture(t)
	for _, tc := range []struct {
		path, cache, body string
		status            int
	}{
		{"/install.sh", "no-cache", "#!/bin/sh", 200}, {"/install.ps1", "no-cache", "PowerShell", 200},
		{"/mm/latest", "no-cache", "1.2.3\n", 200},
		{"/mm/1.2.3/SHA256SUMS", "public, max-age=31536000, immutable", "fixture", 200},
		{"/mm/1.2.3/mm-darwin-arm64", "public, max-age=31536000, immutable", "binary", 200},
		{"/mm/1.2.3/mm-darwin-amd64", "", "", 404}, {"/mm/1.2.3/other", "", "", 404}, {"/mm/1.2.3/SHA256SUMS.sig", "", "", 404},
		{"/mm/%2e%2e/SHA256SUMS", "", "", 404}, {"/mm/1.2.3%2f../SHA256SUMS", "", "", 404},
	} {
		w := f.request(nil, "GET", tc.path, "", "", "")
		if w.Code != tc.status || (tc.cache != "" && w.Header().Get("Cache-Control") != tc.cache) || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s: %d cache=%q body prefix=%q", tc.path, w.Code, w.Header().Get("Cache-Control"), w.Body.String()[:min(w.Body.Len(), 80)])
		}
	}
}

// With releases here the installers name this server only. Without them they
// are the official ones, byte for byte.
func TestInstallersPointAtThisServer(t *testing.T) {
	f := releaseFixture(t)
	for _, name := range []string{"install.sh", "install.ps1"} {
		official, err := mmInstallers.ReadFile("mm-install/" + name)
		if err != nil || !strings.Contains(string(official), officialSite) {
			t.Fatal("the installer does not name the official site any more: ", name, err)
		}
		own := f.request(nil, "GET", "/"+name, "", "", "").Body.String()
		if strings.Contains(own, "ogtecnologia.com.br\n") || strings.Contains(own, officialSite) || !strings.Contains(own, issuer) {
			t.Errorf("%s still needs the official site", name)
		}
		releases := f.s.MMReleases
		f.s.MMReleases = t.TempDir()
		if got := f.request(nil, "GET", "/"+name, "", "", "").Body.String(); got != string(official) {
			t.Errorf("%s changed without releases here", name)
		}
		status(t, f.request(nil, "GET", "/mm/latest", "", "", ""), 404)
		f.s.MMReleases = releases
	}
}

func TestMMReleaseRoutesDoNotRedirect(t *testing.T) {
	f := releaseFixture(t)
	for _, path := range []string{"/install.sh", "/install.ps1", "/mm/latest", "/mm/1.2.3/SHA256SUMS", "/mm//latest", "/mm/1.2.3/../latest", "/mm/1.2.3//SHA256SUMS", "//install.sh", "/mm/../install.ps1"} {
		r := httptest.NewRequest("GET", issuer+"/", nil)
		r.URL.Path = path
		r.Header.Set("If-Modified-Since", "Wed, 01 Jan 2200 00:00:00 GMT")
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code >= 300 && w.Code < 400 {
			t.Errorf("%s returned %d (Location %q)", path, w.Code, w.Header().Get("Location"))
		}
	}
}
