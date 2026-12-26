package box

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

const seatbelt = "/usr/bin/sandbox-exec"

// Start closed, including Mach services, task ports, Apple events and job
// creation. In particular, never import a desktop application's defaults.
const base = `(version 1)
(deny default)
(deny file-link)
(allow process-fork)
(allow signal (target same-sandbox))
(allow process-info* (target self))
(allow sysctl-read)
(deny sysctl-read (sysctl-name-prefix "kern.proc") (sysctl-name-prefix "kern.file"))
(allow file-read-metadata (vnode-type DIRECTORY))
(allow file-read* (literal "/") (literal "/etc") (literal "/tmp") (literal "/var") (literal "/private/var/select/sh"))
(allow file-read* file-map-executable process-exec*
  (subpath "/bin") (subpath "/sbin") (subpath "/usr") (subpath "/opt")
  (subpath "/nix") (subpath "/System") (literal "/Library/Preferences/com.apple.dt.Xcode.plist")
  (subpath "/Library/Apple") (subpath "/Library/Developer") (subpath "/Library/Frameworks")
  (subpath "/private/etc") (subpath "/Applications/Xcode.app"))
(deny file-read* file-map-executable process-exec* (subpath "/System/Volumes")
  (subpath "/private/etc/ssh") (subpath "/opt/homebrew/var") (subpath "/usr/local/var"))
(allow file-read* file-write-data (literal "/dev/null") (literal "/dev/zero"))
(allow file-read* (literal "/dev/random") (literal "/dev/urandom"))
(allow network-bind network-inbound (local tcp "localhost:*"))
`

// Check the vnode, not a list of known helper paths. This also covers
// hard links and new set-id programs installed after the profile was built.
const helpers = `(deny file-write-setugid)
(deny process-exec* (literal "/bin/launchctl") (literal "/usr/bin/open")
  (literal "/usr/bin/osascript") (literal "/usr/bin/security"))
(deny process-exec* (file-mode #o4000) (file-mode #o2000))
`

func sandboxArgs(p Policy) []string {
	return profileArgs(p, "/private/var/select/developer_dir", "/private/var/db/xcode_select_link")
}

func profileArgs(p Policy, selectors ...string) []string {
	var args []string
	var b strings.Builder
	b.WriteString(base)
	if p.Web {
		// getaddrinfo talks to this root-owned socket even for public DNS.
		// Go checks certificates through trustd, system curl and Python through TrustEvaluationAgent.
		b.WriteString(`(allow network-outbound (remote ip) (literal "/private/var/run/mDNSResponder"))
(allow mach-lookup (global-name "com.apple.trustd.agent") (global-name "com.apple.TrustEvaluationAgent"))
`)
	} else {
		// Seatbelt's localhost includes the Mac's own addresses on lo0.
		b.WriteString("(allow network-outbound (remote tcp \"localhost:*\"))\n")
	}
	// Paths are data, never source text in the Scheme profile.
	param := func(path string) string {
		key := "P" + strconv.Itoa(len(args))
		args = append(args, "-D", key+"="+path)
		return `(param "` + key + `")`
	}
	add := func(path string, write bool) {
		sub := `(subpath ` + param(path) + `)`
		fmt.Fprintf(&b, "(allow file-read* file-map-executable process-exec* %s)\n", sub)
		if write {
			fmt.Fprintf(&b, "(allow file-write* file-link %s)\n", sub)
		}
	}
	app, links := xcode(selectors...)
	// Following a link needs only its metadata, not access to its parent app.
	for _, link := range links {
		fmt.Fprintf(&b, "(allow file-read-metadata (require-all (vnode-type SYMLINK) (literal %s)))\n", param(link))
	}
	if app != "" {
		add(app, false)
	}
	for _, path := range p.Read {
		add(path, false)
	}
	for _, path := range p.Write {
		add(path, true)
	}
	b.WriteString(helpers)
	return append(args, "-p", b.String(), "--")
}

// Only a missing selector lets the older one take effect. A broken link
// must not revive a stale selection.
func xcode(selectors ...string) (string, []string) {
	for _, selector := range selectors {
		info, err := os.Lstat(selector)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || info.Mode()&os.ModeSymlink == 0 || !filepath.IsAbs(selector) {
			break
		}
		dir, links := developerDir(selector)
		if dir == "/Library/Developer/CommandLineTools" {
			return "", links // The base profile already covers the tools.
		}
		app, ok := strings.CutSuffix(dir, "/Contents/Developer")
		if ok && strings.HasSuffix(app, ".app") && isXcode(app) {
			return app, links
		}
		break
	}
	return "", nil
}

// Check the bundle's own plist, not a link to another app's identity.
// This identifies the bundle but does not verify its signature.
func isXcode(app string) bool {
	plist := filepath.Join(app, "Contents/Info.plist")
	info, err := os.Lstat(plist)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	id, err := exec.Command("/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", "-expect", "string", "-n", plist).Output()
	return err == nil && string(id) == "com.apple.dt.Xcode"
}

// EvalSymlinks would lose the names Seatbelt needs to let xcrun follow
// each link. Resolve one component at a time, including relative targets.
func developerDir(path string) (string, []string) {
	var links []string
	dir := "/"
	for path != "" {
		name, rest, _ := strings.Cut(path, "/")
		next := filepath.Join(dir, name)
		info, err := os.Lstat(next)
		if err != nil || !utf8.ValidString(next) {
			return "", nil
		}
		if info.IsDir() {
			dir, path = next, rest
			continue
		}
		target, err := os.Readlink(next)
		if err != nil || len(links) >= 32 { // Darwin's symlink limit.
			return "", nil
		}
		links = append(links, next)
		if filepath.IsAbs(target) {
			dir = "/"
		}
		path = target + "/" + rest
	}
	return dir, links
}

var probe = sync.OnceValue(func() error {
	return preflight(sandboxArgs(Policy{}))
})

func check(bool) error { return probe() }

// sandbox-exec has no compile-only mode. Check the actual policy before
// replacing ourselves, so invalid profiles get our setup failure status.
func preflight(args []string) error {
	cmd := exec.Command(seatbelt, append(args, "/usr/bin/true")...)
	cmd.Env = environment()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("macOS sandbox unavailable: %w: %s", err, out)
	}
	return nil
}

func confine(p Policy, argv, env []string) error {
	args := sandboxArgs(p)
	if err := preflight(args); err != nil {
		return err
	}
	// /dev/fd includes descriptors above a subsequently lowered rlimit.
	// Read names only: statting a transient descriptor can fail with EBADF.
	dir, err := os.Open("/dev/fd")
	if err != nil {
		return err
	}
	fds, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return err
	}
	for _, f := range fds {
		n, err := strconv.Atoi(f)
		if err != nil {
			return err
		}
		if n > 2 {
			_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(n), syscall.F_SETFD, syscall.FD_CLOEXEC)
			if errno != 0 && errno != syscall.EBADF {
				return errno
			}
		}
	}
	return syscall.Exec(seatbelt, append(append([]string{seatbelt}, args...), argv...), env)
}

func prepare(*exec.Cmd, bool) {}
