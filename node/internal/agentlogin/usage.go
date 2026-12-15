package agentlogin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// These are the entire public wire types. In particular, no provider payloads,
// credentials, account IDs, subprocess output or filesystem paths leave mm.
type Provider struct {
	ID       string    `json:"id"`
	Drift    bool      `json:"drift"`
	Unsaved  bool      `json:"unsaved"`
	Accounts []Account `json:"accounts"`
}
type Account struct {
	Name       string  `json:"name"`
	Active     bool    `json:"active"`
	Switchable bool    `json:"switchable"`
	Session    *Window `json:"session,omitempty"`
	Weekly     *Window `json:"weekly,omitempty"`
	Error      string  `json:"error,omitempty"`
}
type Window struct {
	Used   float64 `json:"used"`
	Resets int64   `json:"resets,omitempty"`
}

type loginSlot struct{ Access, AccountID, Type, Key string }
type usageProfile struct {
	Active   map[string]string
	Accounts map[string]map[string]loginSlot
	Slots    map[string]loginSlot `json:"-"`
}

func readOptional(path string, dst any) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), dst)
}
func loadProfile(dir string) (usageProfile, error) {
	var p usageProfile
	if err := readOptional(filepath.Join(dir, "accounts.json"), &p); err != nil {
		return p, err
	}
	err := readOptional(filepath.Join(dir, "auth.json"), &p.Slots)
	return p, err
}
func (p usageProfile) unsaved(id string) bool {
	slot := p.Slots[id]
	return p.Active[id] == "" && (slot.Access != "" || slot.Type != "" || slot.Key != "")
}

// A changed OAuth slot might be a rotation OR a different user. Leave the
// resolution to Agent rather than overwriting either credential.
func (p usageProfile) drift(id string) bool {
	name := p.Active[id]
	slot := p.Slots[id]
	saved := p.Accounts[id][name]
	return name != "" && (slot.Access != saved.Access || slot.Key != saved.Key || slot.Type != saved.Type || slot.AccountID != saved.AccountID)
}

// Legacy CLI-only installations have no Agent bucket. Do not substitute an
// unrelated CLI login for an expired named account.
func cli(ctx context.Context, home, id string) loginSlot {
	if id == "anthropic" {
		var auth struct{ ClaudeAiOauth struct{ AccessToken string } }
		dir := os.Getenv("CLAUDE_CONFIG_DIR")
		if dir == "" {
			dir = filepath.Join(home, ".claude")
			if runtime.GOOS == "darwin" {
				lookup, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				raw, err := exec.CommandContext(lookup, "/usr/bin/security", "find-generic-password", "-s", "Claude Code-credentials", "-w").Output()
				if err == nil && json.Unmarshal(raw, &auth) == nil && auth.ClaudeAiOauth.AccessToken != "" {
					return loginSlot{Access: auth.ClaudeAiOauth.AccessToken}
				}
			}
		}
		if filepath.IsAbs(dir) && readOptional(filepath.Join(dir, ".credentials.json"), &auth) == nil {
			return loginSlot{Access: auth.ClaudeAiOauth.AccessToken}
		}
	} else {
		var auth struct {
			Tokens struct {
				Access string `json:"access_token"`
				ID     string `json:"account_id"`
			}
		}
		dir := os.Getenv("CODEX_HOME")
		if dir == "" {
			dir = filepath.Join(home, ".codex")
		}
		if filepath.IsAbs(dir) && readOptional(filepath.Join(dir, "auth.json"), &auth) == nil {
			return loginSlot{Access: auth.Tokens.Access, AccountID: auth.Tokens.ID}
		}
	}
	return loginSlot{}
}

func readLimits(ctx context.Context, client *http.Client, id string, slot loginSlot, a *Account) {
	if slot.Access == "" {
		a.Error = "signed out"
		return
	}
	a.Error = "unavailable"
	url := "https://api.anthropic.com/api/oauth/usage"
	if id == "openai-codex" {
		url = "https://chatgpt.com/backend-api/wham/usage"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+slot.Access)
	if id == "anthropic" {
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
		req.Header.Set("User-Agent", "claude-code/2.1.0")
	} else {
		req.Header.Set("User-Agent", "codex_cli_rs")
		if slot.AccountID != "" {
			req.Header.Set("ChatGPT-Account-Id", slot.AccountID)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 {
		a.Error = "expired"
		return
	}
	if resp.StatusCode != 200 {
		return
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if id == "anthropic" {
		type window struct {
			Used  float64   `json:"utilization"`
			Reset time.Time `json:"resets_at"`
		}
		var v struct {
			Session *window `json:"five_hour"`
			Weekly  *window `json:"seven_day"`
		}
		if decoder.Decode(&v) != nil {
			return
		}
		convert := func(w *window) *Window {
			if w == nil {
				return nil
			}
			return &Window{w.Used, max(0, w.Reset.UnixMilli())}
		}
		a.Session, a.Weekly = convert(v.Session), convert(v.Weekly)
		if a.Session == nil {
			a.Session = &Window{}
		}
	} else {
		type window struct {
			Used    float64 `json:"used_percent"`
			Seconds int64   `json:"limit_window_seconds"`
			Reset   int64   `json:"reset_at"`
		}
		var v struct {
			Limits struct {
				Primary   *window `json:"primary_window"`
				Secondary *window `json:"secondary_window"`
			} `json:"rate_limit"`
		}
		if decoder.Decode(&v) != nil {
			return
		}
		for _, w := range []*window{v.Limits.Primary, v.Limits.Secondary} {
			if w != nil {
				out := &Window{w.Used, w.Reset * 1000}
				if w.Seconds < 6*86400 {
					a.Session = out
				} else {
					a.Weekly = out
				}
			}
		}
	}
	a.Error = ""
}

func Usage(ctx context.Context) ([]Provider, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir, err := profile(home)
	if err != nil {
		return nil, err
	}
	p, err := loadProfile(dir)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	out := []Provider{{ID: "anthropic"}, {ID: "openai-codex"}}
	var wg sync.WaitGroup
	workers := make(chan struct{}, 4)
	for i := range out {
		provider := &out[i]
		id := provider.ID
		provider.Unsaved = p.unsaved(id)
		provider.Drift = p.drift(id)
		named := p.Accounts[id]
		names := make([]string, 0, len(named))
		for name := range named {
			names = append(names, name)
		}
		slices.Sort(names)
		provider.Accounts = make([]Account, 0, len(names)+1)
		for _, name := range names {
			provider.Accounts = append(provider.Accounts, Account{Name: name, Active: p.Active[id] == name && !provider.Drift, Switchable: !provider.Drift && !provider.Unsaved && validLabel(name) && named[name].Access != ""})
		}
		fallback := p.Slots[id]
		if len(names) == 0 && !provider.Unsaved && fallback.Access == "" && os.Getenv("PI_CODING_AGENT_DIR") == "" {
			fallback = cli(ctx, home, id)
		}
		if provider.Unsaved || ((len(names) == 0 || provider.Drift) && fallback.Access != "") {
			provider.Accounts = append(provider.Accounts, Account{Name: "Current login", Active: true})
		}
		for j := range provider.Accounts {
			a := &provider.Accounts[j]
			slot := named[a.Name]
			if j == len(names) {
				slot = fallback
			}
			workers <- struct{}{}
			wg.Go(func() { defer func() { <-workers }(); readLimits(ctx, client, id, slot, a) })
		}
	}
	wg.Wait()
	return out, ctx.Err()
}

func validLabel(name string) bool {
	return label.MatchString(name) && name != "constructor" && name != "prototype"
}

var errSwitch = errors.New("agent account switch not confirmed")

// Let the Agent own its profile locks and CLI mirrors. Never pass a user supplied
// path or shell fragment. Require proof in both profile files before success.
func Switch(ctx context.Context, id, name string) error {
	if (id != "anthropic" && id != "openai-codex") || !validLabel(name) {
		return errSwitch
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir, err := profile(home)
	if err != nil {
		return err
	}
	p, err := loadProfile(dir)
	if err != nil || p.unsaved(id) || p.drift(id) || p.Accounts[id][name].Access == "" {
		return errSwitch
	}
	line, _ := json.Marshal(map[string]string{"type": "prompt", "message": "/accounts use " + id + " " + name})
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
	cmd.Stdin = strings.NewReader(string(line) + "\n")
	if cmd.Run() != nil {
		return errSwitch
	}
	after, err := loadProfile(dir)
	if err != nil || after.Active[id] != name || after.Slots[id].Access == "" || after.drift(id) {
		return errSwitch
	}
	return nil
}
