package agentlogin

import (
	"maps"
	"os"
	"slices"
)

// LinkedProvider is display-only. An empty account name denotes an unnamed
// Agent login, never a credential-derived hint or a fallback from another CLI.
type LinkedProvider struct {
	ID       string          `json:"id"`
	Accounts []LinkedAccount `json:"accounts"`
}

type LinkedAccount struct {
	Name    string `json:"name"`
	Default bool   `json:"default"`
}

// Providers only observes the local profile. Unlike Usage it does not query
// providers, consult external CLIs or limit the list to providers with quotas.
func Providers() ([]LinkedProvider, error) {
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
	ids := make(map[string]bool)
	for id, names := range p.Accounts {
		if len(names) != 0 {
			ids[id] = true
		}
	}
	for id := range p.Slots {
		if p.unsaved(id) {
			ids[id] = true
		}
	}
	out := make([]LinkedProvider, 0, len(ids))
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		provider := LinkedProvider{ID: id}
		if p.unsaved(id) {
			provider.Accounts = append(provider.Accounts, LinkedAccount{})
		}
		for _, name := range slices.Sorted(maps.Keys(p.Accounts[id])) {
			provider.Accounts = append(provider.Accounts, LinkedAccount{Name: name, Default: name == p.Active[id] && !p.drift(id)})
		}
		out = append(out, provider)
	}
	return out, nil
}
