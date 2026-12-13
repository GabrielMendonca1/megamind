package main

import (
	"os"
	process "os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Runs the generated installer against tiny offline packages. Only the test
// copy receives fixture hashes, never the product or the public download route.
func TestSetupAssistant(t *testing.T) {
	shell := os.Getenv("MM_SETUP_SHELL")
	if shell == "" {
		t.Skip("set MM_SETUP_SHELL=bash, pwsh or powershell")
	}
	if shell != "bash" && shell != "powershell" && shell != "pwsh" {
		t.Fatal("bad shell")
	}
	ps := shell != "bash"
	if !ps && (runtime.GOOS != "darwin" || runtime.GOARCH != "arm64") {
		t.Fatal("requires native Apple Silicon")
	}
	exe, err := process.LookPath(shell)
	if err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(t.TempDir(), "stub.exe")
	if output, err := process.Command("go", "build", "-o", stub, "./testdata/setup_stub.go").CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	ext := "sh"
	if ps {
		ext = "ps1"
	}
	f := newFixture(t, nil)
	put := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	release := t.TempDir()
	t.Setenv("APP_RELEASES_DIR", release)
	put(filepath.Join(release, "app", "latest.json"), `{"version":"1.2.3","targets":{"windows-x86_64":{},"macos-aarch64":{}}}`)
	for _, platform := range []string{"windows-x86_64", "macos-aarch64"} {
		put(filepath.Join(release, "app", "1.2.3", "herdr-app-"+platform+".tar.gz"), "fixture")
	}
	for _, mode := range []string{"completo", "terminal", "agente"} {
		t.Run(mode, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "clean profile")
			bin := filepath.Join(home, "bin")
			if err := os.MkdirAll(bin, 0700); err != nil {
				t.Fatal(err)
			}
			link := func(tool string) {
				if err := os.Link(stub, filepath.Join(bin, tool)); err != nil {
					t.Fatal(err)
				}
			}
			paths := bin
			sources := map[string]string{
				"mm":      `mkdir -p "$HOME/.local/bin" && cp "$MM_STUB" "$HOME/.local/bin/mm"`,
				"agent":   `mkdir -p "$HOME/.local/bin" && cp "$MM_STUB" "$HOME/.local/bin/agent"`,
				"desktop": `mkdir -p "$HOME/Applications/Megamind.app"`,
			}
			if ps {
				for _, tool := range []string{"git.exe", "tar.exe", "curl.exe"} {
					link(tool)
				}
				sources = map[string]string{
					"mm":      `$dir=Join-Path $env:LOCALAPPDATA 'Programs/Megamind'; New-Item -ItemType Directory -Force -Path $dir | Out-Null; Copy-Item $env:MM_STUB (Join-Path $dir 'mm.exe')`,
					"agent":   `$dir=Join-Path $env:USERPROFILE '.local/bin'; New-Item -ItemType Directory -Force -Path $dir | Out-Null; Copy-Item $env:MM_STUB (Join-Path $dir 'agent.exe')`,
					"desktop": `$dir=Join-Path $env:LOCALAPPDATA 'Programs/herdr-app'; New-Item -ItemType Directory -Force -Path $dir | Out-Null; Copy-Item $env:MM_STUB (Join-Path $dir 'herdr-app.exe')`,
				}
			} else {
				link("curl")
				paths += ":/usr/bin:/bin"
			}
			for part, source := range sources {
				put(filepath.Join(home, part+"."+ext), source)
			}
			put(filepath.Join(release, "app", "1.2.3", "install."+ext), sources["desktop"])
			w := f.request(nil, "GET", "/baixar/"+mode+"/megamind."+ext, "", "", "")
			status(t, w, 200)
			mm, err := mmInstallers.ReadFile("mm-install/install." + ext)
			if err != nil {
				t.Fatal(err)
			}
			script := strings.NewReplacer(hash(string(mm)), hash(sources["mm"]), bootstrapHash[ext], hash(sources["agent"])).Replace(w.Body.String())
			if ps {
				// Windows hosted runners run as administrators, macOS can run PowerShell
				// Core. Test orchestration without privileged operations; do not change
				// execution policy or add a runtime switch to the distributed installer.
				start, end := strings.Index(script, "$identity ="), strings.Index(script, "$site =")
				if start < 0 || end < start {
					t.Fatal("unexpected bootstrap layout")
				}
				script = script[:start] + script[end:]
				if runtime.GOOS != "windows" {
					t.Log("PowerShell portability run: native Windows checks still required")
					script = strings.ReplaceAll(script, "$env:Path", "$env:PATH")
					script = strings.ReplaceAll(script, `Join-Path $PSHOME 'pwsh.exe'`, `Join-Path $PSHOME 'pwsh'`)
					script = strings.ReplaceAll(script, `$env:LOCALAPPDATA\Programs\Megamind;$env:USERPROFILE\.local\bin;$env:PATH`, `${env:LOCALAPPDATA}/Programs/Megamind:${env:USERPROFILE}/.local/bin:${env:PATH}`)
				}
			}
			installer := filepath.Join(home, "setup."+ext)
			put(installer, script)
			args := []string{installer}
			if ps {
				args = []string{"-NoProfile", "-NonInteractive", "-File", installer}
			}
			run := func(corrupt, other string, ok bool) string {
				t.Helper()
				trace := filepath.Join(home, "trace")
				put(trace, "")
				cmd := process.Command(exe, args...)
				cmd.Dir = home
				cmd.Env = []string{"HOME=" + home, "USERPROFILE=" + home, "LOCALAPPDATA=" + home, "PATH=" + paths, "MM_STUB=" + stub, "MM_FIXTURE_DIR=" + home, "MM_FIXTURE_OTHER=" + other, "MM_FIXTURE_CORRUPT=" + corrupt, "TEMP=" + home, "TMP=" + home, "TMPDIR=" + home, "OS=Windows_NT", "PROCESSOR_ARCHITECTURE=AMD64", "POWERSHELL_TELEMETRY_OPTOUT=1"}
				if runtime.GOOS == "windows" {
					for _, key := range []string{"SystemRoot", "windir", "ComSpec", "PATHEXT", "ProgramFiles", "ProgramData"} {
						cmd.Env = append(cmd.Env, key+"="+os.Getenv(key))
					}
				}
				out, err := cmd.CombinedOutput()
				if ok != (err == nil) {
					t.Fatalf("unexpected outcome %v: %s", err, out)
				}
				raw, err := os.ReadFile(trace)
				if err != nil {
					t.Fatal(err)
				}
				return strings.ReplaceAll(string(raw), "\r", "")
			}
			bad := run("agent", "", false)
			if !strings.Contains(bad, "download agent\n") || strings.Contains(bad, "login") {
				t.Fatalf("hash failure did not stop before login: %q", bad)
			}
			first := run("", "", true)
			again := run("", "", true)
			expected := "download agent\n"
			if mode == "completo" {
				expected += "download desktop\n"
			}
			if mode != "agente" {
				if !strings.Contains(bad, "download mm\n") {
					t.Fatal("missing mm bootstrap")
				}
				expected += "status --json\nlogin --site https://control.test\ncompanies\n"
			}
			if first != expected {
				t.Fatalf("resume got %q want %q", first, expected)
			}
			if mode == "agente" {
				if again != "" {
					t.Fatal(again)
				}
			} else {
				if again != "status --json\ncompanies\n" {
					t.Fatal("duplicate download or login:", again)
				}
				if trace := run("", "different", false); trace != "status --json\n" {
					t.Fatal("overwrote session", trace)
				}
			}
			t.Logf("%s: digest rejection, resume, no duplicate installs", mode)
		})
	}
}
