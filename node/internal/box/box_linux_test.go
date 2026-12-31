//go:build amd64 || arm64

package box

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestLinuxRestrictions(t *testing.T) {
	f := setup(t)
	if canIsolate() {
		if got := f.ok(t, f.self, "probe", "http"); got != "inside" {
			t.Error(got)
		}
		t.Log("private loopback reached")
	} else {
		t.Log("no user namespace; offline TCP disabled")
		f.blocked(t, f.self, "probe", "http")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	f.blocked(t, f.self, "probe", "tcp", l.Addr().String())
	f.blocked(t, "cat", fmt.Sprintf("/proc/%d/environ", os.Getpid()))
	if _, err := os.Stat("/etc/shadow"); err == nil {
		f.blocked(t, "cat", "/etc/shadow")
	}
	f.p.Web = true
	f.ok(t, f.self, "probe", "tcp", l.Addr().String())
	if got := f.ok(t, f.self, "probe", "http"); got != "inside" {
		t.Error(got)
	}
}

// A server keeps its projects in /opt, and their secrets.
func TestOptHasOnlyTools(t *testing.T) {
	f, tools := setup(t), optTools(os.Getenv("PATH"))
	secret := ""
	_ = filepath.WalkDir("/opt", func(path string, d os.DirEntry, err error) error {
		if secret != "" || err != nil || slices.ContainsFunc(tools, func(tool string) bool { return path == tool || strings.HasPrefix(path, tool+"/") }) {
			return filepath.SkipDir
		}
		if file, err := os.Open(path); err == nil {
			_ = file.Close()
			if d.Type().IsRegular() {
				secret = path
			}
		}
		return nil
	})
	if secret == "" {
		t.Skip("nothing in /opt")
	}
	f.blocked(t, "cat", secret)
}

// Run the syscall checks after exec, not on any of the parent's threads.
func TestSeccomp(t *testing.T) {
	if os.Args[len(os.Args)-1] != "boxed" {
		f := setup(t)
		network := "none"
		if canIsolate() {
			network = "private"
		}
		f.ok(t, f.self, "-test.run=^TestSeccomp$", "--", network, "boxed")
		return
	}
	for _, family := range []int{syscall.AF_UNIX, syscall.AF_INET, syscall.AF_INET6} {
		for _, kind := range []int{syscall.SOCK_STREAM, syscall.SOCK_DGRAM, syscall.SOCK_RAW} {
			fd, err := syscall.Socket(family, kind|syscall.SOCK_CLOEXEC, 0)
			if err == nil {
				syscall.Close(fd)
			}
			if family != syscall.AF_UNIX && kind == syscall.SOCK_STREAM && os.Args[len(os.Args)-2] == "private" {
				continue
			}
			if err != syscall.EPERM {
				t.Errorf("socket(%d,%d): %v", family, kind, err)
			}
		}
	}
	if err := syscall.Unshare(syscall.CLONE_NEWUSER); err != syscall.EPERM {
		t.Errorf("new user namespace: %v", err)
	}
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	syscall.Close(pair[0])
	syscall.Close(pair[1])
	if _, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0); err != syscall.EPERM {
		t.Errorf("datagram pair: %v", err)
	}
	for _, nr := range []uintptr{syscall.SYS_PTRACE, processVMRead, processVMWrite, bpf, syscall.SYS_MOUNT, syscall.SYS_UNSHARE, setns, syscall.SYS_KEYCTL, 425} {
		if _, _, e := syscall.Syscall6(nr, ^uintptr(0), 0, 0, 0, 0, 0); e != syscall.EPERM {
			t.Errorf("syscall %d: %v", nr, e)
		}
	}
}
