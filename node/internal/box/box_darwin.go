package box

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
(allow file-read* (literal "/") (literal "/etc") (literal "/tmp") (literal "/var") (literal "/private/var/select/sh")
  (literal "/private/var/select/developer_dir") (literal "/private/var/db/xcode_select_link"))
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
	var args []string
	var b strings.Builder
	b.WriteString(base)
	if p.Web {
		// getaddrinfo talks to this root-owned socket even for public DNS.
		// No general /var/run or Mach lookup grant is needed.
		b.WriteString(`(allow network-outbound (remote ip) (literal "/private/var/run/mDNSResponder"))
`)
	} else {
		// Seatbelt's localhost includes the Mac's own addresses on lo0.
		b.WriteString("(allow network-outbound (remote tcp \"localhost:*\"))\n")
	}
	// Paths are data, never source text in the Scheme profile.
	add := func(path string, write bool) {
		key := "P" + strconv.Itoa(len(args))
		args = append(args, "-D", key+"="+path)
		sub := `(subpath (param "` + key + `"))`
		fmt.Fprintf(&b, "(allow file-read* file-map-executable process-exec* %s)\n", sub)
		if write {
			fmt.Fprintf(&b, "(allow file-write* file-link %s)\n", sub)
		}
	}
	for _, path := range append(xcode("/private/var/select/developer_dir", "/private/var/db/xcode_select_link"), p.Read...) {
		add(path, false)
	}
	for _, path := range p.Write {
		add(path, true)
	}
	b.WriteString(helpers)
	return append(args, "-p", b.String(), "--")
}

// xcode is the Xcode that xcode-select chose, when it is not the usual one.
// Only root writes these links; anything that is no Xcode is left out.
func xcode(links ...string) (out []string) {
	for _, link := range links {
		dir, err := os.Readlink(link)
		if err != nil {
			continue
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		for _, dir := range []string{dir, real} { // the link may name a link
			app, ok := strings.CutSuffix(filepath.Clean(dir), ".app/Contents/Developer")
			if ok && filepath.IsAbs(app) && !slices.Contains(out, app+".app") {
				out = append(out, app+".app")
			}
		}
	}
	return out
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
