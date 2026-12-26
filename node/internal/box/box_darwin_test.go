package box

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLocalhost(t *testing.T) {
	f := setup(t)
	if out := f.ok(t, f.self, "probe", "http"); out != "inside" {
		t.Errorf("loopback HTTP: %s", out)
	}
	// TEST-NET-1. A timeout or routing failure is not evidence of a denial.
	out, err := f.command(t, f.self, "probe", "tcp", "192.0.2.1:49187").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "operation not permitted") {
		t.Fatalf("off-host TCP: %s %v", out, err)
	}
}

func TestWebHTTPS(t *testing.T) {
	f := setup(t)
	const url = "https://example.com/"
	curl := []string{"/usr/bin/curl", "-q", "-sSI", "--max-time", "10", url}
	cmd := exec.Command(curl[0], curl[1:]...)
	cmd.Env = environment()
	if err := cmd.Run(); err != nil {
		t.Skip("HTTPS unavailable outside box:", err)
	}
	f.p.Web = true
	f.ok(t, curl...)
	f.ok(t, f.self, "probe", "https", url)
}

func TestMacServices(t *testing.T) {
	f := setup(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	blocked := [][]string{
		{"/usr/bin/osascript", "-e", `tell application "Terminal" to do script "true"`},
		{"/usr/bin/open", f.work},
		{"/usr/bin/security", "list-keychains"},
		{"/bin/sh", "-c", `: < "$1"`, "sh", filepath.Join(home, "Library/Keychains/login.keychain-db")},
		{"/bin/sh", "-c", `: < "$1"`, "sh", filepath.Join(home, "Library/Keychains/login.keychain")},
		{"/usr/bin/pbpaste"},
		{"/usr/bin/crontab", "-l"},
		{"/usr/bin/at", "-l"},
		{"/usr/bin/sudo", "-V"},
		{"/bin/ps", "-p", strconv.Itoa(os.Getpid())},
	}
	t.Setenv("LC_ALL", "C")
	for _, web := range []bool{false, true} {
		f.p.Web = web
		for _, argv := range blocked {
			f.blocked(t, argv...)
		}
		// A missing password would also give a nonzero exit status.
		for _, argv := range [][]string{
			{"/usr/bin/security", "find-generic-password", "-s", "box.nonexistent.test"},
			{"/usr/bin/security", "find-internet-password", "-s", "box.invalid"},
		} {
			out, err := f.command(t, argv...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "Operation not permitted") {
				t.Errorf("web=%t: expected denial of %q, got %v", web, argv, err)
			}
		}
	}
}

func TestLaunchd(t *testing.T) {
	f := setup(t)
	for _, action := range []string{"submit", "bootstrap"} {
		t.Run(action, func(t *testing.T) {
			id := fmt.Sprintf("test.box.%d.%d", os.Getpid(), time.Now().UnixNano())
			domain := fmt.Sprintf("gui/%d", os.Getuid())
			marker := filepath.Join(f.outside, id)
			plist := filepath.Join(f.work, id+".plist")
			write(t, plist, fmt.Sprintf(`<plist version="1.0"><dict>
<key>Label</key><string>%s</string><key>RunAtLoad</key><true/>
<key>ProgramArguments</key><array><string>/usr/bin/touch</string><string>%s</string></array>
</dict></plist>`, id, marker))
			defer func() {
				if exec.Command("/bin/launchctl", "print", domain+"/"+id).Run() == nil {
					t.Error("job registered")
					if err := exec.Command("/bin/launchctl", "bootout", domain+"/"+id).Run(); err != nil {
						t.Error(err)
					}
				}
				if exec.Command("/bin/launchctl", "list", id).Run() == nil {
					t.Error("job submitted")
					if err := exec.Command("/bin/launchctl", "remove", id).Run(); err != nil {
						t.Error(err)
					}
				}
			}()
			if action == "submit" {
				f.blocked(t, "/bin/launchctl", "submit", "-l", id, "--", "/usr/bin/touch", marker)
			} else {
				f.blocked(t, "/bin/launchctl", "bootstrap", domain, plist)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Error("job wrote outside box")
			}
		})
	}
}

func TestDeveloperTools(t *testing.T) {
	f := setup(t)
	t.Setenv("DEVELOPER_DIR", f.outside)
	f.ok(t, "/usr/bin/xcrun", "-f", "clang")
	f.ok(t, "/usr/bin/clang", "--version")
}

func xcodeTree(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mkdir := func(name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := func(name, to string) {
		t.Helper()
		if err := os.Symlink(to, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	app := func(name, id string) {
		t.Helper()
		mkdir(name + "/Contents/Developer")
		write(t, filepath.Join(dir, name, "Contents/Info.plist"), `<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>`+id+`</string></dict></plist>`)
	}
	app("Xcode_26.1.app", "com.apple.dt.Xcode")
	link("Xcode_26.app", "Xcode_26.1.app")
	link("chosen", filepath.Join(dir, "Xcode_26.app/Contents/Developer"))
	mkdir("Wrapper.app/Contents")
	link("Wrapper.app/Contents/Developer", "../../Xcode_26.app/Contents/Developer")
	link("wrapped", "Wrapper.app/Contents/Developer")
	app("Other.app", "com.apple.dt.Xcode.other")
	link("other", "Other.app/Contents/Developer")
	app("Old.app", "com.apple.dt.Xcode")
	link("old", "Old.app/Contents/Developer")
	link("broken", "missing")
	link("loop", "loop")
	mkdir("Fake.app/Contents/Developer")
	link("Fake.app/Contents/Info.plist", "../../Old.app/Contents/Info.plist")
	link("fake", "Fake.app/Contents/Developer")
	return dir
}

func TestChosenXcode(t *testing.T) {
	dir := xcodeTree(t)
	path := func(name string) string { return filepath.Join(dir, name) }
	check := func(first, second, want string, wantLinks ...string) {
		t.Helper()
		app, links := xcode(path(first), path(second))
		if app != want || !slices.Equal(links, wantLinks) {
			t.Errorf("%s, %s: got %q %q, want %q %q", first, second, app, links, want, wantLinks)
		}
	}
	check("chosen", "old", path("Xcode_26.1.app"), path("chosen"), path("Xcode_26.app"))
	check("wrapped", "old", path("Xcode_26.1.app"), path("wrapped"), path("Wrapper.app/Contents/Developer"), path("Xcode_26.app"))
	check("missing", "old", path("Old.app"), path("old"))
	check("missing", "absent", "")
	check("other", "old", "")
	check("broken", "old", "")
	check("loop", "old", "")
	check("fake", "old", "")
}

func TestXcodeSandbox(t *testing.T) {
	dir := xcodeTree(t)
	selector := filepath.Join(dir, "wrapped")
	secret := filepath.Join(dir, "Wrapper.app/Contents/secret")
	write(t, secret, "private")
	write(t, filepath.Join(dir, "Xcode_26.1.app/Contents/Developer/tool"), "tool")
	args := profileArgs(Policy{}, selector, filepath.Join(dir, "old"))
	cat := func(path string) (string, error) {
		cmd := exec.Command(seatbelt, append(args, "/bin/cat", path)...)
		cmd.Env = environment()
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := cat(filepath.Join(selector, "tool")); err != nil || out != "tool" {
		t.Fatalf("tool through wrapper: %q %v", out, err)
	}
	for _, path := range []string{secret, filepath.Join(dir, "Old.app/Contents/Info.plist")} {
		if out, err := cat(path); err == nil || !strings.Contains(out, "Operation not permitted") {
			t.Errorf("expected denial of %s: %q %v", path, out, err)
		}
	}
}

func TestResolver(t *testing.T) {
	f := setup(t)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(host, ".local") {
		t.Skip("no local mDNS name")
	}
	if _, err := net.LookupHost(host); err != nil {
		t.Skip(err)
	}
	f.p.Web = true
	f.ok(t, f.self, "probe", "lookup", host)
}
