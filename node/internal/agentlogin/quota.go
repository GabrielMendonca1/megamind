package agentlogin

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Quota describes the Agent profile, not a reservation or permission to spend.
// An empty name is the current, unnamed login. Never serialize a loginSlot.
type Quota struct {
	Provider string  `json:"provider"`
	Name     string  `json:"name"`
	Active   bool    `json:"active"`
	Kind     string  `json:"kind"`
	State    string  `json:"state"`
	Reason   string  `json:"reason,omitempty"`
	Session  *Window `json:"session,omitempty"`
	Weekly   *Window `json:"weekly,omitempty"`
}

// Quotas with a provider checks only the default Agent login for that provider.
// Unlike the desktop usage display, never substitute a different CLI's login.
func Quotas(ctx context.Context, provider string) ([]Quota, error) {
	if provider != "" && !validProvider(provider) {
		return nil, ErrChange
	}
	_, dir, err := agentProfile()
	if err != nil {
		return nil, err
	}
	p, err := loadProfile(dir)
	if err != nil {
		return nil, errors.New("cannot read the Agent profile")
	}
	rows, err := p.quotas(ctx, usageClient(), provider)
	if err != nil || provider == "" {
		return rows, err
	}
	// A settings change during the provider request must not report availability for a different login.
	now, err := loadProfile(dir)
	if err != nil || now.Slots[provider] != p.Slots[provider] || now.Active[provider] != p.Active[provider] || now.drift(provider) {
		return []Quota{changedLogin(provider)}, nil
	}
	return rows, nil
}

func changedLogin(id string) Quota {
	return Quota{Provider: id, Kind: "unknown", State: "unknown", Reason: "login_changed"}
}

func (p usageProfile) quotas(ctx context.Context, client *http.Client, check string) ([]Quota, error) {
	// Snapshot once. Do not refresh, rotate or switch a credential while inspecting it.
	ids := map[string]bool{}
	if check != "" {
		ids[check] = true
	} else {
		for id := range p.Accounts {
			ids[id] = true
		}
		for id := range p.Slots {
			ids[id] = true
		}
	}
	var wg sync.WaitGroup
	var rows []*Quota
	workers := make(chan struct{}, 4)
	add := func(id, name string, active bool, slot loginSlot) {
		q := &Quota{Provider: id, Name: name, Active: active, Kind: "unknown", State: "unknown"}
		rows = append(rows, q)
		switch {
		case slot.Type == "api_key" || slot.Key != "":
			q.Kind, q.Reason = "api_key", "api_quota_unknown"
		case slot.Access == "":
			q.Reason = "no_login"
		case slot.Type != "" && slot.Type != "oauth":
			q.Reason = "unsupported_login"
		case id != "anthropic" && id != "openai-codex":
			q.Kind, q.Reason = "oauth", "unsupported_provider"
		default:
			q.Kind = "oauth"
			workers <- struct{}{}
			wg.Go(func() {
				defer func() { <-workers }()
				var a Account
				readLimits(ctx, client, id, slot, &a)
				q.Session, q.Weekly = a.Session, a.Weekly
				q.State, q.Reason = quotaState(a, time.Now().UnixMilli())
			})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if !validProvider(id) {
			continue
		}
		drift := p.drift(id)
		if check == "" {
			for _, name := range slices.Sorted(maps.Keys(p.Accounts[id])) {
				if validLabel(name) {
					add(id, name, !drift && p.Active[id] == name, p.Accounts[id][name])
				}
			}
		}
		switch {
		case drift:
			row := changedLogin(id)
			rows = append(rows, &row)
		case check != "" || p.unsaved(id):
			name := p.Active[id]
			if !validLabel(name) {
				name = ""
			}
			add(id, name, p.Slots[id] != (loginSlot{}), p.Slots[id])
		}
	}
	wg.Wait()
	out := make([]Quota, len(rows))
	for i, q := range rows {
		out[i] = *q
	}
	return out, ctx.Err()
}

func quotaState(a Account, now int64) (string, string) {
	if a.Error == "limited" {
		return "limited", "provider_limit"
	}
	if a.Error != "" {
		return "unknown", a.Error
	}
	for _, w := range []*Window{a.Session, a.Weekly} {
		if w != nil && w.Used >= 100 {
			return "limited", "window_full"
		}
	}
	if a.Weekly == nil || (a.Session == nil && !a.weeklyOnly) {
		return "unknown", "missing_window"
	}
	if (a.Session != nil && a.Session.Resets <= now) || a.Weekly.Resets <= now {
		return "unknown", "unverified_reset"
	}
	return "available", ""
}
