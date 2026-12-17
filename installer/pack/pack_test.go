package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const site = "https://megamind.example.com"

func fixtureScript(platform, mode, origin string) string {
	if platform == "macos-arm64" {
		return "#!/usr/bin/env bash\nsite='" + origin + "'\nmode='" + mode + "'\necho fixture\n"
	}
	return "& {\n$site = '" + origin + "'\n$mode = '" + mode + "'\n}\n"
}

func writeFrom(t *testing.T, platform, origin string, edit func(mode, body string) string) string {
	t.Helper()
	dir := t.TempDir()
	for _, mode := range modes {
		body := fixtureScript(platform, mode, origin)
		if edit != nil {
			body = edit(mode, body)
		}
		p := filepath.Join(dir, mode, "megamind."+platforms[platform])
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	return dir
}

func pinsFor(t *testing.T, platform, origin string) string {
	t.Helper()
	var b strings.Builder
	for _, mode := range modes {
		b.WriteString(sum([]byte(fixtureScript(platform, mode, origin))) + "  " + mode + "." + platforms[platform] + "\n")
	}
	p := filepath.Join(t.TempDir(), "pins")
	os.WriteFile(p, []byte(b.String()), 0o644)
	return p
}

func TestStageDevAndRelease(t *testing.T) {
	for platform := range platforms {
		t.Run(platform, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "stage")
			m, err := stage(stageOpts{channel: "dev", platform: platform, version: "0.1.0", site: site, from: writeFrom(t, platform, site, nil), out: out})
			if err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(filepath.Join(out, "manifest.json"))
			if _, err := decodeManifest(b, false); err != nil {
				t.Fatal(err)
			}
			if m.Assistants["agente"].SHA256 != sum([]byte(fixtureScript(platform, "agente", site))) {
				t.Fatal("hash mismatch")
			}
			rel := t.TempDir()
			pkg := filepath.Join(rel, packageName("0.1.0", "dev", platform))
			os.WriteFile(pkg, []byte("package"), 0o644)
			kind := map[string]string{"macos-arm64": "adhoc", "windows-x64": "none"}[platform]
			// A dev package can never claim a production signature.
			if err := release(out, pkg, Signing{Kind: "developer-id", TeamID: "ABCDE12345"}); err == nil {
				t.Fatal("dev accepted prod signing")
			}
			if err := release(out, pkg, Signing{Kind: kind}); err != nil {
				t.Fatal(err)
			}
			if _, err := checkRelease(rel); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(pkg, []byte("tampered"), 0o644)
			if _, err := checkRelease(rel); err == nil {
				t.Fatal("tampered package accepted")
			}
		})
	}
}

func TestStageRejects(t *testing.T) {
	p := "macos-arm64"
	cases := map[string]stageOpts{
		"prod without pins":   {channel: "prod", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, nil)},
		"prod reserved host":  {channel: "prod", platform: p, version: "0.1.0", site: "https://megamind.test", from: writeFrom(t, p, "https://megamind.test", nil), pins: pinsFor(t, p, "https://megamind.test")},
		"prod port":           {channel: "prod", platform: p, version: "0.1.0", site: "https://megamind.example.com:8443", from: writeFrom(t, p, "https://megamind.example.com:8443", nil), pins: pinsFor(t, p, "https://megamind.example.com:8443")},
		"http site":           {channel: "dev", platform: p, version: "0.1.0", site: "http://megamind.example.com", from: writeFrom(t, p, "http://megamind.example.com", nil)},
		"site with path":      {channel: "dev", platform: p, version: "0.1.0", site: site + "/x", from: writeFrom(t, p, site+"/x", nil)},
		"rendered for other":  {channel: "dev", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, "https://other.example.com", nil)},
		"placeholder left":    {channel: "dev", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, func(m, b string) string { return b + "x='@MM_SHA@'\n" })},
		"no shebang":          {channel: "dev", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, func(m, b string) string { return strings.TrimPrefix(b, "#!") })},
		"pin mismatch":        {channel: "dev", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, func(m, b string) string { return b + "# changed\n" }), pins: pinsFor(t, p, site)},
		"bad version":         {channel: "dev", platform: p, version: "1.0", site: site, from: writeFrom(t, p, site, nil)},
		"bad channel":         {channel: "beta", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, nil)},
		"missing mode":        {channel: "dev", platform: "windows-x64", version: "0.1.0", site: site, from: writeFrom(t, p, site, nil)},
		"oversized":           {channel: "dev", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, func(m, b string) string { return b + strings.Repeat("#", maxAssistant) })},
		"binary content":      {channel: "dev", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, func(m, b string) string { return b + "\x00" })},
		"fetch and from both": {channel: "dev", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, nil), fetch: true},
	}
	for name, o := range cases {
		t.Run(name, func(t *testing.T) {
			o.out = filepath.Join(t.TempDir(), "stage")
			if _, err := stage(o); err == nil {
				t.Fatal("accepted")
			}
			if _, err := os.Stat(o.out); err == nil {
				t.Fatal("wrote output on failure")
			}
		})
	}
}

func TestStageProdWithPins(t *testing.T) {
	p := "windows-x64"
	out := filepath.Join(t.TempDir(), "stage")
	if _, err := stage(stageOpts{channel: "prod", platform: p, version: "1.2.3", site: site, from: writeFrom(t, p, site, nil), pins: pinsFor(t, p, site), out: out}); err != nil {
		t.Fatal(err)
	}
	rel := t.TempDir()
	pkg := filepath.Join(rel, packageName("1.2.3", "prod", p))
	os.WriteFile(pkg, []byte("exe"), 0o644)
	for _, s := range []Signing{{Kind: "none"}, {Kind: "authenticode"}, {Kind: "authenticode", Thumbprint: "xyz"}, {Kind: "developer-id", TeamID: "ABCDE12345"}} {
		if err := release(out, pkg, s); err == nil {
			t.Fatalf("prod accepted %+v", s)
		}
	}
	if err := release(out, pkg, Signing{Kind: "authenticode", Thumbprint: strings.Repeat("AB", 20)}); err != nil {
		t.Fatal(err)
	}
	if m, err := checkRelease(rel); err != nil || m.Package.File != "Megamind-Instalador-1.2.3-windows-x64.exe" {
		t.Fatal(err)
	}
	// A staged assistant edited after staging must not be released.
	os.WriteFile(filepath.Join(out, "agente.ps1"), []byte("changed"), 0o644)
	if err := release(out, pkg, Signing{Kind: "authenticode", Thumbprint: strings.Repeat("AB", 20)}); err == nil {
		t.Fatal("released modified stage")
	}
}

func TestReleaseNameAndExtraFiles(t *testing.T) {
	p := "macos-arm64"
	out := filepath.Join(t.TempDir(), "stage")
	if _, err := stage(stageOpts{channel: "dev", platform: p, version: "0.1.0", site: site, from: writeFrom(t, p, site, nil), out: out}); err != nil {
		t.Fatal(err)
	}
	rel := t.TempDir()
	wrong := filepath.Join(rel, "Megamind-Instalador-0.1.0-macos-arm64.dmg") // dev without -dev suffix
	os.WriteFile(wrong, []byte("dmg"), 0o644)
	if err := release(out, wrong, Signing{Kind: "adhoc"}); err == nil {
		t.Fatal("dev package without -dev name accepted")
	}
	os.Remove(wrong)
	pkg := filepath.Join(rel, packageName("0.1.0", "dev", p))
	os.WriteFile(pkg, []byte("dmg"), 0o644)
	if err := release(out, pkg, Signing{Kind: "adhoc"}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(rel, "extra.sh"), []byte("x"), 0o644)
	if _, err := checkRelease(rel); err == nil {
		t.Fatal("extra file accepted")
	}
}

func TestFetch(t *testing.T) {
	p := "macos-arm64"
	var origin string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/baixar/agente/megamind.sh":
			http.Redirect(w, r, "http://evil.example.com/x", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/baixar/"):
			mode := strings.Split(r.URL.Path, "/")[2]
			w.Write([]byte(fixtureScript(p, mode, origin)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	origin = srv.URL
	_, err := stage(stageOpts{channel: "dev", platform: p, version: "0.1.0", site: origin, fetch: true, client: srv.Client(), out: filepath.Join(t.TempDir(), "s")})
	if err == nil || !strings.Contains(err.Error(), "redirect refused") {
		t.Fatalf("cross-scheme redirect not refused: %v", err)
	}
}

func TestPins(t *testing.T) {
	good := strings.Repeat("a", 64)
	if _, err := parsePins([]byte(good+"  completo.sh\n"+good+"  terminal.sh\n"+good+" *agente.sh\n"), "macos-arm64"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		good + "  completo.sh\n" + good + "  terminal.sh\n",
		good + "  completo.ps1\n" + good + "  terminal.sh\n" + good + "  agente.sh\n",
		good + "  completo.sh\n" + good + "  completo.sh\n" + good + "  agente.sh\n",
		strings.ToUpper(good) + "  completo.sh\n" + good + "  terminal.sh\n" + good + "  agente.sh\n",
	} {
		if _, err := parsePins([]byte(bad), "macos-arm64"); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestUXTable(t *testing.T) {
	b, err := os.ReadFile("../shared/ux.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkUX(b); err != nil {
		t.Fatal(err)
	}
	broken := strings.Replace(string(b), `"Megamind pronto, com pendências"`, `"Rode mm status"`, 1)
	if err := checkUX([]byte(broken)); err == nil {
		t.Fatal("terminal instruction accepted")
	}
	broken = strings.Replace(string(b), `"title": "Megamind pronto"`, `"title": "Megamind conectado"`, 1)
	if err := checkUX([]byte(broken)); err == nil {
		t.Fatal("live-connection claim accepted")
	}
	broken = strings.Replace(string(b), `"actions": ["recheck", "close"], "auto_recheck": true`, `"actions": ["open_app", "close"], "auto_recheck": true`, 1)
	if broken == string(b) {
		t.Fatal("fixture drift")
	}
	if err := checkUX([]byte(broken)); err == nil {
		t.Fatal("open_app on pending accepted")
	}
}
