package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Desk is the person's terminal core (herdr-core, under Megamind Desktop and
// `hc`). An Agent started there is a terminal the person sees in the Desktop's
// Agents list and in `hc ls`, can open, bring to a tab and close. mm starts
// Agents headless only when there is no Desk.
type Desk interface {
	// List returns the live terminals.
	List(ctx context.Context) ([]DeskTerminal, error)
	// Run starts a terminal and returns its address.
	Run(ctx context.Context, r DeskRun) (string, error)
	// Kill ends a terminal's program.
	Kill(ctx context.Context, address string) error
}

// DeskTerminal is the part of a herdr-core terminal record mm reads.
type DeskTerminal struct {
	Address string            `json:"address"`
	PID     int               `json:"pid"`
	Parent  string            `json:"parent,omitempty"`
	State   string            `json:"state"`
	Cwd     string            `json:"cwd"`
	Labels  map[string]string `json:"labels,omitempty"`
	Status  struct {
		App   string `json:"app"`
		State string `json:"state"`
	} `json:"status"`
	Foreground *struct {
		PID int `json:"pid"`
	} `json:"foreground,omitempty"`
}

// DeskRun is a terminal.run request.
type DeskRun struct {
	Argv          []string          `json:"argv"`
	Cwd           string            `json:"cwd,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Parent        string            `json:"parent,omitempty"`
	NoParent      bool              `json:"no_parent,omitempty"`
	OutliveParent bool              `json:"outlive_parent,omitempty"`
}

// Labels mm sets on the terminals it starts.
const (
	deskLabelCommand    = "megamind.command"
	deskLabelOrigin     = "megamind.origin"
	deskLabelBackground = "megamind.background"
	// deskLabelKeep is set by the Desktop when the person keeps a child as a
	// normal tab: mm then never closes it on its own.
	deskLabelKeep = "megamind.keep"
	// deskLabelSpace marks the Desktop space mm placed a session in (with
	// herdr.space); another herdr.space means the person moved it.
	deskLabelSpace = "megamind.space"
)

var deskAddress = regexp.MustCompile(`^t[0-9a-z]{1,16}$`)

// HerdrCore talks to herdr-core through `herdr-core connect` (JSON-RPC over
// stdin/stdout), one short process per call.
type HerdrCore struct {
	Path string
}

// FindHerdrCore locates herdr-core. MEGAMIND_DESK=off disables it;
// MEGAMIND_DESK=<path> names the executable.
func FindHerdrCore() *HerdrCore {
	switch v := os.Getenv("MEGAMIND_DESK"); {
	case v == "off" || v == "0":
		return nil
	case v != "":
		if filepath.IsAbs(v) {
			return &HerdrCore{Path: v}
		}
		return nil
	}
	if p, err := exec.LookPath("herdr-core"); err == nil {
		return &HerdrCore{Path: p}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, p := range []string{filepath.Join(home, ".local", "bin", "herdr-core"), filepath.Join(home, ".local", "share", "herdr-core", "current", "Contents", "MacOS", "herdr-core")} {
			if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return &HerdrCore{Path: p}
			}
		}
	}
	return nil
}

type deskRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Kind string `json:"kind"`
	} `json:"data"`
}

func (e *deskRPCError) Error() string { return "herdr-core: " + e.Message }

// ErrDeskNotFound means the terminal does not exist.
var ErrDeskNotFound = errors.New("herdr-core: no such terminal")

func (h *HerdrCore) call(ctx context.Context, method string, params any, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "hello", "params": map[string]any{}})
	if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 2, "method": method, "params": params}); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, h.Path, "connect")
	cmd.Stdin = &in
	// The core runs programs with its own environment; this client needs none
	// of the daemon's terminal identity.
	cmd.Env = deskClientEnv()
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil && stdout.Len() == 0 {
		return fmt.Errorf("herdr-core connect: %w", err)
	}
	scan := bufio.NewScanner(&stdout)
	scan.Buffer(make([]byte, 64<<10), 16<<20)
	for scan.Scan() {
		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *deskRPCError   `json:"error"`
		}
		if json.Unmarshal(scan.Bytes(), &reply) != nil || reply.ID != 2 {
			continue
		}
		if reply.Error != nil {
			if reply.Error.Data.Kind == "not_found" {
				return ErrDeskNotFound
			}
			return reply.Error
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(reply.Result, out)
	}
	return errors.New("herdr-core: no reply")
}

func deskClientEnv() []string {
	env := []string{}
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(key), "HC_") || strings.HasPrefix(strings.ToUpper(key), "MEGAMIND_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func (h *HerdrCore) List(ctx context.Context) ([]DeskTerminal, error) {
	var out struct {
		Terminals []DeskTerminal `json:"terminals"`
	}
	if err := h.call(ctx, "terminal.list", map[string]any{}, &out); err != nil {
		return nil, err
	}
	return out.Terminals, nil
}

func (h *HerdrCore) Run(ctx context.Context, r DeskRun) (string, error) {
	params := map[string]any{"argv": r.Argv, "cwd": r.Cwd, "env": r.Env, "labels": r.Labels}
	if r.Parent != "" {
		params["parent"] = r.Parent
	} else {
		params["no_parent"] = true
	}
	if r.OutliveParent {
		params["outlive_parent"] = true
	}
	var out struct {
		Address  string        `json:"address"`
		Terminal *DeskTerminal `json:"terminal"`
	}
	if err := h.call(ctx, "terminal.run", params, &out); err != nil {
		return "", err
	}
	address := out.Address
	if address == "" && out.Terminal != nil {
		address = out.Terminal.Address
	}
	if !deskAddress.MatchString(address) {
		return "", errors.New("herdr-core: invalid terminal address")
	}
	return address, nil
}

func (h *HerdrCore) Kill(ctx context.Context, address string) error {
	if !deskAddress.MatchString(address) {
		return ErrDeskNotFound
	}
	return h.call(ctx, "terminal.kill", map[string]any{"terminal": address}, nil)
}

func (h *HerdrCore) Interrupt(ctx context.Context, address string) error {
	if !deskAddress.MatchString(address) {
		return ErrDeskNotFound
	}
	return h.call(ctx, "terminal.interrupt", map[string]any{"terminal": address, "timeout": 2}, nil)
}
