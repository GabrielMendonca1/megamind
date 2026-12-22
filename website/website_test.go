package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	process "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const address = "https://control.test"

// folder is a release folder of a test.
type folder struct {
	t   *testing.T
	dir string
}

func newFolder(t *testing.T) folder { return folder{t, t.TempDir()} }

func (f folder) put(name, body string) {
	f.t.Helper()
	writeFile(f.t, filepath.Join(f.dir, name), []byte(body), 0o600)
}

// desktop puts a Desktop release that matches its manifest.
func (f folder) desktop(version, windows, mac string) {
	f.t.Helper()
	f.put("app/latest.json", `{"version":"`+version+`","targets":{"windows-x86_64":{"sha256":"`+hash(windows)+`"},"macos-aarch64":{"url":"https://elsewhere.example/x","sha256":"`+hash(mac)+`"}}}`)
	f.put("app/"+version+"/herdr-app-windows-x86_64.tar.gz", windows)
	f.put("app/"+version+"/herdr-app-macos-aarch64.tar.gz", mac)
}

func publish(t *testing.T, s site) site {
	t.Helper()
	if s.origin == "" {
		s.origin = address
	}
	if s.out == "" {
		s.out = filepath.Join(t.TempDir(), "dist")
	}
	if err := s.publish(); err != nil {
		t.Fatal(err)
	}
	return s
}

// file is a published file; "" when it was left out.
func (s site) file(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.out, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func contains(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("missing %q in %.400s", w, body)
		}
	}
}

func lacks(t *testing.T, body string, unwanted ...string) {
	t.Helper()
	for _, w := range unwanted {
		if strings.Contains(body, w) {
			t.Errorf("unexpected %q", w)
		}
	}
}

func TestPages(t *testing.T) {
	s := publish(t, site{})
	for name, path := range map[string]string{"home.html": "/", "baixar.html": "/baixar", "docs.html": "/docs"} {
		contains(t, s.file(t, name), `href="#main"`, `id="main"`, `rel="canonical" href="`+address+path+`"`, `content="`+address+`/site/spectrum.png"`, `href="/site/site.css`)
	}
	contains(t, s.file(t, "home.html"), `popovertarget="about"`, `id="about" popover`, `href="/baixar">Baixar o Megamind`, `href="/app">Entrar na equipe`, `href="/docs"`)
	contains(t, s.file(t, "404.html"), "Página não encontrada", `href="/"`)
	contains(t, s.file(t, "docs.html"), "mm login --site "+address)
	contains(t, s.file(t, "baixar-mobile.html"), "Está no celular?", "/app", "mesmo e-mail")
	for _, name := range []string{"baixar.html", "baixar-mac.html", "baixar-windows.html"} {
		lacks(t, s.file(t, name), "Está no celular?")
	}
	contains(t, s.file(t, "robots.txt"), "Sitemap: "+address+"/sitemap.xml")
	contains(t, s.file(t, "sitemap.xml"), "<loc>"+address+"/docs</loc>")
	for _, name := range []string{"site.css", "grain.png", "spectrum.png", "persistence.svg", "fila.svg", "fila-branca.svg", "sundial.svg", "choir.svg", "ascent.svg"} {
		if s.file(t, "site/"+name) == "" {
			t.Errorf("missing asset %s", name)
		}
	}
}

func TestOriginIsChecked(t *testing.T) {
	for _, bad := range []string{"", "http://control.test", "https://control.test/", "https://control.test';echo X;#", "https://control.test/path"} {
		out := filepath.Join(t.TempDir(), "dist")
		writeFile(t, filepath.Join(out, "kept"), []byte("current"), 0o600)
		if err := (site{origin: bad, out: out}).publish(); err == nil {
			t.Errorf("published for %q", bad)
		}
		if _, err := os.Stat(filepath.Join(out, "kept")); err != nil {
			t.Error("a failed run changed the current folder")
		}
	}
}

func TestMMReleases(t *testing.T) {
	mm := newFolder(t)
	mm.put("latest", "1.2.3\n")
	mm.put("1.2.3/SHA256SUMS", "fixture")
	mm.put("1.2.3/other", "private")
	mm.put("draft/SHA256SUMS", "private")
	mm.put("secret", "outside a version")
	s := publish(t, site{mm: mm.dir})
	contains(t, s.file(t, "install.sh"), "#!/bin/sh")
	contains(t, s.file(t, "install.ps1"), "PowerShell")
	if s.file(t, "mm/latest") != "1.2.3\n" || s.file(t, "mm/1.2.3/SHA256SUMS") != "fixture" {
		t.Error("release not published")
	}
	for _, name := range []string{"mm/1.2.3/other", "mm/draft/SHA256SUMS", "mm/secret"} {
		if s.file(t, name) != "" {
			t.Errorf("published %s", name)
		}
	}
	for _, bad := range []string{"", "../x", "latest", strings.Repeat("1", 200)} {
		mm.put("latest", bad)
		if got := publish(t, site{mm: mm.dir}).file(t, "mm/latest"); got != "" {
			t.Errorf("latest %q published as %q", bad, got)
		}
	}
}

func TestAppReleases(t *testing.T) {
	app := newFolder(t)
	app.desktop("1.2.3", "windows", "mac")
	app.put("app/install.sh", "#!/bin/sh")
	app.put("app/1.2.2/changelog.md", "# 1.2.2")
	app.put("app/1.2.3/.hidden", "private")
	app.put("app/1.2.3/sub/x", "nested")
	app.put("app/latest/manifest.json", "not a version")
	app.put("secret", "outside app/")
	if err := os.Symlink(filepath.Join(app.dir, "secret"), filepath.Join(app.dir, "app/1.2.3/link")); err != nil {
		t.Fatal(err)
	}
	s := publish(t, site{app: app.dir})
	for name, want := range map[string]string{"latest.json": `"version":"1.2.3"`, "install.sh": "#!/bin/sh", "1.2.2/changelog.md": "# 1.2.2", "1.2.3/herdr-app-macos-aarch64.tar.gz": "mac"} {
		contains(t, s.file(t, "app-releases/app/"+name), want)
	}
	for _, name := range []string{"app/install.ps1", "app/1.2.3/.hidden", "app/1.2.3/sub/x", "app/1.2.3/link", "app/latest/manifest.json", "secret"} {
		if s.file(t, "app-releases/"+name) != "" {
			t.Errorf("published %s", name)
		}
	}
	for _, body := range []string{"", "{", `{"version":"../x"}`, `{"targets":{}}`, `{"version":"1.2.3"}` + strings.Repeat(" ", 64<<10)} {
		app.put("app/latest.json", body)
		if publish(t, site{app: app.dir}).file(t, "app-releases/app/latest.json") != "" {
			t.Errorf("published latest.json %.40q", body)
		}
	}
}

func TestDownloadPage(t *testing.T) {
	app := newFolder(t)
	page := func() string { t.Helper(); return publish(t, site{app: app.dir}).file(t, "baixar.html") }
	s := page()
	contains(t, s, "/baixar/terminal/")
	lacks(t, s, "/app-releases/", "/baixar/completo/")

	app.put("app/latest.json", `{"version":"1.2.3","targets":{"windows-x86_64":{"sha256":"`+hash("binary")+`"}}}`)
	app.put("app/1.2.3/herdr-app-windows-x86_64.tar.gz", "binary")
	app.put("app/1.2.3/install.ps1", "script")
	s = page()
	contains(t, s, "/app-releases/app/1.2.3/install.ps1", "/baixar/completo/megamind.ps1")
	lacks(t, s, "Megamind.dmg", "/baixar/completo/megamind.sh")

	if err := os.Remove(filepath.Join(app.dir, "app/1.2.3/install.ps1")); err != nil {
		t.Fatal(err)
	}
	s = page()
	contains(t, s, "/baixar/completo/megamind.ps1") // does not depend on the separate script
	lacks(t, s, "/1.2.3/install.ps1")

	app.put("app/1.2.3/herdr-app-windows-x86_64.tar.gz", "broken")
	s = page()
	contains(t, s, "/baixar/terminal/")
	lacks(t, s, "/baixar/completo/")
}

func TestSetupScripts(t *testing.T) {
	app := newFolder(t)
	s := publish(t, site{app: app.dir})
	if s.file(t, "baixar/completo/megamind.ps1") != "" {
		t.Fatal("full setup without a Desktop")
	}
	app.desktop("1.2.3", "windows", "mac")
	app.put("app/1.2.3/install.sh", "script")
	app.put("app/1.2.3/install.ps1", "script")
	s = publish(t, site{app: app.dir})
	contains(t, s.file(t, "baixar.html"), "Instalar tudo no Windows", "Instalar tudo no Mac", "megamind-desktop.ps1", "/baixar/agente/", "mm.ps1")
	for ext, pkg := range map[string]string{"ps1": "windows", "sh": "mac"} {
		for _, mode := range modes {
			body := s.file(t, "baixar/"+mode+"/megamind."+ext)
			contains(t, body, address, mode, bootstrapHash[ext], agentRelease)
			lacks(t, body, "@SITE@", "@MM_SHA@", "elsewhere.example")
			if strings.Contains(body, hash(pkg)) != (mode == "completo") || strings.Contains(body, "1.2.3/herdr-app-") != (mode == "completo") {
				t.Error("wrong desktop mode", mode, ext)
			}
		}
	}
}

func TestNativeInstallers(t *testing.T) {
	for _, tc := range []struct{ platform, ext, suffix string }{{"macos-arm64", "sh", ".dmg"}, {"windows-x64", "ps1", ".exe"}} {
		t.Run(tc.platform, func(t *testing.T) {
			app := newFolder(t)
			app.desktop("1.2.3", "fake", "fake")
			first := publish(t, site{app: app.dir})
			doc := setupManifest{Schema: "megamind.installer.v1", Channel: "prod", Platform: tc.platform, Version: "1.3.0", Site: address, Assistants: map[string]setupFile{}}
			if tc.ext == "sh" {
				doc.Signing.Kind, doc.Signing.TeamID = "developer-id", "ZZ11112222"
			} else {
				doc.Signing.Kind, doc.Signing.Thumbprint = "authenticode", strings.Repeat("AB", 20)
			}
			for _, mode := range modes {
				doc.Assistants[mode] = setupFile{File: mode + "." + tc.ext, SHA256: hash(first.file(t, "baixar/"+mode+"/megamind."+tc.ext))}
			}
			payload := "test-install-package"
			digest := hash(payload)
			name := "Megamind-Instalador-1.3.0-" + tc.platform + tc.suffix
			doc.Package = setupFile{File: name, Size: int64(len(payload)), SHA256: digest}
			dir, link := "setup/"+digest+"/", "baixar/instalador/"+digest+"/"+name
			pin := ""
			put := func(d setupManifest) {
				t.Helper()
				b, err := json.Marshal(d)
				if err != nil {
					t.Fatal(err)
				}
				app.put(dir+"manifest.json", string(b))
				pin = digest + ":" + hash(string(b))
			}
			offered := func(want bool) {
				t.Helper()
				s := site{app: app.dir, macPin: pin}
				if tc.ext == "ps1" {
					s.macPin, s.windowsPin = "", pin
				}
				s = publish(t, s)
				for _, page := range []string{"baixar.html", "baixar-mac.html", "baixar-windows.html", "baixar-mobile.html"} {
					if strings.Contains(s.file(t, page), "/baixar/instalador/") != want {
						t.Fatalf("%s offers the installer: %v", page, !want)
					}
				}
				if (s.file(t, link) == payload) != want || (s.file(t, link) != "") != want {
					t.Fatalf("installer published: %v", !want)
				}
			}
			app.put(dir+name, payload)
			offered(false) // no pin
			for _, change := range []func(*setupManifest){
				func(d *setupManifest) { d.Channel = "dev" }, func(d *setupManifest) { d.Site = "https://another.test" }, func(d *setupManifest) { d.Signing.Kind = "none" }, func(d *setupManifest) { d.Version = "1.3.0-dev" }, func(d *setupManifest) { d.Package.File = "other" }, func(d *setupManifest) { d.Package.Size++ }, func(d *setupManifest) { d.Package.SHA256 = hash("other") }, func(d *setupManifest) { d.Assistants = nil },
			} {
				bad := doc
				change(&bad)
				put(bad)
				offered(false)
			}
			put(doc)
			offered(true)
			good := pin
			for _, bad := range []string{digest, digest + ":", "x:" + digest, "../" + good, strings.ToUpper(good)} {
				pin = bad
				offered(false)
			}
			pin = good
			app.put(dir+name, strings.Repeat("a", len(payload)))
			offered(false)
			app.put(dir+name, payload)
			app.put(dir+"manifest.json", "{}")
			offered(false)
			put(doc)
			// The Desktop changed: the package carries an older assistant.
			app.desktop("1.2.4", "next release", "next release")
			offered(false)
		})
	}
}

// The installer project accepts what this program really publishes, not a
// hand-made version of the templates.
func TestNativeInstallerConsumesPublicAssistants(t *testing.T) {
	if os.Getenv("MM_TEST_NATIVE_CONTRACT") != "1" {
		t.Skip("set MM_TEST_NATIVE_CONTRACT=1 from a checkout with installer/")
	}
	app := newFolder(t)
	app.desktop("1.2.3", "desktop-fixture", "desktop-fixture")
	s := publish(t, site{app: app.dir})
	for _, platform := range []string{"macos-arm64", "windows-x64"} {
		cmd := process.Command("go", "run", "./pack", "stage", "--channel", "dev", "--platform", platform, "--version", "1.2.3", "--site", address, "--from", filepath.Join(s.out, "baixar"), "--out", filepath.Join(t.TempDir(), "stage"))
		cmd.Dir = "../installer"
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s packaging rejected public setup: %v: %s", platform, err, out)
		}
	}
}

// The addresses, headers and redirects released clients depend on, answered by
// the real Caddy.
func TestCaddyfile(t *testing.T) {
	caddy, err := process.LookPath("caddy")
	if err != nil {
		if os.Getenv("MM_TEST_CADDY") == "1" {
			t.Fatal(err)
		}
		t.Skip("caddy is not installed")
	}
	mm, app := newFolder(t), newFolder(t)
	mm.put("latest", "1.2.3\n")
	mm.put("1.2.3/SHA256SUMS", "fixture")
	app.desktop("1.2.3", "windows", "tarball")
	app.put("app/install.sh", "#!/bin/sh")
	app.put("app/1.2.3/changelog.md", "# 1.2.3")
	app.put("app/1.2.3/manifest.json", `{"targets":{}}`)
	s := publish(t, site{mm: mm.dir, app: app.dir})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			w.WriteHeader(404)
		}
		fmt.Fprint(w, "server "+r.Method+" "+r.URL.Path)
	}))
	defer server.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := l.Addr().String()
	l.Close()
	text, err := os.ReadFile("Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "Caddyfile")
	writeFile(t, config, []byte("{\n\tadmin off\n\tauto_https off\n\tpersist_config off\n}\n"+string(text)), 0o600)
	cmd := process.Command(caddy, "run", "--adapter", "caddyfile", "--config", config)
	cmd.Env = append(os.Environ(), "MEGAMIND_DOMAIN=http://"+listen, "WEBSITE_DIR="+s.out, "MEGAMIND_SERVER="+strings.TrimPrefix(server.URL, "http://"), "XDG_DATA_HOME="+t.TempDir())
	var logs strings.Builder
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}}
	ask := func(method, path string, headers ...string) (*http.Response, string) {
		t.Helper()
		r, err := http.NewRequest(method, "http://"+listen+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, query, _ := strings.Cut(path, "?")
		r.URL.Opaque, r.URL.RawQuery = "//"+listen+raw, query // as it is, uncleaned
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w, err := client.Do(r)
		if err != nil {
			t.Fatal(err, logs.String())
		}
		defer w.Body.Close()
		b, err := io.ReadAll(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		return w, string(b)
	}
	for range 100 {
		if c, err := net.Dial("tcp", listen); err == nil {
			c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	immutable, plain := "public, max-age=31536000, immutable", "text/plain; charset=utf-8"
	for _, tc := range []struct {
		path, cache, ctype, body string
		status                   int
	}{
		{"/install.sh", "no-cache", plain, "#!/bin/sh", 200},
		{"/install.ps1", "no-cache", plain, "PowerShell", 200},
		{"/mm/latest", "no-cache", plain, "1.2.3\n", 200},
		{"/mm/1.2.3/SHA256SUMS", immutable, plain, "fixture", 200},
		{"/mm/1.2.3/other", "", "", "", 404},
		{"/mm/%2e%2e/SHA256SUMS", "", "", "", 404},
		{"/app-releases/app/latest.json", "no-cache", "application/json", `"version":"1.2.3"`, 200},
		{"/app-releases/app/install.sh", "no-cache", "text/x-shellscript; charset=utf-8", "#!/bin/sh", 200},
		{"/app-releases/app/install.ps1", "", "", "", 404},
		{"/app-releases/app/1.2.3/manifest.json", immutable, "application/json", `"targets"`, 200},
		{"/app-releases/app/1.2.3/changelog.md", immutable, "text/markdown; charset=utf-8", "# 1.2.3", 200},
		{"/app-releases/app/1.2.3/herdr-app-macos-aarch64.tar.gz?src=install", immutable, "application/gzip", "tarball", 200},
		{"/app-releases/app/", "", "", "", 404},
		{"/app-releases/app/%2e%2e/secret", "", "", "", 404},
		{"/baixar/terminal/megamind.sh?site=https://attacker.example", "no-store", plain, address, 200},
		{"/baixar/not-real/megamind.sh", "", "", "Página não encontrada", 404},
		{"/site/site.css", "no-cache", "text/css; charset=utf-8", "{", 200},
		{"/site/", "", "", "", 404},
		{"/docs", "no-cache", "text/html; charset=utf-8", "Primeiros", 200},
		{"/", "no-cache", "text/html; charset=utf-8", "Baixar o Megamind", 200},
		{"/robots.txt", "no-cache", plain, "Sitemap", 200},
		{"/app", "", "", "server GET /app", 200},
		{"/assets/site.css", "", "", "server GET /assets/site.css", 200},
		{"/gone", "", "", "server GET /gone", 404},
	} {
		w, body := ask("GET", tc.path)
		if w.StatusCode != tc.status || (tc.cache != "" && w.Header.Get("Cache-Control") != tc.cache) || (tc.ctype != "" && w.Header.Get("Content-Type") != tc.ctype) || !strings.Contains(body, tc.body) {
			t.Errorf("%s: %d cache=%q type=%q body=%.80q", tc.path, w.StatusCode, w.Header.Get("Cache-Control"), w.Header.Get("Content-Type"), body)
		}
	}
	// The clients follow no redirect.
	for _, path := range []string{"/install.sh", "/install.ps1", "/mm/latest", "/mm/1.2.3/SHA256SUMS", "/mm//latest", "/mm/1.2.3/../latest", "/mm/1.2.3//SHA256SUMS", "/mm/../install.ps1",
		"/app-releases/app/latest.json", "/app-releases/app/1.2.3/changelog.md", "/app-releases//app/latest.json", "/app-releases/app/1.2.3/../latest.json", "/app-releases/./app/latest.json"} {
		if w, _ := ask("GET", path, "If-Modified-Since", "Wed, 01 Jan 2200 00:00:00 GMT", "If-None-Match", "*"); w.StatusCode >= 300 && w.StatusCode < 400 {
			t.Errorf("%s returned %d (Location %q)", path, w.StatusCode, w.Header.Get("Location"))
		}
	}
	for path, want := range map[string]string{
		"/app-releases/core/latest.json":                    "https://releases.herdr.dev/core/latest.json",
		"/app-releases/core/0.1.20/herdr-core-linux.tar.gz": "https://releases.herdr.dev/core/0.1.20/herdr-core-linux.tar.gz",
		"/app-releases/core/install.sh?src=app":             "https://releases.herdr.dev/core/install.sh?src=app",
	} {
		if w, _ := ask("GET", path); w.StatusCode != 302 || w.Header.Get("Location") != want {
			t.Errorf("%s: %d Location=%q", path, w.StatusCode, w.Header.Get("Location"))
		}
	}
	for _, path := range []string{"/app-releases/core/", "/app-releases/core/.env", "/app-releases/core/%2e%2e/x", "/app-releases/core/a%0d%0aX:y"} {
		if w, _ := ask("GET", path); w.StatusCode != 404 {
			t.Errorf("%s: %d Location=%q", path, w.StatusCode, w.Header.Get("Location"))
		}
	}
	// One download page per kind of visitor.
	mac, windows := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)", "Mozilla/5.0 (Windows NT 10.0; Win64; x64)"
	for agent, page := range map[string]string{mac: "baixar-mac.html", windows: "baixar-windows.html", mac + " Mobile Safari": "baixar-mobile.html", "Mozilla/5.0 (Linux; Android 14)": "baixar-mobile.html",
		"Mozilla/5.0 (Windows NT 10.0; ARM64)": "baixar.html", "curl/8": "baixar.html"} {
		w, body := ask("GET", "/baixar", "User-Agent", agent)
		if w.StatusCode != 200 || body != s.file(t, page) || !strings.Contains(w.Header.Get("Vary"), "User-Agent") || w.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d vary=%q, not %s", agent, w.StatusCode, w.Header.Get("Vary"), page)
		}
	}
	w, _ := ask("GET", "/")
	if csp := w.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "style-src 'self'") {
		t.Errorf("page policy: %q", csp)
	}
	if w, _ := ask("GET", "/baixar/terminal/megamind.sh"); !strings.HasPrefix(w.Header.Get("Content-Disposition"), "attachment") {
		t.Error("setup script is not a download")
	}
	if w, body := ask("HEAD", "/install.sh"); w.StatusCode != 200 || body != "" {
		t.Error("HEAD wrote a body")
	}
	if w, body := ask("GET", "/install.sh", "Range", "bytes=0-3"); w.StatusCode != 206 || body != "#!/b" {
		t.Error("no partial downloads")
	}
	// Signed in, the front page is the server's; so is everything written.
	if _, body := ask("GET", "/", "Cookie", "a=b; __Host-mm_session=x"); body != "server GET /" {
		t.Errorf("signed-in front page: %.80q", body)
	}
	if _, body := ask("POST", "/docs"); body != "server POST /docs" {
		t.Errorf("POST: %.80q", body)
	}
}
