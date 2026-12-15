package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeSetupPublication(t *testing.T) {
	for _, tc := range []struct{ platform, ext, suffix, variable string }{
		{"macos-arm64", "sh", ".dmg", "CONTROL_SETUP_MAC_PIN"},
		{"windows-x64", "ps1", ".exe", "CONTROL_SETUP_WINDOWS_PIN"},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("APP_RELEASES_DIR", root)
			t.Setenv("CONTROL_SETUP_WINDOWS_PIN", "")
			t.Setenv("CONTROL_SETUP_MAC_PIN", "")
			write := func(name, content string) {
				t.Helper()
				p := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("app/latest.json", `{"version":"1.2.3","targets":{"windows-x86_64":{"sha256":"`+hash("fake")+`"},"macos-aarch64":{"sha256":"`+hash("fake")+`"}}}`)
			for _, a := range []string{"macos-aarch64", "windows-x86_64"} {
				write("app/1.2.3/herdr-app-"+a+".tar.gz", "fake")
			}
			script := "app/1.2.3/install." + tc.ext
			write(script, "fake-bootstrap")
			f := newFixture(t, nil)
			get := func(path string) *httptest.ResponseRecorder { return f.request(nil, "GET", path, "", "", "") }
			doc := setupManifest{Schema: "megamind.installer.v1", Channel: "prod", Platform: tc.platform, Version: "1.3.0", Site: issuer, Assistants: map[string]setupFile{}}
			if tc.ext == "sh" {
				doc.Signing.Kind = "developer-id"
				doc.Signing.TeamID = "ZZ11112222"
			} else {
				doc.Signing.Kind = "authenticode"
				doc.Signing.Thumbprint = strings.Repeat("AB", 20)
			}
			for _, mode := range []string{"completo", "terminal", "agente"} {
				w := get("/baixar/" + mode + "/megamind." + tc.ext)
				status(t, w, 200)
				doc.Assistants[mode] = setupFile{File: mode + "." + tc.ext, SHA256: hash(w.Body.String())}
			}
			payload := "test-install-package"
			digest := hash(payload)
			name := "Megamind-Instalador-1.3.0-" + tc.platform + tc.suffix
			doc.Package = setupFile{File: name, Size: int64(len(payload)), SHA256: digest}
			dir := "setup/" + digest + "/"
			write(dir+name, payload)
			path := "/baixar/instalador/" + digest + "/" + name
			publish := func(d setupManifest) {
				t.Helper()
				b, err := json.Marshal(d)
				if err != nil {
					t.Fatal(err)
				}
				write(dir+"manifest.json", string(b))
				t.Setenv(tc.variable, digest+":"+hash(string(b)))
				f.handler = f.s.handler()
			}
			unavailable := func() {
				t.Helper()
				w := get("/baixar")
				status(t, w, 200)
				if strings.Contains(w.Body.String(), "/baixar/instalador/") {
					t.Fatal("ineligible package advertised")
				}
				status(t, get(path), 404)
			}
			unavailable()
			for _, change := range []func(*setupManifest){
				func(d *setupManifest) { d.Channel = "dev" }, func(d *setupManifest) { d.Site = "https://another.test" }, func(d *setupManifest) { d.Signing.Kind = "none" }, func(d *setupManifest) { d.Version = "1.3.0-dev" }, func(d *setupManifest) { d.Package.File = "other" }, func(d *setupManifest) { d.Package.Size++ }, func(d *setupManifest) { d.Package.SHA256 = hash("other") }, func(d *setupManifest) { d.Assistants = nil },
			} {
				bad := doc
				change(&bad)
				publish(bad)
				unavailable()
			}
			write(dir+name, strings.Repeat("a", len(payload)))
			publish(doc)
			unavailable()
			write(dir+name, payload)
			publish(doc)
			write(dir+"manifest.json", "{}")
			f.handler = f.s.handler()
			unavailable()
			publish(doc)
			pageContains(t, get("/baixar"), path)
			full := get(path)
			status(t, full, 200)
			if full.Body.String() != payload || !strings.HasPrefix(full.Header().Get("Content-Disposition"), "attachment;") {
				t.Fatal("invalid package response")
			}
			h := f.request(nil, "HEAD", path, "", "", "")
			status(t, h, 200)
			if h.Body.Len() != 0 {
				t.Fatal("HEAD wrote a body")
			}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Range", "bytes=0-3")
			part := httptest.NewRecorder()
			f.handler.ServeHTTP(part, req)
			status(t, part, 206)
			if part.Body.String() != payload[:4] {
				t.Fatal("bad partial payload")
			}
			write("app/1.2.3/herdr-app-"+map[string]string{"sh": "macos-aarch64", "ps1": "windows-x86_64"}[tc.ext]+".tar.gz", "next release")
			unavailable()
			write("app/1.2.3/herdr-app-"+map[string]string{"sh": "macos-aarch64", "ps1": "windows-x86_64"}[tc.ext]+".tar.gz", "fake")
			pageContains(t, get("/baixar"), path)
			if err := os.Rename(filepath.Join(root, dir, name), filepath.Join(root, dir, "old")); err != nil {
				t.Fatal(err)
			}
			write(dir+name, strings.Repeat("b", len(payload)))
			unavailable()
		})
	}
}
func TestMobileDownloadPage(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/baixar", nil)
	r.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh) Mobile Safari")
	serveDownloadPage(w, r, downloadView{})
	pageContains(t, w, "Está no celular?", "/app", "mesmo e-mail")
	if w.Header().Get("Vary") != "User-Agent" {
		t.Error("device instructions could leak across caches")
	}
}
