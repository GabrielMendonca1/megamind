package account

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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
	for name, body := range map[string]string{"latest": "1.2.3\n", "1.2.3/SHA256SUMS": "fixture", "1.2.3/mm-darwin-arm64": "binary", "1.2.3/mm-linux-arm64": "for linux", "1.2.3/other": "private"} {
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
		{"/mm/1.2.3/mm-linux-arm64", "public, max-age=31536000, immutable", "for linux", 200},
		{"/mm/1.2.3/mm-darwin-amd64", "", "", 404}, {"/mm/1.2.3/other", "", "", 404}, {"/mm/1.2.3/SHA256SUMS.sig", "", "", 404},
		{"/mm/%2e%2e/SHA256SUMS", "", "", 404}, {"/mm/1.2.3%2f../SHA256SUMS", "", "", 404},
	} {
		w := f.request(nil, "GET", tc.path, "", "", "")
		if w.Code != tc.status || (tc.cache != "" && w.Header().Get("Cache-Control") != tc.cache) || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s: %d cache=%q body prefix=%q", tc.path, w.Code, w.Header().Get("Cache-Control"), w.Body.String()[:min(w.Body.Len(), 80)])
		}
	}
}

// An installer from this server always signs mm in here. With releases here it
// names this server only; without them it downloads from the project's releases.
func TestInstallersPointAtThisServer(t *testing.T) {
	f := releaseFixture(t)
	address := regexp.MustCompile(`https://[^'"\s]+`)
	for _, name := range []string{"install.sh", "install.ps1"} {
		official, err := mmInstallers.ReadFile("mm-install/" + name)
		if err != nil {
			t.Fatal(err)
		}
		origin := installerReleases.FindString(string(official))
		if !strings.HasPrefix(origin, "'https://") || strings.Count(string(official), installerServer) != 1 {
			t.Fatalf("%s: releases %q, or the server line, is not where this server writes", name, origin)
		}
		own := f.request(nil, "GET", "/"+name, "", "", "").Body.String()
		if !strings.Contains(own, "'"+issuer+"' # MM_SERVER") || !strings.Contains(own, "'"+issuer+"/mm' # MM_RELEASES") {
			t.Errorf("%s does not name this server", name)
		}
		for _, found := range address.FindAllString(own, -1) {
			if !strings.HasPrefix(found, issuer) {
				t.Errorf("%s still names %s", name, found)
			}
		}
		releases := f.s.MMReleases
		f.s.MMReleases = t.TempDir()
		want := strings.Replace(string(official), installerServer, "'"+issuer+"' # MM_SERVER", 1)
		if got := f.request(nil, "GET", "/"+name, "", "", "").Body.String(); got != want {
			t.Errorf("%s without releases here: more than the server address changed", name)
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
		w := f.do(r)
		if w.Code >= 300 && w.Code < 400 {
			t.Errorf("%s returned %d (Location %q)", path, w.Code, w.Header().Get("Location"))
		}
	}
}
