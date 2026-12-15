package main

import (
	"os"
	process "os/exec"
	"path/filepath"
	"testing"
)

// Check what /baixar actually generates, not a hand-substituted version of
// the templates. The packaging tool is a sibling project, not a dependency of
// control; this opt-in contract runs without a real site or signing identity.
func TestNativeInstallerConsumesPublicAssistants(t *testing.T) {
	if os.Getenv("MM_TEST_NATIVE_CONTRACT") != "1" {
		t.Skip("set MM_TEST_NATIVE_CONTRACT=1 from a checkout with installer/")
	}
	root := t.TempDir()
	t.Setenv("APP_RELEASES_DIR", root)
	put := func(name, body string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fake := "desktop-fixture"
	put("app/latest.json", `{"version":"1.2.3","targets":{"windows-x86_64":{"sha256":"`+hash(fake)+`"},"macos-aarch64":{"sha256":"`+hash(fake)+`"}}}`)
	for _, platform := range []string{"windows-x86_64", "macos-aarch64"} {
		put("app/1.2.3/herdr-app-"+platform+".tar.gz", fake)
	}
	f := newFixture(t, nil)
	for _, target := range []struct{ platform, ext string }{{"macos-arm64", "sh"}, {"windows-x64", "ps1"}} {
		put("app/1.2.3/install."+target.ext, "fixture")
		for _, mode := range []string{"completo", "terminal", "agente"} {
			file := mode + "/megamind." + target.ext
			r := f.request(nil, "GET", "/baixar/"+file, "", "", "")
			status(t, r, 200)
			put("inputs/"+file, r.Body.String())
		}
		cmd := process.Command("go", "run", "./pack", "stage", "--channel", "dev", "--platform", target.platform, "--version", "1.2.3", "--site", issuer, "--from", filepath.Join(root, "inputs"), "--out", filepath.Join(root, "stage-"+target.platform))
		cmd.Dir = "../installer"
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s packaging rejected public setup: %v: %s", target.platform, err, out)
		}
	}
}
