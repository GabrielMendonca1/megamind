//go:build amd64 || arm64

package box

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	createRuleset = 444
	addRule       = 445
	restrictSelf  = 446
	closeRange    = 436
	openat2       = 437
)

func check(bool) error {
	v, _, errno := syscall.Syscall(createRuleset, 0, 0, 1)
	if errno != 0 {
		return fmt.Errorf("Landlock unavailable (requires Linux with Landlock enabled and allowed by the container): %w", errno)
	}
	if v < 6 {
		return fmt.Errorf("file and signal isolation require Landlock ABI 6, found %d", v)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_PRCTL, 21 /* PR_GET_SECCOMP */, 0, 0); e != 0 {
		return fmt.Errorf("box requires seccomp: %w", e)
	}
	return nil
}

// A port-only Landlock rule would also permit remote hosts on that port.
// If user namespaces are disabled, keep the box usable but deny all TCP.
func userNS() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getuid(), HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getgid(), HostID: os.Getgid(), Size: 1}},
		AmbientCaps: []uintptr{12, 21}, // NET_ADMIN and SYS_ADMIN only in the new user namespace
	}
}

// Ubuntu lets anyone make a user namespace, but its AppArmor profile there
// hides "/", which landlock lists. So try that, not only whether it starts.
var canIsolate = sync.OnceValue(func() bool {
	c := exec.Command("/bin/ls", "/")
	c.SysProcAttr = userNS()
	c.Env = environment()
	return c.Run() == nil // lint:lostreason any failure means no isolation here
})

func prepare(c *exec.Cmd, web bool) {
	if !web && canIsolate() {
		c.SysProcAttr = userNS()
	}
}

// Never trust a flag from the caller: only open TCP if this thread actually
// created a fresh network namespace and brought up its own loopback device.
func loopback() bool {
	if syscall.Unshare(syscall.CLONE_NEWNET) != nil {
		return false
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer syscall.Close(fd)
	var req [40]byte // struct ifreq
	copy(req[:], "lo")
	req[16] = syscall.IFF_UP
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCSIFFLAGS, uintptr(unsafe.Pointer(&req)))
	return e == 0
}

func confine(p Policy, argv, env []string) error {
	// Landlock and seccomp apply to this thread. Never put it back into
	// the Go thread pool, even on the failure path to os.Exit(126).
	runtime.LockOSThread()
	if err := check(p.Web); err != nil {
		return err
	}
	if _, _, e := syscall.Syscall(closeRange, 3, 0xffffffff, 4 /* CLOSE_RANGE_CLOEXEC */); e != 0 {
		return fmt.Errorf("close_range: %w", e)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_PRCTL, 38 /* PR_SET_NO_NEW_PRIVS */, 1, 0); e != 0 {
		return fmt.Errorf("no_new_privs: %w", e)
	}
	tcp := p.Web || loopback()
	// Drop all capabilities, including ambient ones, before executing user code.
	header := [2]uint32{0x20080522, 0}
	var caps [6]uint32
	if _, _, e := syscall.Syscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(&caps)), 0); e != 0 {
		return e
	}
	syscall.Umask(0077)
	if err := landlock(p, tcp); err != nil {
		return err
	}
	if err := seccomp(tcp, p.Web); err != nil {
		return err
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, argv, env)
}

func landlock(p Policy, tcp bool) error {
	const (
		execute  = 1
		write    = 2
		read     = 4
		list     = 8
		devices  = 0x840 // MAKE_CHAR | MAKE_BLOCK
		truncate = 0x4000
		ioctlDev = 0x8000
	)
	attr := struct{ fs, net, scoped uint64 }{fs: 2*ioctlDev - 1, scoped: 3} // abstract sockets and signals
	if !tcp {
		attr.net = 3
	}
	fd, _, errno := syscall.Syscall(createRuleset, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("create Landlock ruleset: %w", errno)
	}
	defer syscall.Close(int(fd))
	allow := func(path string, rights uint64) error {
		// These paths were already resolved. Don't follow a substitution
		// between validating the path and pinning the rule's inode.
		name, err := syscall.BytePtrFromString(path)
		if err != nil {
			return err
		}
		how := struct{ flags, mode, resolve uint64 }{flags: 0x200000, resolve: 4} // O_PATH, NO_SYMLINKS
		file, _, e := syscall.Syscall6(openat2, ^uintptr(99), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how), 0, 0)
		if e != 0 {
			return fmt.Errorf("pin %s: %w", path, e)
		}
		defer syscall.Close(int(file))
		var st syscall.Stat_t
		if err := syscall.Fstat(int(file), &st); err != nil {
			return err
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			rights &= execute | read | write | truncate | ioctlDev
		}
		rule := struct {
			access uint64
			parent int32
		}{rights & attr.fs, int32(file)}
		if _, _, e := syscall.Syscall6(addRule, fd, 1 /* PATH_BENEATH */, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); e != 0 {
			return fmt.Errorf("Landlock rule for %s: %w", path, e)
		}
		return nil
	}

	// New mounts at / must not silently become readable. Merged-/usr
	// symlinks need no rule; Landlock checks their targets. No procfs
	// grant: /proc/self/exe readlink still works, as do stat/readlink on
	// other processes. Opening their environ, cmdline or mem does not.
	root, err := os.ReadDir("/")
	if err != nil {
		return err
	}
	for _, ent := range root {
		if !ent.IsDir() {
			continue
		}
		switch ent.Name() {
		case "usr", "bin", "sbin", "lib", "lib32", "lib64", "libx32", "nix":
			if err := allow("/"+ent.Name(), execute|read|list); err != nil {
				return err
			}
		}
	}
	for _, path := range optTools(os.Getenv("PATH")) {
		if err := allow(path, execute|read|list); err != nil {
			return err
		}
	}
	// A symlink into /run is common on systems using systemd-resolved.
	if p.Web {
		if path, err := filepath.EvalSymlinks("/etc/resolv.conf"); err == nil && strings.HasPrefix(path, "/run/") {
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				if err := allow(path, read); err != nil {
					return err
				}
			}
		}
	}
	for _, name := range []string{"ld.so.cache", "passwd", "group", "nsswitch.conf", "hosts", "host.conf", "resolv.conf", "gai.conf", "localtime", "ssl/openssl.cnf", "ssl/certs", "pki/tls/certs", "alternatives"} {
		path := "/etc/" + name
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink == 0 {
			if err := allow(path, read|list); err != nil {
				return err
			}
		}
	}
	for _, name := range []string{"null", "zero", "urandom", "random", "full"} {
		path := "/dev/" + name
		info, err := os.Lstat(path)
		if os.IsNotExist(err) || (err == nil && info.Mode()&os.ModeSymlink != 0) {
			continue
		}
		if err != nil {
			return err
		}
		if err := allow(path, read|write|list); err != nil {
			return err
		}
	}
	for _, path := range p.Read {
		if err := allow(path, execute|read|list); err != nil {
			return err
		}
	}
	for _, path := range p.Write {
		if err := allow(path, attr.fs&^(devices|ioctlDev)); err != nil {
			return err
		}
	}
	if _, _, e := syscall.Syscall(restrictSelf, fd, 0, 0); e != 0 {
		return fmt.Errorf("enforce Landlock: %w", e)
	}
	return nil
}

// optTools are the tools in /opt that PATH names, /opt/go for /opt/go/bin. The
// rest of /opt is no tool: servers keep projects there, with their secrets.
func optTools(path string) (tools []string) {
	for _, dir := range filepath.SplitList(path) {
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil || !strings.HasPrefix(dir, "/opt/") {
			continue
		}
		if tool := filepath.Dir(dir); filepath.Base(dir) == "bin" && tool != "/opt" {
			dir = tool
		}
		tools = append(tools, dir)
	}
	return tools
}

// Classic BPF over seccomp_data: nr at 0, arch at 4, low argument words
// at 16 and 24 on both little-endian targets. Each block either returns
// a verdict or skips forward with the syscall number still loaded.
func seccomp(tcp, web bool) error {
	const (
		load, equal, bits, mask, ret = 0x20, 0x15, 0x45, 0x54, 6
		pass                         = 0x7fff0000
		fail                         = 0x50000 | uint32(syscall.EPERM)
	)
	var code []syscall.SockFilter
	emit := func(op uint16, k uint32, yes, no uint8) {
		code = append(code, syscall.SockFilter{Code: op, K: k, Jt: yes, Jf: no})
	}
	emit(load, 4, 0, 0)
	emit(equal, auditArch, 1, 0)
	emit(ret, 0x80000000, 0, 0) // KILL_PROCESS
	emit(load, 0, 0, 0)
	emit(bits, 0x40000000, 0, 1) // x32
	emit(ret, fail, 0, 0)
	// Landlock doesn't mediate chmod, which git init requires. Block
	// other path-based attribute writes and unrelated IPC mechanisms.
	deny := []uint32{syscall.SYS_PTRACE, processVMRead, processVMWrite, syscall.SYS_PERF_EVENT_OPEN,
		syscall.SYS_KEYCTL, syscall.SYS_ADD_KEY, syscall.SYS_REQUEST_KEY, bpf, userfaultfd,
		syscall.SYS_MOUNT, syscall.SYS_UMOUNT2, syscall.SYS_CHROOT, syscall.SYS_PIVOT_ROOT,
		syscall.SYS_UNSHARE, setns, openByHandle, 425 /* io_uring_setup */, 438, /* pidfd_getfd */
		428, 429, 430, 431, 432, 433, 442, // new mount API
		syscall.SYS_SHMAT, syscall.SYS_SHMCTL, syscall.SYS_MSGCTL, syscall.SYS_MSGRCV, syscall.SYS_MSGSND,
		syscall.SYS_SEMCTL, syscall.SYS_SEMOP, syscall.SYS_SEMTIMEDOP, syscall.SYS_MQ_OPEN, syscall.SYS_MQ_UNLINK,
		syscall.SYS_IOPRIO_SET, syscall.SYS_SETPRIORITY, syscall.SYS_SCHED_SETAFFINITY, syscall.SYS_SCHED_SETPARAM,
		syscall.SYS_SCHED_SETSCHEDULER, schedSetAttr, kcmp, syscall.SYS_GET_ROBUST_LIST, 440, 448, // process_madvise, process_mrelease
		syscall.SYS_FCHMOD, syscall.SYS_INOTIFY_ADD_WATCH, syscall.SYS_FCHOWNAT, syscall.SYS_FCHOWN,
		syscall.SYS_SETXATTR, syscall.SYS_LSETXATTR, syscall.SYS_REMOVEXATTR, syscall.SYS_LREMOVEXATTR,
		syscall.SYS_FSETXATTR, syscall.SYS_FREMOVEXATTR, syscall.SYS_GETXATTR, syscall.SYS_LGETXATTR,
		463, 464, 465, 466} // *xattrat
	// Git init probes filemode and local clone preserves object timestamps.
	// Neither is mediated by Landlock. Acknowledge without changing any inode.
	emit(equal, syscall.SYS_UTIMENSAT, 0, 4)
	emit(load, 32, 0, 0) // times pointer (NULL for touch)
	emit(equal, 0, 0, 1)
	emit(ret, fail, 0, 0)
	emit(ret, 0x50000, 0, 0)
	for _, nr := range chmodCalls {
		emit(equal, nr, 0, 1)
		emit(ret, 0x50000, 0, 0)
	}
	deny = append(deny, legacy...)
	for _, nr := range deny {
		emit(equal, nr, 0, 1)
		emit(ret, fail, 0, 0)
	}
	// prlimit can inspect or lower another process's limits. libc uses PID 0.
	emit(equal, syscall.SYS_PRLIMIT64, 0, 4)
	emit(load, 16, 0, 0)
	emit(equal, 0, 1, 0)
	emit(ret, fail, 0, 0)
	emit(ret, pass, 0, 0)
	// clone3 hides flags behind a pointer. Request libc's clone fallback.
	emit(equal, 435, 0, 1)
	emit(ret, 0x50000|uint32(syscall.ENOSYS), 0, 0)
	emit(equal, syscall.SYS_CLONE, 0, 4)
	emit(load, 16, 0, 0)
	emit(bits, syscall.CLONE_NEWUSER, 0, 1)
	emit(ret, fail, 0, 0)
	emit(ret, pass, 0, 0)
	// Permit connected stream pairs for runtimes, not datagram pairs
	// which could sendto a pathname socket outside the box.
	emit(equal, syscall.SYS_SOCKETPAIR, 0, 5)
	emit(load, 24, 0, 0)
	emit(mask, 15, 0, 0)
	emit(equal, syscall.SOCK_STREAM, 1, 0)
	emit(ret, fail, 0, 0)
	emit(ret, pass, 0, 0)
	emit(equal, syscall.SYS_SOCKET, 1, 0)
	emit(ret, pass, 0, 0)
	if tcp {
		emit(load, 16, 0, 0)
		emit(equal, syscall.AF_INET, 2, 0)
		emit(equal, syscall.AF_INET6, 1, 0)
		emit(ret, fail, 0, 0)
		emit(load, 24, 0, 0)
		emit(mask, 15, 0, 0)
		emit(equal, syscall.SOCK_STREAM, 0, 1)
		emit(ret, pass, 0, 0)
		if web {
			emit(equal, syscall.SOCK_DGRAM, 0, 1)
			emit(ret, pass, 0, 0)
		}
	}
	emit(ret, fail, 0, 0)
	prog := syscall.SockFprog{Len: uint16(len(code)), Filter: &code[0]}
	if _, _, e := syscall.Syscall(syscall.SYS_PRCTL, 22 /* PR_SET_SECCOMP */, 2, uintptr(unsafe.Pointer(&prog))); e != 0 {
		return fmt.Errorf("enforce seccomp: %w", e)
	}
	return nil
}
