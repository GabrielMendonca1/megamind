package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"megamind/node/internal/paths"
)

// Launch describes one Agent start for an inbox_open or open command.
type Launch struct {
	CommandID        string
	Cwd              string
	ConfigPath       string
	Company, Account string
	// Operator marks an operator `open`: the command id goes to
	// MEGAMIND_OPEN_COMMAND_ID instead of MEGAMIND_SPAWN_COMMAND.
	Operator      bool
	OriginSession string
	// Task is the id of the tracked task Input gives (session_results.go).
	Task string
	// Input is the first prompt, sent as an RPC prompt on stdin.
	Input string
	// OwnerInput is set only by the personal area, never a hub or another session.
	OwnerInput bool
	// OwnerName is set only from the server's attestation that the owner opened
	// this company session through their own agent (remote.Command.OwnerInput).
	OwnerName string
	// Title names the session for the Desktop (optional).
	Title string
	// Args and Env are added to the headless Agent's own (a team's session).
	Args, Env []string
}

// Launcher starts an Agent without the App.
type Launcher interface {
	// Start returns a terminal handle for the command result.
	Start(Launch) (string, error)
	// Stop kills an Agent tree this launcher started, only when pid identifies
	// the launched process or a descendant and its start time matches.
	// Otherwise it returns ErrNotLaunched or the context error.
	Stop(ctx context.Context, pid int, birth time.Time) error
	// Close ends every Agent this launcher started.
	Close()
}

// launchOwner is a Launcher that tells whether it started a live Agent.
type launchOwner interface {
	Owns(ctx context.Context, pid int, birth time.Time) bool
}

// ErrNotLaunched means no running Agent of this launcher matches.
var ErrNotLaunched = errors.New("no matching Agent started by mm")

// birthTolerance bounds the gap between the OS start time and the pid_birth
// the Agent reported for itself.
const birthTolerance = 5 * time.Second

// Headless runs `pi --mode rpc` in the mapped folder, with the company
// profile selected through MEGAMIND_CONFIG and the command bound through
// MEGAMIND_SPAWN_COMMAND (the Agent links it in its first hello). The Agent's
// stdin is held by a detached host; its output goes to <root>/mm/logs.
//
// MEGAMIND_AGENT_COMMAND replaces the executable (and drops the default
// arguments); MEGAMIND_AGENT_ARGS adds space-separated arguments.
type Headless struct {
	Layout paths.Layout
}

func (h *Headless) command() (string, []string) {
	exe, args := "pi", []string{"--mode", "rpc"}
	if custom := os.Getenv("MEGAMIND_AGENT_COMMAND"); custom != "" {
		exe, args = custom, nil
	}
	if extra := strings.Fields(os.Getenv("MEGAMIND_AGENT_ARGS")); len(extra) > 0 {
		args = append(args, extra...)
	}
	return exe, args
}

// agentEnv drops inherited Megamind launch variables and points the Agent
// at the root mm writes.
func (h *Headless) agentEnv(l Launch) []string {
	agentHome := h.Layout.AgentHome()
	personaHome := false
	if agentHome != "" {
		own, err := os.UserHomeDir()
		personaHome = err != nil || filepath.Clean(own) != filepath.Clean(agentHome)
	}
	env := environWithout(func(key string) bool {
		switch key {
		case "MEGAMIND_SPAWN_COMMAND", "MEGAMIND_OPEN_COMMAND_ID", "MEGAMIND_ORIGIN_SESSION", "MEGAMIND_CONFIG", "ARCA_MEGAMIND_CONFIG", "MEGAMIND_COMPANY", "MEGAMIND_ACCOUNT":
			return true
		case "HOME", "USERPROFILE":
			return personaHome
		}
		return false
	})
	for key, value := range l.env() {
		env = append(env, key+"="+value)
	}
	// The Agent reads <home>/.config/megamind. For a persona root, run it
	// with that persona's home (the inherited HOME/USERPROFILE were dropped above).
	if personaHome {
		key := "HOME"
		if runtime.GOOS == "windows" {
			key = "USERPROFILE"
		}
		env = append(env, key+"="+agentHome)
	}
	return append(env, l.Env...) // the last of a name wins
}

// env binds the Agent to its command, its opener and its company's files.
func (l Launch) env() map[string]string {
	env := map[string]string{"MEGAMIND_CONFIG": l.ConfigPath, "MEGAMIND_COMPANY": l.Company, "MEGAMIND_ACCOUNT": l.Account}
	if !l.Operator {
		env["MEGAMIND_SPAWN_COMMAND"] = l.CommandID
		return env
	}
	env["MEGAMIND_OPEN_COMMAND_ID"] = l.CommandID
	if l.OriginSession != "" {
		env["MEGAMIND_ORIGIN_SESSION"] = l.OriginSession
	}
	return env
}

// environWithout is mm's own environment less the variables drop names, by
// their upper-case key.
func environWithout(drop func(key string) bool) []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return drop(strings.ToUpper(key))
	})
}

func gitVariable(key string) bool { return strings.HasPrefix(key, "GIT_") }

// ErrNoLauncher means headless fallback is disabled.
var ErrNoLauncher = errors.New("no Agent launcher")

// validCommandID accepts hub command ids only (letters, digits, '-', '_'),
// so an id can never escape the logs or hosts directory.
func validCommandID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
