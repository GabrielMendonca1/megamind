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
	Version int `json:"version"`
	// Site is the server last signed in to: the one of a sign-in that names
	// none while no account is active.
	Site     string              `json:"site,omitempty"`
	Active   string              `json:"active,omitempty"`
	Accounts map[string]*Account `json:"accounts"`
	// Pending are bearers awaiting devices/self/revoke (contract §6
	// "revogação pendente"). The bearer is in the vault under Key.
	Pending   []*Pending `json:"pending"`
	ScanRoots []string   `json:"scan_roots,omitempty"`
	// OutboxAuto controls whether cross-person agent replies auto-send after
	// the hold window (default true when nil).
	OutboxAuto *bool `json:"outbox_auto,omitempty"`
}

// Account is one person known on this machine (servers.go).
type Account struct {
	// Identity is what the Agent and the App see: ID is the account's key
	// here, the name and e-mail are those of its first server.
	Identity remote.Identity `json:"identity"`
	// SignedIn is true while one of the servers is signed in.
	SignedIn bool      `json:"signed_in"`
	Servers  []*Server `json:"servers"`
	// Home is the address of the server that receives the personal sessions.
	// Only the person sets it (mm home): without one, or once it is left,
	// personal sessions stay on this computer.
	Home string `json:"home,omitempty"`
	// Companies of every server. The slug is unique: see take.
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
	// Server is the address of the company's server: another server's company
	// of the same name does not get these folders.
	Server     string            `json:"server"`
	AutoOpen   string            `json:"auto_open"`
	BaseFolder string            `json:"base_folder,omitempty"`
	Projects   map[string]string `json:"projects"`
	ScanRoots  []string          `json:"scan_roots,omitempty"`
	// KeepAll: every project of the company has a clone here (hive_projects.go).
	KeepAll     bool   `json:"keep_all,omitempty"`
	SyncedLabel string `json:"synced_label,omitempty"`
	Dirty       bool   `json:"dirty"`
}

// Pending is a bearer to revoke.
type Pending struct {
	Key      string         `json:"key"`
	Company  remote.Company `json:"company"`
	Since    time.Time      `json:"since"`
	Attempts int            `json:"attempts"`
	Next     time.Time      `json:"next,omitzero"`
}

// stateVersion 1 was mm 0.5.0's (from050.go).
const stateVersion = 2

func loadState(path string) (*State, error) {
	st := &State{}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		st.Version = stateVersion
	} else if err != nil {
		return nil, err
	} else if err := json.Unmarshal(data, st); err != nil {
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
	st.convert050()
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
		p = &Prefs{AutoOpen: "projects", Projects: map[string]string{}, Dirty: true}
		if c, ok := a.company(slug); ok {
			p.Server = c.Origin()
		}
		a.Prefs[slug] = p
	}
	return p
}

// device returns nil for an unknown account or an unenrolled company.
func (a *Account) device(slug string) *Device {
	if a == nil {
		return nil
	}
	return a.Devices[slug]
}

// devicesOf lists the companies this computer is registered in at one server,
// or at all of them ("").
func (a *Account) devicesOf(address string) (slugs []string) {
	for slug, dev := range a.Devices {
		if address == "" || dev.Company.Origin() == address {
			slugs = append(slugs, slug)
		}
	}
	return
}

// active is the account in use; nil without one.
func (st *State) active() (string, *Account) { return st.Active, st.Accounts[st.Active] }

// activeAccount is the id of the account in use, "" without one.
func (e *Engine) activeAccount() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.st.Active
}

// deviceKey is the vault key of a device's bearer.
func deviceKey(account, slug string) string { return "device." + account + "." + slug }
