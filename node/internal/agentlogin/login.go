// Package agentlogin adds a named Agent account without replacing its active
// credential. Only the interactive CLI uses this; there is no HTTP import API.
package agentlogin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"megamind/node/internal/fsx"
)

const usage = "usage: mm usage login (anthropic|openai-codex) NAME\n       mm usage login PROVIDER NAME --api-key\n       mm usage save PROVIDER NAME"

var label = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@+-]{0,63}$`)

// CheckName says what is wrong with the name for a new login of a provider.
func CheckName(provider, name string) error {
	_, dir, err := agentProfile()
	if err != nil {
		return err
	}
	p, err := loadProfile(dir)
	if _, taken := p.Accounts[provider][name]; !validLabel(name) {
		return ErrChange
	} else if taken {
		return ErrName
	}
	return err
}

func Run(args []string, out io.Writer) error {
	return run(args, out, os.Getenv("SSH_CONNECTION") != "")
}

// Connect uses a copy or device code. The hive computer needs no browser.
func Connect(provider, name string, out io.Writer) error {
	return run([]string{"login", provider, name}, out, true)
}

func run(args []string, out io.Writer, noBrowser bool) error {
	apiKey := len(args) == 4 && args[0] == "login" && args[3] == "--api-key"
	if len(args) != 3 && !apiKey {
		return errors.New(usage)
	}
	if !validProvider(args[1]) || !validLabel(args[2]) {
		return errors.New(usage)
	}
	if !apiKey && args[0] != "save" && (args[0] != "login" || (args[1] != "anthropic" && args[1] != "openai-codex")) {
		return errors.New(usage)
	}
	home, dir, err := agentProfile()
	if err != nil {
		return err
	}
	provider, name := args[1], args[2]
	if args[0] == "save" {
		if err := insert(dir, provider, name, nil); err != nil {
			return err
		}
		fmt.Fprintf(out, "Saved the current Agent login as %s.\n", name)
		return nil
	}
	// Keep the parent around for cleanup on Ctrl-C. The terminal also signals the child.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	defer stop()
	err = login(dir, provider, name, apiKey, func(temp string) error {
		loginArgs := []string{"auth", "login", provider}
		if apiKey {
			loginArgs = append(loginArgs, "--api-key")
		} else if noBrowser {
			loginArgs = append(loginArgs, "--no-browser")
		}
		cmd := agentCommand(ctx, home, loginArgs...)
		// Let Agent clean up its browser callback before removing the profile.
		if runtime.GOOS != "windows" {
			cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
			cmd.WaitDelay = 5 * time.Second
		}
		cmd.Dir = temp
		cmd.Env = loginEnv(os.Environ(), temp)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("Agent sign-in did not finish: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Linking a metered key must never change how the next request is billed.
	if apiKey {
		fmt.Fprintf(out, "Saved %s/%s. Not activated.\n", provider, name)
		return nil
	}
	// The first login of a provider is the one to use; with another in use, the person chooses.
	if p, err := loadProfile(dir); err == nil && p.Active[provider] == "" && !p.unsaved(provider) &&
		Manage(ctx, Change{Action: "use", Provider: provider, Name: name}) == nil {
		fmt.Fprintf(out, "Added %s. The Agent uses it from the next message.\n", name)
		return nil
	}
	fmt.Fprintf(out, "Added %s. To use it: Megamind → Settings → Providers.\n", name)
	return nil
}

// agentCommand runs the installed Agent. Its arguments are mm's own words: on
// Windows they go through a shell.
func agentCommand(ctx context.Context, home string, args ...string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command", `& (Join-Path $HOME '.local\bin\agent.cmd') `+strings.Join(args, " ")+`; exit $LASTEXITCODE`)
	}
	bin := filepath.Join(home, ".local", "bin", "agent")
	if _, err := os.Stat(bin); os.IsNotExist(err) {
		bin = "agent"
	}
	return exec.CommandContext(ctx, bin, args...)
}

// agentProfile is the person's home and the Agent's folder in it.
func agentProfile() (home, dir string, err error) {
	if home, err = os.UserHomeDir(); err == nil {
		dir, err = profile(home)
	}
	return
}

func profile(home string) (string, error) {
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", errors.New("PI_CODING_AGENT_DIR must be absolute")
		}
		return dir, nil
	}
	primary := filepath.Join(home, ".agent")
	for _, dir := range []string{primary, filepath.Join(home, ".pi", "agent")} {
		for _, file := range []string{"accounts.json", "auth.json"} {
			if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
				return dir, nil
			} else if !os.IsNotExist(err) {
				return "", err
			}
		}
	}
	return primary, nil
}

func loginEnv(env []string, temp string) []string {
	var clean []string
	for _, entry := range env {
		k, _, _ := strings.Cut(strings.ToUpper(entry), "=")
		if k != "PI_CODING_AGENT_DIR" && k != "PI_ACCOUNTS_MIRROR" && !strings.HasPrefix(k, "PI_ACCOUNT_") {
			clean = append(clean, entry)
		}
	}
	return append(clean, "PI_CODING_AGENT_DIR="+temp, "PI_ACCOUNTS_MIRROR=0")
}

func login(dir, provider, name string, apiKey bool, run func(string) error) error {
	// Browser sign-in can take minutes. No lock and no mutation of the live
	// profile until it succeeds. Check the name both before and under lock.
	if _, err := readBucket(dir, provider, name); err != nil {
		return err
	}
	temp, err := os.MkdirTemp("", "mm-agent-login-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := fsx.ProtectDir(temp); err != nil {
		return err
	}
	if err := run(temp); err != nil {
		return err
	}
	cred, err := credential(temp, provider)
	if err != nil {
		return err
	}
	var auth struct{ Type, Access, Refresh, Key string }
	if json.Unmarshal(cred, &auth) != nil {
		return errors.New("invalid Agent credential")
	}
	if apiKey {
		if auth.Type != "api_key" || strings.TrimSpace(auth.Key) == "" || auth.Access != "" || auth.Refresh != "" {
			return errors.New("Agent did not return an API key")
		}
	} else if auth.Type != "oauth" || auth.Access == "" || auth.Refresh == "" {
		return errors.New("Agent did not return an OAuth login")
	}
	return insert(dir, provider, name, cred)
}

type object = map[string]json.RawMessage

func readObject(path string) (object, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var o object
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &o) != nil || o == nil {
		return nil, errors.New("invalid Agent profile file: " + filepath.Base(path))
	}
	return o, nil
}
func credential(dir, provider string) (json.RawMessage, error) {
	auth, err := readObject(filepath.Join(dir, "auth.json"))
	if err != nil {
		return nil, err
	}
	var fields object
	if json.Unmarshal(auth[provider], &fields) != nil || len(fields) == 0 {
		return nil, errors.New("Agent has no login for this provider")
	}
	return auth[provider], nil
}

type bucket struct {
	raw      object
	active   map[string]string
	accounts map[string]object
}

func readBucket(dir, provider, name string) (bucket, error) {
	var b bucket
	raw, err := readObject(filepath.Join(dir, "accounts.json"))
	if os.IsNotExist(err) {
		raw = object{"version": json.RawMessage(`1`), "active": json.RawMessage(`{}`), "accounts": json.RawMessage(`{}`)}
	} else if err != nil {
		return b, err
	}
	b.raw = raw
	if string(raw["version"]) != "1" || json.Unmarshal(raw["active"], &b.active) != nil || b.active == nil || json.Unmarshal(raw["accounts"], &b.accounts) != nil || b.accounts == nil {
		return b, errors.New("unsupported Agent accounts file")
	}
	if _, exists := b.accounts[provider][name]; exists {
		return b, errors.New("that name is already in use")
	}
	if b.accounts[provider] == nil {
		b.accounts[provider] = object{}
	}
	return b, nil
}

// Agent's /accounts protocol is mkdir <file>.lock in this order. Fail closed
// on contention, never break another writer's lock. Only local file I/O inside.
func insert(dir, provider, name string, cred json.RawMessage) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, file := range []string{"accounts.json", "auth.json"} {
		lock := filepath.Join(dir, file+".lock")
		if err := os.Mkdir(lock, 0700); err != nil {
			return fmt.Errorf("Agent profile busy or inaccessible: %w", err)
		}
		defer os.Remove(lock)
	}
	b, err := readBucket(dir, provider, name)
	if err != nil {
		return err
	}
	if cred == nil {
		if b.active[provider] != "" {
			return errors.New("the active login already has a name")
		}
		cred, err = credential(dir, provider)
		if err != nil {
			return err
		}
		b.active[provider] = name
		b.raw["active"], err = json.Marshal(b.active)
		if err != nil {
			return err
		}
	}
	b.accounts[provider][name] = cred
	b.raw["accounts"], err = json.Marshal(b.accounts)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(b.raw, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteFile(filepath.Join(dir, "accounts.json"), data)
}
