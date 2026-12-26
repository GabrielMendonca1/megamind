package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "box":
			os.Exit(Main(os.Args[2:]))
		case "probe":
			if err := probeCommand(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func probeCommand(args []string) error {
	switch args[0] {
	case "http":
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "inside")
		}))
		defer s.Close()
		res, err := http.Get(s.URL)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		_, err = io.Copy(os.Stdout, res.Body)
		return err
	case "https":
		client := http.Client{Timeout: 10 * time.Second}
		res, err := client.Head(args[1])
		if err != nil {
			return err
		}
		return res.Body.Close()
	case "tcp", "unix":
		c, err := net.DialTimeout(args[0], args[1], 3*time.Second)
		if err != nil {
			return err
		}
		return c.Close()
	case "lookup":
		_, err := net.LookupHost(args[1])
		return err
	case "kill":
		pid, err := strconv.Atoi(args[1])
		if err != nil {
			return err
		}
		p, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		return p.Kill()
	}
	return errors.New("unknown probe")
}

type fixture struct {
	self, work, outside string
	p                   Policy
}

func TestUnavailable(t *testing.T) {
	err := Supported()
	if err == nil {
		return
	}
	t.Log(err)
	self, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	w := t.TempDir()
	p := Policy{Write: []string{w}, Home: w, Tmp: w}
	if _, err := Command(t.Context(), self, p, w, "true"); err == nil {
		t.Fatal("accepted unsupported policy")
	}
	data, _ := json.Marshal(p)
	c := exec.Command(self, "box", string(data), w, "--", "true")
	out, e := c.CombinedOutput()
	if e == nil || c.ProcessState.ExitCode() != 126 || !strings.Contains(string(out), err.Error()) {
		t.Fatalf("expected setup refusal: %v %s", e, out)
	}
	t.Logf("refused with exit 126: %s", out)
}

func setup(t *testing.T) fixture {
	t.Helper()
	if err := Supported(); err != nil {
		if runtime.GOOS == "darwin" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	w, outside := filepath.Join(root, `work "(allow default)`), filepath.Join(root, "sibling")
	for _, path := range []string{w, outside} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return fixture{self, w, outside, Policy{Read: []string{self}, Write: []string{w}, Home: w, Tmp: w}}
}

func (f fixture) command(t *testing.T, argv ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	c, err := Command(ctx, f.self, f.p, f.work, argv...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f fixture) ok(t *testing.T, argv ...string) string {
	t.Helper()
	out, err := f.command(t, argv...).CombinedOutput()
	if err != nil {
		t.Fatalf("%q: %v\n%s", argv, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f fixture) blocked(t *testing.T, argv ...string) {
	t.Helper()
	cmd := f.command(t, argv...)
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() == 126 {
		t.Errorf("expected denial of %q, got %v", argv, err)
	}
}

func write(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPolicy(t *testing.T) {
	f := setup(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(f.outside, "alias")
	if err := os.Symlink(f.work, alias); err != nil {
		t.Fatal(err)
	}
	f.p.Home = alias
	f.ok(t, "sh", "-ec", `test "$HOME" = "$TMPDIR"; test "$HOME" = "$PWD"`)
	alias = filepath.Join(f.outside, "tohome")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"relative", "/", home, alias, f.work + "/.", f.work + "/missing"} {
		p := f.p
		p.Read = []string{path}
		if _, err := Command(t.Context(), f.self, p, f.work, "true"); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
	f.p.Tmp = f.outside
	data, _ := json.Marshal(f.p)
	for _, input := range []string{string(data), "{", `{"Webb":true}`} {
		c := exec.Command(f.self, "box", input, f.work, "--", "true")
		if out, err := c.CombinedOutput(); err == nil || c.ProcessState.ExitCode() != 126 || len(out) == 0 {
			t.Fatalf("invalid policy: %v, %s", err, out)
		}
	}
}

func TestFiles(t *testing.T) {
	f := setup(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	marker, err := os.CreateTemp(home, ".box-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(marker.Name())
	marker.Close()
	secret := filepath.Join(f.outside, "secret")
	write(t, secret, "secret")
	if err := os.Symlink(f.outside, filepath.Join(f.work, "out")); err != nil {
		t.Fatal(err)
	}
	f.ok(t, "sh", "-ec", `echo test > a; test "$(cat a)" = test; test -d ..`)
	for _, path := range []string{home, filepath.Join(home, ".ssh"), filepath.Join(home, ".agent"), filepath.Join(home, ".config"), filepath.Dir(f.work), f.outside} {
		f.blocked(t, "ls", path)
	}
	for _, path := range []string{secret, marker.Name(), "out/secret"} {
		f.blocked(t, "cat", path)
		f.blocked(t, "sh", "-c", `echo bad > "$1"`, "sh", path)
	}
	if runtime.GOOS == "darwin" {
		f.blocked(t, "cat", filepath.Join("/System/Volumes/Data", marker.Name()))
	}
	f.blocked(t, "touch", "out/bad")
	f.blocked(t, "ln", secret, "loot")
	f.blocked(t, "ln", "a", filepath.Join(f.outside, "link"))
	f.blocked(t, "mv", "a", filepath.Join(f.outside, "moved"))
	f.p.Read = append(f.p.Read, secret)
	if got := f.ok(t, "cat", secret); got != "secret" {
		t.Errorf("secret changed: %q", got)
	}
	f.blocked(t, "sh", "-c", `echo bad > "$1"`, "sh", secret)
	f.blocked(t, "ln", secret, "writable")
	// Linux can emulate a successful chmod but must not change the inode.
	_ = f.command(t, "chmod", "777", secret).Run()
	if st, err := os.Stat(secret); err != nil || st.Mode().Perm() != 0600 {
		t.Errorf("mode changed outside Write: %v %v", st, err)
	}
}

func TestParallelBoxes(t *testing.T) {
	f := setup(t)
	for range 8 {
		t.Run("worker", func(t *testing.T) {
			t.Parallel()
			for range 8 {
				f.ok(t, "/bin/sh", "-c", "true")
			}
		})
	}
}

func TestEnvironment(t *testing.T) {
	f := setup(t)
	t.Setenv("MEGAMIND_TEST", "parent-secret")
	t.Setenv("LC_BOX", "kept")
	c := f.command(t, "env")
	c.Env = append(c.Env, "TOKEN=child-secret", "SSH_AUTH_SOCK=sock", "NODE_OPTIONS=options", "LD_BOX=var", "DYLD_BOX=var")
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "PATH", "LANG", "TERM", "USER", "LOGNAME", "SHELL", "TZ", "HOME", "TMPDIR", "GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT":
		default:
			if !strings.HasPrefix(name, "LC_") {
				t.Errorf("unexpected variable %q", name)
			}
		}
	}
	f.ok(t, "sh", "-ec", `test "$LC_BOX:$GIT_CONFIG_NOSYSTEM:$GIT_TERMINAL_PROMPT" = kept:1:0`)
	file, err := os.Open(f.self)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	c = f.command(t, "sh", "-c", `! ( : <&3 ) 2>/dev/null && ! ( : <&9 ) 2>/dev/null`)
	for range 7 { // descriptors 3 through 9
		c.ExtraFiles = append(c.ExtraFiles, file)
	}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("inherited fd 3 or 9: %v %s", err, out)
	}
	if err := f.command(t, "sh", "-c", "exit 41").Run(); err == nil || err.(*exec.ExitError).ExitCode() != 41 {
		t.Fatalf("exit status: %v", err)
	}
}

func TestGit(t *testing.T) {
	f := setup(t)
	f.p.Write = append(f.p.Write, f.outside)
	f.ok(t, "sh", "-ec", `git init "$1"; cd "$1"; echo ok > file; git add file; git -c user.name=box -c user.email=box@example.invalid commit -m test`, "sh", f.outside)
	f.p.Write = f.p.Write[:1]
	f.p.Read = append(f.p.Read, f.outside)
	f.ok(t, "sh", "-ec", `git clone "$1" plain
 git clone --shared "$1" clone
 test "$(cat clone/file)" = ok
 git -C clone bundle create ../test.bundle --all
 git -C clone bundle verify ../test.bundle`, "sh", f.outside)
}

func TestShell(t *testing.T) {
	f := setup(t)
	f.ok(t, "bash", "-ec", `echo hello | tr a-z A-Z > result & pid=$!; wait "$pid"; test "$(cat result)" = HELLO`)
}

func TestNpm(t *testing.T) {
	f := setup(t)
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip(err)
	}
	write(t, filepath.Join(f.work, "package.json"), `{"scripts":{"test":"node -e 'console.log(42)'"}}`)
	if got := f.ok(t, "npm", "--offline", "--silent", "test"); got != "42" {
		t.Error(got)
	}
}

func TestTools(t *testing.T) {
	for _, argv := range [][]string{{"node", "-e", `console.log("hello")`}, {"python3", "-c", `print("hello")`}, {"go", "version"}} {
		t.Run(argv[0], func(t *testing.T) {
			f := setup(t)
			if _, err := exec.LookPath(argv[0]); err != nil {
				t.Skip(err)
			}
			if argv[0] == "go" {
				if root := runtime.GOROOT(); root != "" {
					if _, err := os.Stat(filepath.Join(root, "bin/go")); err == nil {
						f.p.Read = append(f.p.Read, root)
						t.Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
					}
				}
				toolchain := "GOTOOLCHAIN=" + os.Getenv("GOTOOLCHAIN")
				f.ok(t, "env", toolchain, "go", "version")
				write(t, filepath.Join(f.work, "hello.go"), `package main; import "fmt"; func main() { fmt.Println("hello") }`)
				f.ok(t, "env", toolchain, "go", "build", "-o", "hello", "hello.go")
				argv = []string{"./hello"}
			}
			if out := f.ok(t, argv...); out != "hello" {
				t.Errorf("unexpected output: %q", out)
			}
		})
	}
}

func TestUnixSocket(t *testing.T) {
	f := setup(t)
	// Keep below sockaddr_un's small path limit even on macOS.
	dir, err := os.MkdirTemp("/tmp", "box-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	path := filepath.Join(dir, "sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.Symlink(path, filepath.Join(f.work, "link")); err != nil {
		t.Fatal(err)
	}
	for _, web := range []bool{false, true} {
		f.p.Web = web
		f.blocked(t, f.self, "probe", "unix", path)
		f.blocked(t, f.self, "probe", "unix", "link")
	}
	if runtime.GOOS == "darwin" {
		f.p.Write = append(f.p.Write, dir)
		f.blocked(t, f.self, "probe", "unix", path)
	}
}

func TestNetwork(t *testing.T) {
	f := setup(t)
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.To4() == nil || !n.IP.IsGlobalUnicast() {
			continue
		}
		l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: n.IP})
		if err != nil {
			continue
		}
		defer l.Close()
		// Seatbelt considers addresses routed over lo0 local, including
		// this Mac's own interface addresses. Test an off-host address too.
		if runtime.GOOS != "darwin" {
			f.blocked(t, f.self, "probe", "tcp", l.Addr().String())
		} else if err := f.command(t, f.self, "probe", "tcp", l.Addr().String()).Run(); err == nil {
			t.Log("Seatbelt localhost reached this Mac's own interface IP")
		}
		f.p.Web = true
		f.ok(t, f.self, "probe", "tcp", l.Addr().String())
		return
	}
	t.Skip("no non-loopback IPv4 address")
}

func TestSignal(t *testing.T) {
	f := setup(t)
	victim := exec.Command("sleep", "30")
	if err := victim.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { victim.Process.Kill(); victim.Wait() }()
	f.blocked(t, f.self, "probe", "kill", strconv.Itoa(victim.Process.Pid))
}
