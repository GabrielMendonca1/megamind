package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	process "os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Runs the generated assistant against offline fixtures in a temporary
// profile: stand-in downloads, mm, Agent and Desktop packages. Nothing is
// installed on this machine, no network, sudo, elevation or policy change.
// Only the test copy receives fixture hashes and the replacements below,
// never the product or the public download route.
//
//	MM_SETUP_SHELL=bash        native Apple Silicon (uses /bin/bash 3.2)
//	MM_SETUP_SHELL=pwsh        PowerShell 7 (Windows, or portability run elsewhere)
//	MM_SETUP_SHELL=powershell  Windows PowerShell 5.1
//
// Not covered here, by design: real Windows version resources, .lnk files and
// the Start menu (replaced by text fixtures), real releases and real logins.

const fixtureDesktop = "1.2.3"

type setupHarness struct {
	latest   string // where the version of mm is read
	t        *testing.T
	ps       bool
	exe      string
	ext      string
	stub     string
	scripts  map[string]string
	packages map[string][]byte // name in serve/ -> bytes
}

type setupRun struct {
	code   int
	res    map[string]any
	trace  string
	output string
}

func (r setupRun) get(path string) any {
	var v any = r.res
	for _, key := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[key]
	}
	return v
}

func (r setupRun) str(path string) string { s, _ := r.get(path).(string); return s }

func (r setupRun) expect(t *testing.T, outcome, code string, exit int) {
	t.Helper()
	if r.str("outcome") != outcome || r.str("code") != code || r.code != exit {
		t.Fatalf("got outcome=%s code=%s exit=%d, want %s/%s/%d\n%s\ntrace:\n%s", r.str("outcome"), r.str("code"), r.code, outcome, code, exit, r.output, r.trace)
	}
}

func writeFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func macPlist(id, version string) []byte {
	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>CFBundleExecutable</key><string>Megamind</string><key>CFBundleIdentifier</key><string>%s</string><key>CFBundleShortVersionString</key><string>%s</string><key>CFBundlePackageType</key><string>APPL</string><key>LSEnvironment</key><dict/></dict></plist>
`, id, version))
}

func exeInfo(name, version string) []byte {
	return []byte(fmt.Sprintf(`{"name":%q,"version":%q,"machine":"8664"}`, name, version))
}

// desktopPackage builds the Desktop tarball for the platform, like scripts/package.
func (h *setupHarness) desktopPackage(id, version string) []byte {
	stub, err := os.ReadFile(h.stub)
	if err != nil {
		h.t.Fatal(err)
	}
	var files []struct {
		name string
		data []byte
		mode int64
	}
	add := func(name string, data []byte, mode int64) {
		files = append(files, struct {
			name string
			data []byte
			mode int64
		}{name, data, mode})
	}
	if h.ps {
		add("herdr-app/herdr-app.exe", stub, 0755)
		add("herdr-app/herdr-app.exe.info", exeInfo(id, version), 0644)
		add("herdr-app/uninstall.ps1", []byte("# fixture\n"), 0644)
	} else {
		add("Megamind.app/Contents/Info.plist", macPlist(id, version), 0644)
		add("Megamind.app/Contents/MacOS/Megamind", stub, 0755)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}); err != nil {
			h.t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			h.t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		h.t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		h.t.Fatal(err)
	}
	return buf.Bytes()
}

// Fixture bootstraps: what the official mm and Agent bootstraps leave behind.
var fixtureInstallers = map[string]map[string]string{
	"sh": {
		"mm": `mkdir -p "$HOME/.local/bin" && cp "$MM_STUB" "$HOME/.local/bin/mm" && printf '%s\n' "${MM_FIXTURE_NEW_MM:-$MM_VERSION}" > "$MM_FIXTURE_DIR/mm-version"`,
		"agent": `mkdir -p "$HOME/.local/bin" && printf '#!/bin/bash\n# OVERLAY_REPO agent-update.mjs fixture\nexec "$MM_STUB_AGENT" "$@"\n' > "$HOME/.local/bin/agent" && chmod 755 "$HOME/.local/bin/agent" &&
printf 'Release: %s (assetId fixture, repo GabrielMendonca1/agent)\n' "$AGENT_VERSION" > "$MM_FIXTURE_DIR/agent-status"`,
	},
	"ps1": {
		"mm": `$dir = [IO.Path]::Combine($env:LOCALAPPDATA, 'Programs', 'Megamind'); New-Item -ItemType Directory -Force -Path $dir | Out-Null
Copy-Item -LiteralPath $env:MM_STUB -Destination ([IO.Path]::Combine($dir, 'mm.exe'))
$v = if ($env:MM_FIXTURE_NEW_MM) { $env:MM_FIXTURE_NEW_MM } else { $env:MM_VERSION }
[IO.File]::WriteAllText([IO.Path]::Combine($env:MM_FIXTURE_DIR, 'mm-version'), $v)`,
		"agent": `$dir = [IO.Path]::Combine($env:USERPROFILE, '.local', 'bin'); New-Item -ItemType Directory -Force -Path $dir | Out-Null
$f = [IO.Path]::Combine($dir, 'agent.cmd'); $nl = [string][char]10; $crlf = [string][char]13 + $nl
if ([IO.Path]::DirectorySeparatorChar -eq '\') { [IO.File]::WriteAllText($f, '@echo off' + $crlf + 'rem OVERLAY_REPO agent-update.mjs fixture' + $crlf + '"%MM_STUB_AGENT%" %*' + $crlf) }
else { [IO.File]::WriteAllText($f, '#!/bin/bash' + $nl + '# OVERLAY_REPO agent-update.mjs fixture' + $nl + 'exec "$MM_STUB_AGENT" "$@"' + $nl); & chmod 755 $f }
[IO.File]::WriteAllText([IO.Path]::Combine($env:MM_FIXTURE_DIR, 'agent-status'), 'Release: ' + $env:AGENT_VERSION + ' (assetId fixture, repo GabrielMendonca1/agent)')`,
	},
}

// Windows-only APIs replaced by text fixtures so the same orchestration runs
// on every host: version resources, .lnk files.
const psFixtureFunctions = `function Get-ExeInfo($exe) {
    $i = @{ name = ''; version = ''; file_version = ''; machine = '' }
    $f = "$exe.info"
    if (Test-Path -LiteralPath $f) { $j = Get-Content -Raw -LiteralPath $f | ConvertFrom-Json; $i.name = [string]$j.name; $i.version = [string]$j.version; $i.machine = [string]$j.machine }
    return $i
}
function Get-ShortcutTarget($link) { return (Get-Content -Raw -LiteralPath $link).Trim() }
function Set-Shortcut($link, $target) { [IO.File]::WriteAllText($link, $target) }
`

func newSetupHarness(t *testing.T) *setupHarness {
	shell := os.Getenv("MM_SETUP_SHELL")
	if shell == "" {
		t.Skip("set MM_SETUP_SHELL=bash, pwsh or powershell")
	}
	h := &setupHarness{t: t, ext: "sh"}
	switch shell {
	case "bash":
		if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
			t.Fatal("requires native Apple Silicon")
		}
		h.exe = "/bin/bash"
	case "pwsh", "powershell":
		h.ps, h.ext = true, "ps1"
		exe, err := process.LookPath(shell)
		if err != nil {
			t.Fatal(err)
		}
		h.exe = exe
	default:
		t.Fatal("bad shell")
	}
	h.stub = filepath.Join(t.TempDir(), "stub.exe")
	if output, err := process.Command("go", "build", "-o", h.stub, "./testdata/setup_stub.go").CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	id := "br.com.ogtecnologia.megamind"
	if h.ps {
		id = "herdr-app"
	}
	pkg := h.desktopPackage(id, fixtureDesktop)
	platform := platforms[h.ext]
	app := newFolder(t)
	// The manifest URL is ignored: the assistant uses the versioned file on this site.
	app.put("app/latest.json", `{"version":"`+fixtureDesktop+`","targets":{"`+platform+`":{"url":"https://elsewhere.example/x","sha256":"`+hash(string(pkg))+`"}}}`)
	app.put("app/"+fixtureDesktop+"/herdr-app-"+platform+".tar.gz", string(pkg))
	h.packages = map[string][]byte{
		"latest.txt":     []byte("0.3.7\n"),
		"mm." + h.ext:    []byte(fixtureInstallers[h.ext]["mm"]),
		"agent." + h.ext: []byte(fixtureInstallers[h.ext]["agent"]),
		"desktop.tar.gz": pkg,
	}
	s := publish(t, site{app: app.dir})
	mm, err := s.mmInstaller(h.ext)
	if err != nil {
		t.Fatal(err)
	}
	h.latest = mmReleases.FindStringSubmatch(mm)[1] + "/latest/download/latest"
	h.scripts = map[string]string{}
	for _, mode := range modes {
		body := s.file(t, "baixar/"+mode+"/megamind."+h.ext)
		if strings.Contains(body, "elsewhere.example") || (mode == "completo") != strings.Contains(body, "https://control.test/app-releases/app/"+fixtureDesktop+"/herdr-app-"+platform+".tar.gz") {
			t.Fatal("desktop package must come from this site's versioned file")
		}
		script := strings.NewReplacer(hash(mm), hash(fixtureInstallers[h.ext]["mm"]), bootstrapHash[h.ext], hash(fixtureInstallers[h.ext]["agent"])).Replace(body)
		if h.ps {
			// Hosted Windows runners are administrators and macOS has no
			// WindowsIdentity: drop only the elevation check in the test copy.
			start, end := strings.Index(script, "    # <elevation-check>"), strings.Index(script, "    # </elevation-check>")
			fs, fe := strings.Index(script, "function Get-ExeInfo($exe) {"), strings.Index(script, "function Test-Running($dir) {")
			if start < 0 || end < start || fs < 0 || fe < fs {
				t.Fatal("unexpected assistant layout")
			}
			script = script[:start] + script[end:]
			fs, fe = strings.Index(script, "function Get-ExeInfo($exe) {"), strings.Index(script, "function Test-Running($dir) {")
			script = script[:fs] + psFixtureFunctions + script[fe:]
			if runtime.GOOS != "windows" {
				t.Log("PowerShell portability run: native Windows checks still required")
			}
		}
		h.scripts[mode] = script
	}
	return h
}

type setupHome struct {
	h      *setupHarness
	dir    string
	path   string
	stubs  string
	extra  map[string]string
	script func(string) string
}

func (h *setupHarness) home() *setupHome {
	t := h.t
	// Physical path: processes report /private/var, not /var, on macOS.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "perfil limpo")
	bin, stubs := filepath.Join(dir, "path-bin"), filepath.Join(dir, "stubs")
	for _, d := range []string{bin, stubs, filepath.Join(dir, "tmp")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	link := func(dir, name string) {
		if err := os.Link(h.stub, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	path := bin
	if h.ps {
		for _, tool := range []string{"curl.exe", "git.exe"} {
			link(bin, tool)
		}
		link(stubs, "agent.exe")
		if runtime.GOOS != "windows" {
			if err := os.Symlink("/usr/bin/tar", filepath.Join(bin, "tar.exe")); err != nil {
				t.Fatal(err)
			}
			path += ":/usr/bin:/bin"
		}
	} else {
		link(bin, "curl")
		link(stubs, "agent")
		path += ":/usr/bin:/bin:/usr/sbin"
	}
	for name, data := range h.packages {
		writeFile(t, filepath.Join(dir, "serve", name), data, 0600)
	}
	return &setupHome{h: h, dir: dir, path: path, stubs: stubs, extra: map[string]string{}}
}

func (s *setupHome) set(name, value string) {
	writeFile(s.h.t, filepath.Join(s.dir, name), []byte(value), 0600)
}

func (s *setupHome) local(parts ...string) string {
	return filepath.Join(append([]string{s.dir, "AppData", "Local"}, parts...)...)
}

func (s *setupHome) run(mode string, env ...string) setupRun {
	t := s.h.t
	t.Helper()
	script := s.h.scripts[mode]
	if s.script != nil {
		script = s.script(script)
	}
	file := filepath.Join(s.dir, "setup."+s.h.ext)
	writeFile(t, file, []byte(script), 0600)
	result := filepath.Join(s.dir, "result.json")
	os.Remove(result)
	writeFile(t, filepath.Join(s.dir, "trace"), nil, 0600)
	args := []string{file}
	if s.h.ps {
		args = []string{"-NoProfile", "-NonInteractive", "-File", file}
	}
	agent := filepath.Join(s.stubs, "agent")
	if s.h.ps {
		agent += ".exe"
	}
	cmd := process.Command(s.h.exe, args...)
	cmd.Dir = s.dir
	cmd.Env = []string{"HOME=" + s.dir, "USERPROFILE=" + s.dir, "LOCALAPPDATA=" + s.local(), "APPDATA=" + filepath.Join(s.dir, "AppData", "Roaming"),
		"PATH=" + s.path, "MM_STUB=" + s.h.stub, "MM_STUB_AGENT=" + agent, "MM_FIXTURE_DIR=" + s.dir, "MM_FIXTURE_LATEST=" + s.h.latest,
		"TEMP=" + filepath.Join(s.dir, "tmp"), "TMP=" + filepath.Join(s.dir, "tmp"), "TMPDIR=" + filepath.Join(s.dir, "tmp"),
		"OS=Windows_NT", "PROCESSOR_ARCHITECTURE=AMD64", "POWERSHELL_TELEMETRY_OPTOUT=1",
		"MEGAMIND_SETUP_UI=native", "MEGAMIND_SETUP_RESULT=" + result}
	if runtime.GOOS == "windows" {
		for _, key := range []string{"SystemRoot", "windir", "ComSpec", "PATHEXT", "ProgramFiles", "ProgramData"} {
			cmd.Env = append(cmd.Env, key+"="+os.Getenv(key))
		}
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	code := 0
	var exit *process.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	r := setupRun{code: code, output: strings.ReplaceAll(string(out), "\r", "")}
	raw, err := os.ReadFile(result)
	if err != nil {
		t.Fatalf("no result file (exit %d): %s", code, out)
	}
	if err := json.Unmarshal(raw, &r.res); err != nil {
		t.Fatalf("bad result %q: %v", raw, err)
	}
	lines := strings.Split(strings.TrimSpace(r.output), "\n")
	last := lines[len(lines)-1]
	var fromStdout map[string]any
	if !strings.HasPrefix(last, "MEGAMIND_SETUP_RESULT ") || json.Unmarshal([]byte(strings.TrimPrefix(last, "MEGAMIND_SETUP_RESULT ")), &fromStdout) != nil || fmt.Sprint(fromStdout) != fmt.Sprint(r.res) {
		t.Fatalf("stdout must end with the same result: %q", last)
	}
	want := map[string]int{"ready": 0, "personal": 0, "installed": 0, "action_required": 3, "pending": 4, "unsupported": 2, "error": 1}
	if r.str("schema") != "megamind.setup/1" || r.str("mode") != mode || r.str("platform") != platforms[s.h.ext] || want[r.str("outcome")] != code {
		t.Fatalf("incoherent result (exit %d): %s", code, raw)
	}
	if strings.Contains(r.str("message"), "?") && strings.Contains(r.str("message"), "http") {
		t.Fatal("message carries a URL query")
	}
	tr, _ := os.ReadFile(filepath.Join(s.dir, "trace"))
	r.trace = strings.ReplaceAll(string(tr), "\r", "")
	return r
}

func (s *setupHome) exists(parts ...string) bool {
	_, err := os.Lstat(filepath.Join(append([]string{s.dir}, parts...)...))
	return err == nil
}

// Desktop already on disk: a bundle on Mac, the herdr-app folder on Windows.
func (s *setupHome) desktop(id, version string) string {
	stub, _ := os.ReadFile(s.h.stub)
	if s.h.ps {
		dir := s.local("Programs", "herdr-app")
		writeFile(s.h.t, filepath.Join(dir, "herdr-app.exe"), stub, 0755)
		writeFile(s.h.t, filepath.Join(dir, "herdr-app.exe.info"), exeInfo(id, version), 0600)
		return filepath.Join(dir, "herdr-app.exe")
	}
	app := filepath.Join(s.dir, "Applications", "Megamind.app")
	writeFile(s.h.t, filepath.Join(app, "Contents", "Info.plist"), macPlist(id, version), 0600)
	writeFile(s.h.t, filepath.Join(app, "Contents", "MacOS", "Megamind"), stub, 0755)
	return filepath.Join(app, "Contents", "MacOS", "Megamind")
}

func (s *setupHome) installed() (string, string) {
	if s.h.ps {
		raw, _ := os.ReadFile(s.local("Programs", "herdr-app", "herdr-app.exe.info"))
		var v struct{ Name, Version string }
		json.Unmarshal(raw, &v)
		return v.Name, v.Version
	}
	out, _ := process.Command("plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", filepath.Join(s.dir, "Applications", "Megamind.app", "Contents", "Info.plist")).Output()
	ver, _ := process.Command("plutil", "-extract", "CFBundleShortVersionString", "raw", "-o", "-", filepath.Join(s.dir, "Applications", "Megamind.app", "Contents", "Info.plist")).Output()
	return strings.TrimSpace(string(out)), strings.TrimSpace(string(ver))
}

// start runs a fixture Desktop executable as an open app; stop closes it.
func (s *setupHome) start(exe string) (stop func()) {
	cmd := process.Command(exe)
	cmd.Env = []string{"MM_FIXTURE_DIR=" + s.dir}
	if err := cmd.Start(); err != nil {
		s.h.t.Fatal(err)
	}
	done := false
	stop = func() {
		if !done {
			done = true
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	s.h.t.Cleanup(stop)
	// lint:testclock the system lists the process a moment later
	time.Sleep(300 * time.Millisecond)
	return stop
}

func (h *setupHarness) appID() string {
	if h.ps {
		return "herdr-app"
	}
	return "br.com.ogtecnologia.megamind"
}

func TestSetupAssistant(t *testing.T) {
	h := newSetupHarness(t)

	t.Run("clean install reports login, never connected", func(t *testing.T) {
		s := h.home()
		r := s.run("completo")
		r.expect(t, "action_required", "login_required", 3)
		for _, part := range []string{"download mm\n", "download agent\n", "download desktop\n", "mm status --json\n"} {
			if !strings.Contains(r.trace, part) {
				t.Fatalf("missing %q in %q", part, r.trace)
			}
		}
		if strings.Contains(r.trace, "mm login") || r.str("connection.state") != "signed_out" || r.str("next") != "login" {
			t.Fatal("native mode must not log in", r.trace)
		}
		for _, c := range []string{"mm", "agent", "desktop"} {
			if r.str("components."+c+".state") != "installed" {
				t.Fatal(c, r.res)
			}
		}
		if r.str("components.agent.release") != "v1.0.4" || r.str("components.mm.version") != "0.3.7" || r.str("components.desktop.version") != fixtureDesktop {
			t.Fatal("versions", r.res)
		}
		if id, v := s.installed(); id != h.appID() || v != fixtureDesktop {
			t.Fatal("desktop identity", id, v)
		}
		// Rerun after the native front signs in: nothing is downloaded again.
		s.set("signed", "")
		s.set("companies.json", `[{"slug":"acme","name":"Acme","enrolled":true,"stream":"sse"}]`)
		r = s.run("completo")
		r.expect(t, "ready", "ready", 0)
		if strings.Contains(r.trace, "download") || r.str("components.desktop.state") != "current" || r.str("components.agent.state") != "current" {
			t.Fatal("reinstalled something", r.trace)
		}
	})

	t.Run("connection states", func(t *testing.T) {
		s := h.home()
		s.run("terminal")
		s.set("signed", "")
		cases := []struct {
			companies, outcome, code, conn string
			exit                           int
		}{
			{`[]`, "personal", "no_org", "personal", 0},
			{`[{"slug":"lumen","name":"Personal","enrolled":true}]`, "personal", "no_org", "personal", 0},
			{`[{"slug":"a","enrolled":true,"stream":"sse"},{"slug":"b","enrolled":false}]`, "ready", "partial", "partial", 0},
			// A previously enrolled device cannot override the central block.
			{`[{"slug":"a","enrolled":true,"stream":"sse","directory_state":"link_required"}]`, "pending", "link_required", "link_required", 4},
			{`[{"slug":"a","enrolled":true,"stream":"sse","directory_state":"failed"}]`, "error", "company_sync_error", "error", 1},
			// Registered device without a live stream is not "connected" (as mm doctor).
			{`[{"slug":"a","enrolled":true,"stream":"connecting"}]`, "pending", "registered", "registered", 4},
			{`[{"slug":"a","enrolled":true}]`, "pending", "registered", "registered", 4},
			{`[{"slug":"a","enrolled":true,"stream":"denied"}]`, "error", "company_sync_error", "error", 1},
			{`[{"slug":"a","enrolled":false,"directory_state":"pending"}]`, "pending", "sync_pending", "pending", 4},
			{`[{"slug":"a","enrolled":false,"directory_state":"failed"}]`, "error", "company_sync_error", "error", 1},
			{`[{"slug":"a","enrolled":false}]`, "pending", "sync_pending", "pending", 4},
			{`[{"slug":"a","enrolled":false,"directory_state":"link_required"}]`, "pending", "link_required", "link_required", 4},
			{`[{"slug":"a","enrolled":false,"sync_error":"POST /enroll 403 not_a_member"}]`, "error", "company_sync_error", "error", 1},
		}
		for _, c := range cases {
			s.set("companies.json", c.companies)
			r := s.run("terminal")
			r.expect(t, c.outcome, c.code, c.exit)
			if r.str("connection.outcome") != c.conn || strings.Contains(r.trace, "download") || strings.Contains(r.trace, "login") {
				t.Fatal(c.companies, r.res, r.trace)
			}
		}
		// mm not running: the stream it reported is not a live connection.
		s.set("daemon", "false")
		s.set("companies.json", `[{"slug":"a","enrolled":true,"stream":"sse"}]`)
		s.run("terminal").expect(t, "pending", "registered", 4)
		s.set("daemon", "true")
		s.set("site", "https://other.test")
		r := s.run("terminal")
		r.expect(t, "action_required", "site_mismatch", 3)
		if r.trace != "mm version\nagent overlay-status\nmm status --json\n" {
			t.Fatalf("touched the session: %q", r.trace)
		}
		s.set("site", "https://control.test")
		r = s.run("terminal", "MEGAMIND_SETUP_EXPECT_ACCOUNT=acct-2")
		r.expect(t, "action_required", "account_mismatch", 3)
		if r.get("connection.account_match") != false || strings.Contains(r.trace, "login") {
			t.Fatal(r.res)
		}
	})

	t.Run("check mode changes nothing", func(t *testing.T) {
		s := h.home()
		r := s.run("completo", "MEGAMIND_SETUP_CHECK=1")
		r.expect(t, "action_required", "install_required", 3)
		if strings.Contains(r.trace, "download") || s.exists(".local", "bin", "mm") || s.exists("Applications") || s.exists("AppData", "Local", "Programs") {
			t.Fatal("check mode wrote", r.trace)
		}
		if r.str("components.mm.state") != "missing" || r.str("components.desktop.state") != "missing" {
			t.Fatal(r.res)
		}
	})

	t.Run("integrity and download failures stop before changes", func(t *testing.T) {
		s := h.home()
		r := s.run("completo", "MM_FIXTURE_CORRUPT=agent")
		r.expect(t, "error", "integrity", 1)
		if r.str("step") != "agent" || r.get("retryable") != true || strings.Contains(r.trace, "download desktop") || strings.Contains(r.trace, "status") {
			t.Fatal(r.res, r.trace)
		}
		r = s.run("completo", "MM_FIXTURE_OFFLINE=desktop")
		r.expect(t, "error", "download_failed", 1)
		if r.str("components.agent.state") != "installed" || r.str("components.mm.state") != "current" || s.exists("Applications", "Megamind.app") || s.exists("AppData", "Local", "Programs", "herdr-app") {
			t.Fatal(r.res)
		}
	})

	t.Run("never downgrade newer components", func(t *testing.T) {
		s := h.home()
		s.run("terminal").expect(t, "action_required", "login_required", 3)
		s.set("mm-version", "0.4.0")
		s.set("agent-status", "Release: v1.0.10 (assetId newer, repo GabrielMendonca1/agent)")
		s.desktop(h.appID(), "1.2.10")
		r := s.run("completo", "MEGAMIND_SETUP_CONSENT=update-desktop")
		r.expect(t, "action_required", "login_required", 3)
		if strings.Contains(r.trace, "download") || r.str("components.agent.release") != "v1.0.10" || r.str("components.mm.version") != "0.4.0" || r.str("components.desktop.version") != "1.2.10" || r.get("backup") != nil {
			t.Fatal(r.res, r.trace)
		}
		s.set("agent-status", "Release: nightly (assetId dev, repo GabrielMendonca1/agent)")
		r = s.run("agente")
		r.expect(t, "action_required", "foreign_agent", 3)
		if strings.Contains(r.trace, "download") {
			t.Fatal("overwrote unknown Agent")
		}
	})

	t.Run("reject stale feed and concurrent upgrades", func(t *testing.T) {
		s := h.home()
		s.run("terminal").expect(t, "action_required", "login_required", 3)
		s.set("mm-version", "0.3.6")
		s.set("serve/latest.txt", "0.3.5\n")
		r := s.run("terminal")
		r.expect(t, "error", "mm_outdated", 1)
		if strings.Contains(r.trace, "download mm") {
			t.Fatal("started stale bootstrap")
		}
		s.set("serve/latest.txt", "0.3.8\n")
		r = s.run("terminal", "MM_VERSION=0.2.0")
		if r.str("components.mm.version") != "0.3.8" {
			t.Fatal("did not pin selected version", r.res)
		}
		s.set("mm-version", "0.3.6")
		r = s.run("terminal", "MM_FIXTURE_CONCURRENT=mm")
		r.expect(t, "error", "verify_failed", 1)
		if r.str("components.mm.version") != "0.9.0" {
			t.Fatal("replaced newer mm", r.res)
		}
		s.set("agent-status", "Release: v1.0.3 (assetId old, repo GabrielMendonca1/agent)")
		r = s.run("agente", "MM_FIXTURE_CONCURRENT=agent")
		r.expect(t, "error", "verify_failed", 1)
		if r.str("components.agent.release") != "v1.5.0" {
			t.Fatal("replaced newer agent", r.res)
		}
	})

	t.Run("agent release pin, unknown and foreign agents", func(t *testing.T) {
		s := h.home()
		s.run("agente")
		s.set("agent-status", "Release: v1.0.3 (assetId old, repo GabrielMendonca1/agent)")
		r := s.run("agente")
		r.expect(t, "installed", "installed", 0)
		if r.str("components.agent.state") != "updated" || r.str("components.agent.release") != "v1.0.4" || strings.Count(r.trace, "download") != 1 || strings.Contains(r.trace, "mm ") {
			t.Fatal(r.res, r.trace)
		}
		s.set("agent-status", "Release: unknown (local install or unrecorded release)")
		r = s.run("agente")
		r.expect(t, "action_required", "foreign_agent", 3)
		if strings.Contains(r.trace, "download") {
			t.Fatal("replaced a local Agent")
		}
		// Another vendor's "agent" at the same path: never executed, never replaced.
		launcher := filepath.Join(s.dir, ".local", "bin", "agent")
		if h.ps {
			launcher += ".cmd"
		}
		writeFile(t, launcher, []byte("#!/bin/sh\necho other\n"), 0755)
		r = s.run("agente")
		r.expect(t, "action_required", "foreign_agent", 3)
		if strings.Contains(r.trace, "agent overlay-status") {
			t.Fatal("ran an unknown agent")
		}
		if raw, _ := os.ReadFile(launcher); string(raw) != "#!/bin/sh\necho other\n" {
			t.Fatal("overwrote unknown agent")
		}
	})

	t.Run("mm versions and PATH", func(t *testing.T) {
		s := h.home()
		// An mm on PATH is not the installed mm: the canonical one is installed.
		name := "mm"
		if h.ps {
			name = "mm.exe"
		}
		if err := os.Link(h.stub, filepath.Join(s.dir, "path-bin", name)); err != nil {
			t.Fatal(err)
		}
		r := s.run("terminal")
		if !strings.Contains(r.trace, "download mm") || r.str("components.mm.state") != "installed" {
			t.Fatal("PATH mm counted as installed", r.trace)
		}
		s.set("mm-version", "0.3.6")
		r = s.run("terminal")
		if r.str("components.mm.state") != "updated" || r.str("components.mm.version") != "0.3.7" {
			t.Fatal(r.res)
		}
		s.set("mm-version", "0.3.6")
		r = s.run("terminal", "MM_FIXTURE_NEW_MM=0.3.6")
		r.expect(t, "error", "mm_outdated", 1)
		s.set("mm-version", "dev")
		r = s.run("terminal")
		r.expect(t, "action_required", "foreign_mm", 3)
		if strings.Contains(r.trace, "download") {
			t.Fatal("replaced an unknown mm")
		}
	})

	t.Run("legacy desktop needs consent and is preserved", func(t *testing.T) {
		s := h.home()
		var legacy string
		profile := filepath.Join(s.dir, "Library", "Application Support", "Megamind", "settings.json")
		if h.ps {
			legacy = s.local("Programs", "Megamind", "Megamind.exe")
			writeFile(t, legacy, []byte("electron"), 0600)
			writeFile(t, legacy+".info", exeInfo("Megamind", "2.0.122"), 0600)
			writeFile(t, s.local("Programs", "Megamind", "resources", "app.asar"), []byte("asar"), 0600)
			writeFile(t, filepath.Join(s.dir, "AppData", "Roaming", "Microsoft", "Windows", "Start Menu", "Programs", "Megamind.lnk"), []byte(legacy), 0600)
			profile = filepath.Join(s.dir, "AppData", "Roaming", "Megamind", "settings.json")
		} else {
			app := filepath.Join(s.dir, "Applications", "Megamind.app")
			writeFile(t, filepath.Join(app, "Contents", "Info.plist"), macPlist("app.megamind.desktop", "2.0.122"), 0600)
			legacy = filepath.Join(app, "Contents", "MacOS", "Megamind")
			stub, _ := os.ReadFile(h.stub)
			writeFile(t, legacy, stub, 0755)
		}
		writeFile(t, profile, []byte(`{"projects":["x"]}`), 0600)
		r := s.run("completo")
		r.expect(t, "action_required", "consent_required", 3)
		if fmt.Sprint(r.get("consent")) != "[migrate-legacy]" || r.str("legacy.identity") != "app.megamind.desktop" || r.str("legacy.version") != "2.0.122" || strings.Contains(r.trace, "download") {
			t.Fatal(r.res, r.trace)
		}
		if !h.ps {
			// The legacy app open at the destination path: never closed, nothing moved.
			stop := s.start(legacy)
			r = s.run("completo", "MEGAMIND_SETUP_CONSENT=migrate-legacy")
			r.expect(t, "action_required", "app_running", 3)
			stop()
		}
		r = s.run("completo", "MEGAMIND_SETUP_CONSENT=replace_legacy_app")
		r.expect(t, "action_required", "login_required", 3)
		if id, v := s.installed(); id != h.appID() || v != fixtureDesktop {
			t.Fatal("not installed", id, v)
		}
		if raw, _ := os.ReadFile(profile); string(raw) != `{"projects":["x"]}` {
			t.Fatal("legacy profile touched")
		}
		if h.ps {
			if raw, _ := os.ReadFile(legacy); string(raw) != "electron" || r.str("legacy.state") != "kept" || r.str("components.desktop.shortcut") != "ok" {
				t.Fatal("legacy app must stay", r.res)
			}
			backup := r.str("backup.path")
			if raw, _ := os.ReadFile(filepath.Join(backup, "Megamind.lnk.previous")); string(raw) != legacy {
				t.Fatal("legacy shortcut not kept", backup)
			}
		} else {
			backup := r.str("backup.path")
			out, _ := process.Command("plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", filepath.Join(backup, "Contents", "Info.plist")).Output()
			if r.str("legacy.state") != "moved" || strings.TrimSpace(string(out)) != "app.megamind.desktop" || !strings.HasPrefix(backup, filepath.Join(s.dir, "Library", "Application Support", "Megamind Setup", "backup")) {
				t.Fatal("legacy bundle not preserved", r.res)
			}
		}
	})

	t.Run("foreign app is never replaced", func(t *testing.T) {
		s := h.home()
		exe := s.desktop("com.example.other", "9.9.9")
		r := s.run("completo", "MEGAMIND_SETUP_CONSENT=migrate-legacy,update-desktop")
		r.expect(t, "action_required", "foreign_app", 3)
		if strings.Contains(r.trace, "download") {
			t.Fatal("prepared over a foreign app")
		}
		if _, err := os.Stat(exe); err != nil {
			t.Fatal("foreign app removed")
		}
	})

	t.Run("update desktop: consent, app in use, backup", func(t *testing.T) {
		s := h.home()
		exe := s.desktop(h.appID(), "1.2.2")
		r := s.run("completo")
		r.expect(t, "action_required", "consent_required", 3)
		if fmt.Sprint(r.get("consent")) != "[update-desktop]" || r.str("components.desktop.version") != "1.2.2" || r.str("components.desktop.expected") != fixtureDesktop {
			t.Fatal(r.res)
		}
		stop := s.start(exe)
		r = s.run("completo", "MEGAMIND_SETUP_CONSENT=update-desktop")
		r.expect(t, "action_required", "app_running", 3)
		if r.get("components.desktop.running") != true || r.str("next") != "close_app" || strings.Contains(r.trace, "download") {
			t.Fatal(r.res)
		}
		stop()
		// lint:testclock the system lists the process a moment later
		time.Sleep(200 * time.Millisecond)
		r = s.run("completo", "MEGAMIND_SETUP_CONSENT=update-desktop")
		r.expect(t, "action_required", "login_required", 3)
		if r.str("components.desktop.state") != "updated" || r.str("backup.path") == "" {
			t.Fatal(r.res)
		}
		if _, v := s.installed(); v != fixtureDesktop {
			t.Fatal("not updated", v)
		}
		previous := filepath.Join(r.str("backup.path"), "herdr-app.exe.info")
		if !h.ps {
			previous = filepath.Join(r.str("backup.path"), "Contents", "Info.plist")
		}
		if raw, _ := os.ReadFile(previous); !strings.Contains(string(raw), "1.2.2") {
			t.Fatal("previous version not kept in backup")
		}
	})

	t.Run("failed swap restores previous app", func(t *testing.T) {
		s := h.home()
		s.desktop(h.appID(), "1.2.2")
		s.script = func(v string) string {
			old := `  if ! mv "$stage/Megamind.app" "$target"; then`
			repl := `  if ! false; then`
			if h.ps {
				old = `    Move-Item -LiteralPath $newDir -Destination $appDir`
				repl = `    throw 'injected failure'`
			}
			if !strings.Contains(v, old) {
				t.Fatal("unexpected assistant layout")
			}
			return strings.Replace(v, old, repl, 1)
		}
		r := s.run("completo", "MEGAMIND_SETUP_CONSENT=update-desktop")
		if r.str("outcome") != "error" || r.code != 1 || r.get("backup") != nil {
			t.Fatal(r.res)
		}
		if _, v := s.installed(); v != "1.2.2" {
			t.Fatal("previous app not restored", v)
		}
	})

	t.Run("unsupported platform", func(t *testing.T) {
		s := h.home()
		env := []string{"PROCESSOR_ARCHITECTURE=ARM64"}
		if !h.ps {
			if err := os.Link(h.stub, filepath.Join(s.dir, "path-bin", "uname")); err != nil {
				t.Fatal(err)
			}
			env = []string{"MM_FIXTURE_UNAME_M=x86_64"}
		}
		r := s.run("completo", env...)
		r.expect(t, "unsupported", "unsupported_platform", 2)
		if r.trace != "" {
			t.Fatal(r.trace)
		}
	})
}
