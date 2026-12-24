package agentlogin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// Change is one thing a person does to the Agent's saved logins on this
// computer: use, rename or remove one, or give the current login a name (save).
type Change struct {
	Action   string `json:"action"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
	To       string `json:"to"`
}

var (
	// ErrChange: the request itself is wrong (action, provider or name).
	ErrChange = errors.New("invalid agent account change")
	ErrName   = errors.New("that name is already in use")
	// ErrGone: the account is not there (any more).
	ErrGone = errors.New("no such agent account")
	// ErrInUse: the account is the current one and others exist: use another first.
	ErrInUse = errors.New("the account is in use")
	// ErrDrift: the Agent's current login is not the saved one, or has no name
	// yet; changing accounts now could lose it.
	ErrDrift = errors.New("the current agent login is not saved")
	// ErrUnconfirmed: the Agent ran and the profile does not show the change.
	ErrUnconfirmed = errors.New("agent account change not confirmed")
)

var providerID = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// runAgent gives the Agent one line. Replaced in tests.
var runAgent = func(ctx context.Context, home, dir, line string) error {
	message, _ := json.Marshal(map[string]string{"type": "prompt", "message": line})
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", `& (Join-Path $HOME '.local\bin\agent.cmd') --mode rpc --no-session; exit $LASTEXITCODE`)
	} else {
		bin := filepath.Join(home, ".local", "bin", "agent")
		if _, err := os.Stat(bin); os.IsNotExist(err) {
			bin = "agent"
		}
		cmd = exec.CommandContext(ctx, bin, "--mode", "rpc", "--no-session")
	}
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "PI_CODING_AGENT_DIR="+dir)
	cmd.Stdin = strings.NewReader(string(message) + "\n")
	return cmd.Run()
}

// check says whether p allows c, before anything runs.
func (p usageProfile) check(c Change) error {
	named := p.Accounts[c.Provider]
	saved, exists := named[c.Name]
	switch c.Action {
	case "save":
		if !validLabel(c.Name) {
			return ErrChange
		}
		if exists {
			return ErrName
		}
		if !p.unsaved(c.Provider) {
			return ErrGone
		}
		return nil
	case "remove":
		if c.Name == "" { // the current login, which never got a name
			if !p.unsaved(c.Provider) {
				return ErrGone
			}
			return nil
		}
	case "use", "rename":
	default:
		return ErrChange
	}
	// Agent takes words: a name with a space, from a file edited by hand, cannot be told to it.
	if !validLabel(c.Name) {
		return ErrChange
	}
	if !exists {
		return ErrGone
	}
	switch c.Action {
	case "use":
		if saved.Access == "" && saved.Key == "" {
			return ErrGone
		}
		if p.unsaved(c.Provider) || (p.drift(c.Provider) && p.Slots[c.Provider] != (loginSlot{})) {
			return ErrDrift
		}
	case "rename":
		if !validLabel(c.To) {
			return ErrChange
		}
		if _, taken := named[c.To]; taken {
			return ErrName
		}
	case "remove":
		if p.Active[c.Provider] == c.Name {
			if len(named) > 1 {
				return ErrInUse
			}
			if p.drift(c.Provider) && p.Slots[c.Provider] != (loginSlot{}) {
				return ErrDrift
			}
		}
	}
	return nil
}

// done says whether after shows c, given the profile before it.
func (c Change) done(before, after usageProfile) bool {
	names := after.Accounts[c.Provider]
	_, has := names[c.Name]
	slot := after.Slots[c.Provider]
	switch c.Action {
	case "save":
		return has && after.Active[c.Provider] == c.Name
	case "use":
		return after.Active[c.Provider] == c.Name && slot != (loginSlot{}) && !after.drift(c.Provider)
	case "rename":
		_, renamed := names[c.To]
		return !has && renamed && (before.Active[c.Provider] != c.Name || after.Active[c.Provider] == c.To)
	case "remove":
		if c.Name == "" {
			return slot == (loginSlot{})
		}
		return !has && (before.Active[c.Provider] != c.Name || slot == (loginSlot{}))
	}
	return false
}

// Manage asks the Agent for one change of its accounts and proves it in the
// profile. The Agent owns the files, their locks and the mirrors of other CLIs.
func Manage(ctx context.Context, c Change) error {
	if !providerID.MatchString(c.Provider) || slices.Contains([]string{"constructor", "prototype"}, c.Provider) || (c.To != "" && c.Action != "rename") {
		return ErrChange
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir, err := profile(home)
	if err != nil {
		return err
	}
	before, err := loadProfile(dir)
	if err != nil {
		return err
	}
	if err := before.check(c); err != nil {
		return err
	}
	line := strings.TrimRight(strings.Join([]string{"/accounts", c.Action, c.Provider, c.Name, c.To}, " "), " ")
	if err := runAgent(ctx, home, dir, line); err != nil {
		return ErrUnconfirmed
	}
	after, err := loadProfile(dir)
	if err != nil || !c.done(before, after) {
		return ErrUnconfirmed
	}
	return nil
}
