// Package paths resolves every directory mm touches. MEGAMIND_HOME replaces
// the default root (~/.config/megamind) so personas can share one machine.
package paths

import (
	"errors"
	"os"
	"path/filepath"
)

// Layout is the set of locations derived from one root.
type Layout struct {
	// Root is the folder the Agent knows as ~/.config/megamind.
	Root string
	// State holds mm's private files (state.json, api.json, lock, logs).
	State string
}

// Resolve reads MEGAMIND_HOME or falls back to ~/.config/megamind.
func Resolve() (Layout, error) {
	root := os.Getenv("MEGAMIND_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Layout{}, err
		}
		root = filepath.Join(home, ".config", "megamind")
	} else if !filepath.IsAbs(root) {
		return Layout{}, errors.New("MEGAMIND_HOME must be an absolute path")
	}
	return New(filepath.Clean(root)), nil
}

// New builds a layout for root.
func New(root string) Layout {
	return Layout{Root: root, State: filepath.Join(root, "mm")}
}

// StateFile is the non-secret account state.
func (l Layout) StateFile() string { return filepath.Join(l.State, "state.json") }

// APIFile holds the local API URL and bearer.
func (l Layout) APIFile() string { return filepath.Join(l.State, "api.json") }

// LockFile serializes engines across processes.
func (l Layout) LockFile() string { return filepath.Join(l.State, "lock") }

// VaultFile is the file-backed vault (Linux fallback and tests).
func (l Layout) VaultFile() string { return filepath.Join(l.State, "vault.json") }

// Logs holds headless Agent output.
func (l Layout) Logs() string { return filepath.Join(l.State, "logs") }

// AgentHome returns the home directory an Agent must run with to read this
// root, i.e. the grandparent of a root that ends in .config/megamind. It
// returns "" for other roots, which the Agent cannot see.
func (l Layout) AgentHome() string {
	parent := filepath.Dir(l.Root)
	if filepath.Base(l.Root) != "megamind" || filepath.Base(parent) != ".config" {
		return ""
	}
	return filepath.Dir(parent)
}
