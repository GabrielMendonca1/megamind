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

func TestMacServices(t *testing.T) {
	f := setup(t)
	for _, argv := range [][]string{
		{"/usr/bin/osascript", "-e", `tell application "Terminal" to do script "true"`},
		{"/usr/bin/open", f.work},
		{"/usr/bin/security", "find-generic-password", "-s", "box.nonexistent.test"},
		{"/usr/bin/security", "list-keychains"},
		{"/usr/bin/pbpaste"},
		{"/usr/bin/crontab", "-l"},
		{"/usr/bin/at", "-l"},
		{"/usr/bin/sudo", "-V"},
		{"/bin/ps", "-p", strconv.Itoa(os.Getpid())},
	} {
		f.blocked(t, argv...)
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
	f.ok(t, "/usr/bin/xcrun", "-f", "clang")
	f.ok(t, "/usr/bin/clang", "--version")
}

func TestChosenXcode(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := func(name, to string) string {
		t.Helper()
		if err := os.Symlink(to, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, name)
	}
	real := filepath.Join(dir, "Xcode_26.1.app")
	if err := os.MkdirAll(filepath.Join(real, "Contents/Developer"), 0o700); err != nil {
		t.Fatal(err)
	}
	short := link("Xcode_26.app", real)
	chosen := link("chosen", filepath.Join(short, "Contents/Developer"))
	if got := xcode(filepath.Join(dir, "none"), chosen, link("home", dir)); !slices.Equal(got, []string{short, real}) {
		t.Fatal(got)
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
