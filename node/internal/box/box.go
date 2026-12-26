// Package box confines a command and its descendants. Callers must trust the
// policy roots (including their ancestors), the system tools and fds 0–2.
package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// Policy grants access to existing absolute paths. Use dedicated, private
// directories, not trees shared with an unsandboxed shell or login session.
type Policy struct {
	Read  []string // extra files or subtrees
	Write []string // readable and writable directories
	Home  string   // HOME, listed in Write
	Tmp   string   // TMPDIR, listed in Write
	Web   bool     // otherwise only loopback TCP where enforceable
}

// Supported checks the more restrictive, offline policy.
func Supported() error { return check(false) }

// Command starts self rather than the target so that restrictions are applied
// only in the child. Main checks the paths again just before exec.
func Command(ctx context.Context, self string, p Policy, dir string, argv ...string) (*exec.Cmd, error) {
	if self == "" || len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("box: missing executable")
	}
	if err := check(p.Web); err != nil {
		return nil, err
	}
	p, dir, _, err := validate(p, dir)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, self, append([]string{"box", string(data), dir, "--"}, argv...)...)
	prepare(cmd, p.Web)
	// Keep the real HOME only for the trusted re-exec's toolchain lookup.
	cmd.Env = append(environment(), "HOME="+os.Getenv("HOME"))
	return cmd, nil
}

// Main handles the arguments after "box". The caller must exit with its result.
func Main(args []string) int {
	if err := run(args); err != nil {
		fmt.Fprintln(os.Stderr, "box:", err)
	}
	return 126
}

func run(args []string) error {
	if len(args) < 4 || args[2] != "--" || args[3] == "" || !utf8.ValidString(args[0]) {
		return errors.New("usage: mm box <policy json> <dir> -- command [args...]")
	}
	var p Policy
	d := json.NewDecoder(strings.NewReader(args[0]))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return err
	}
	if strings.TrimSpace(args[0][d.InputOffset():]) != "" {
		return errors.New("trailing data after box policy")
	}
	p, dir, home, err := validate(p, args[1])
	if err != nil {
		return err
	}
	// Don't follow a toolchain symlink into an unrelated private directory.
	for _, name := range strings.Fields(`.nvm/versions/node .bun/bin .cargo/bin .rustup/toolchains .pyenv/versions .rbenv/versions .asdf/installs .volta/tools
		.deno/bin .local/share/mise/installs .local/bin go/bin sdk .local/share/agent/node`) {
		path := filepath.Join(home, name)
		if real, err := filepath.EvalSymlinks(path); err == nil && real == path {
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				p.Read = append(p.Read, path)
			}
		}
	}
	if err := os.Chdir(dir); err != nil {
		return err
	}
	env := append(environment(), "HOME="+p.Home, "TMPDIR="+p.Tmp,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	return confine(p, args[3:], env)
}

func environment() []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "PATH", "LANG", "TERM", "USER", "LOGNAME", "SHELL", "TZ":
			env = append(env, kv)
		default:
			if strings.HasPrefix(key, "LC_") {
				env = append(env, kv)
			}
		}
	}
	return env
}

func validate(p Policy, dir string) (Policy, string, string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return p, "", "", err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil || !filepath.IsAbs(home) || home == "/" {
		return p, "", "", errors.New("cannot determine real home directory")
	}
	// Compare inodes too: a case-insensitive filesystem can give the same
	// directory several spellings even after resolving symlinks.
	homeInfo, err := os.Stat(home)
	if err != nil {
		return p, "", "", err
	}
	resolve := func(path string, directory bool) (string, error) {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || !utf8.ValidString(path) {
			return "", fmt.Errorf("expected clean absolute path: %q", path)
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(real)
		if err != nil {
			return "", err
		}
		if real == "/" || os.SameFile(homeInfo, info) || !utf8.ValidString(real) {
			return "", fmt.Errorf("unsafe box path %q", path)
		}
		if !info.IsDir() && (directory || !info.Mode().IsRegular()) {
			return "", fmt.Errorf("wrong file type for %q", path)
		}
		return real, nil
	}
	p.Read, p.Write = slices.Clone(p.Read), slices.Clone(p.Write)
	for i, path := range p.Read {
		if p.Read[i], err = resolve(path, false); err != nil {
			return p, "", "", err
		}
	}
	for i, path := range p.Write {
		if p.Write[i], err = resolve(path, true); err != nil {
			return p, "", "", err
		}
	}
	for _, path := range []*string{&p.Home, &p.Tmp, &dir} {
		if *path, err = resolve(*path, true); err != nil {
			return p, "", "", err
		}
	}
	if !slices.Contains(p.Write, p.Home) || !slices.Contains(p.Write, p.Tmp) {
		return p, "", "", errors.New("HOME and TMPDIR must both be listed in Write")
	}
	return p, dir, home, nil
}
