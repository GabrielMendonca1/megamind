package engine

import (
	"encoding/json"
	"errors"
	"os"
	"time"

	"megamind/node/internal/fsx"
	"megamind/node/internal/remote"
)

// State is mm's non-secret local state (<root>/mm/state.json, 0600).
// Folder paths live only here; secrets live in the vault.
type State struct {
	Version  int                 `json:"version"`
	Site     string              `json:"site,omitempty"`
	Active   string              `json:"active,omitempty"`
	Accounts map[string]*Account `json:"accounts"`
	// Pending are bearers awaiting devices/self/revoke (contract §6
	// "revogação pendente"). The bearer is in the vault under Key.
	Pending   []*Pending `json:"pending"`
	ScanRoots []string   `json:"scan_roots,omitempty"`
	// Passes are temporary Space-scoped guest credentials joined across any hub
	// domain via `mm join` / `POST /v1/passes/join`. Bearers live only in the vault.
	Passes map[string]*SpacePass `json:"passes,omitempty"`
	// OutboxAuto controls whether cross-person agent replies auto-send after
	// the hold window (default true when nil).
	OutboxAuto *bool `json:"outbox_auto,omitempty"`
}

// SpacePass is a temporary guest credential scoped to a single Space on any hub.
type SpacePass struct {
	Slug       string         `json:"slug"`
	RemoteSlug string         `json:"remote_slug"`
	PassID     string         `json:"pass_id"`
	Name       string         `json:"name"`
	SpaceID    string         `json:"space_id"`
	SpaceName  string         `json:"space_name"`
	GuestName  string         `json:"guest_name"`
	Company    remote.Company `json:"company"`
	ExpiresAt  time.Time      `json:"expires_at"`
	CreatedAt  time.Time      `json:"created_at"`
}

// Account is one site account known on this machine.
type Account struct {
	Identity  remote.Identity    `json:"identity"`
	SignedIn  bool               `json:"signed_in"`
	Companies []remote.Company   `json:"companies"`
	Devices   map[string]*Device `json:"devices"`
	Prefs     map[string]*Prefs  `json:"prefs"`
	// PersonalDevice is this computer's id in the account's personal area
	// on the site (sessions outside company projects).
	PersonalDevice string `json:"personal_device,omitempty"`

	// leaving is set while deactivate runs for the account. epoch moves when
	// the account signs out or deactivation starts. Both are guarded by
	// Engine.mu and not persisted; see bindingLocked.
	leaving bool
	epoch   uint64
}

// Device is an enrolled hub device. Its bearer is in the vault.
type Device struct {
	Company  remote.Company `json:"company"`
	DeviceID string         `json:"device_id"`
	User     string         `json:"user"`
	Role     string         `json:"role"`
	// Session is the desktop presence session id used for hello.
	Session string    `json:"session"`
	Created time.Time `json:"created"`
	Rotated time.Time `json:"rotated,omitzero"`
	// Retired is set when removal of the device has closed its sessions; the
	// device then grants no new credential. It is saved before any network
	// call of the removal, so a device whose removal a restart interrupted
	// stays retired until sync drops it and enrolls a new device, which
	// starts unretired. Guarded by Engine.mu.
	Retired bool `json:"retired,omitempty"`

	// epoch moves when the stored bearer is replaced. Guarded by Engine.mu
	// and not persisted.
	epoch uint64
}

// Prefs is the local routing state of one company. Only auto_open and
// whether a base folder exists are sent to the hub (contract §7).
type Prefs struct {
	AutoOpen    string            `json:"auto_open"`
	BaseFolder  string            `json:"base_folder,omitempty"`
	Projects    map[string]string `json:"projects"`
	ScanRoots   []string          `json:"scan_roots,omitempty"`
	SyncedLabel string            `json:"synced_label,omitempty"`
	Dirty       bool              `json:"dirty"`
}

// Pending is a bearer to revoke.
type Pending struct {
	Key      string         `json:"key"`
	Company  remote.Company `json:"company"`
	Since    time.Time      `json:"since"`
	Attempts int            `json:"attempts"`
	Next     time.Time      `json:"next,omitzero"`
}

func newState() *State {
	return &State{Version: 1, Accounts: map[string]*Account{}, Pending: []*Pending{}, Passes: map[string]*SpacePass{}}
}

func defaultPrefs() *Prefs {
	return &Prefs{AutoOpen: "projects", Projects: map[string]string{}, Dirty: true}
}

func loadState(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return nil, err
	}
	st := newState()
	if err := json.Unmarshal(data, st); err != nil {
		return nil, err
	}
	if st.Accounts == nil {
		st.Accounts = map[string]*Account{}
	}
	for _, a := range st.Accounts {
		if a.Devices == nil {
			a.Devices = map[string]*Device{}
		}
		if a.Prefs == nil {
			a.Prefs = map[string]*Prefs{}
		}
		for _, p := range a.Prefs {
			if p.Projects == nil {
				p.Projects = map[string]string{}
			}
		}
	}
	if st.Pending == nil {
		st.Pending = []*Pending{}
	}
	if st.Passes == nil {
		st.Passes = map[string]*SpacePass{}
	}
	return st, nil
}

func saveState(path string, st *State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteFile(path, data)
}

func (a *Account) company(slug string) (remote.Company, bool) {
	for _, c := range a.Companies {
		if c.Slug == slug {
			return c, true
		}
	}
	return remote.Company{}, false
}

func (a *Account) prefs(slug string) *Prefs {
	p := a.Prefs[slug]
	if p == nil {
		p = defaultPrefs()
		a.Prefs[slug] = p
	}
	return p
}

// Vault keys.
func refreshKey(account string) string      { return "refresh." + account }
func deviceKey(account, slug string) string { return "device." + account + "." + slug }
