package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"megamind/node/internal/remote"
)

const AccountBoundCompanyWrites = "account_bound_company_writes_v1"

// StatusView is GET /v1/status and `mm status`.
type StatusView struct {
	Autostart          AutostartView     `json:"autostart"`
	Features           []string          `json:"features"`
	Version            string            `json:"version"`
	PID                int               `json:"pid"`
	Root               string            `json:"root"`
	Vault              string            `json:"vault"`
	Site               string            `json:"site,omitempty"`
	SignedIn           bool              `json:"signed_in"`
	Account            *remote.Identity  `json:"account"`
	Login              LoginStatus       `json:"login"`
	Companies          int               `json:"companies"`
	PendingRevocations int               `json:"pending_revocations"`
	AppSubscribers     int               `json:"app_subscribers"`
	Streams            map[string]string `json:"streams"`
}

// Status reports the engine state.
func (e *Engine) Status() StatusView {
	e.mu.Lock()
	v := StatusView{Features: []string{"sessions_v1", "context_v1", "local_messages_v1", "mcp_v1", "hub_proxy_v1", "hub_proxy_v2", "chat_person_v1", "spaces_v1", "person_requests_v1", "space_pass_v1", "outbox_v1", "account_outbox_v1", "usage_v1", "agent_providers_v1", AccountBoundCompanyWrites, SpaceSessionsFeature}, Version: Version, PID: os.Getpid(), Root: e.opt.Layout.Root, Vault: e.opt.Vault.Name(), Site: e.st.Site,
		Login: e.login, PendingRevocations: len(e.st.Pending)}
	if v.Site == "" {
		e.imu.Lock()
		v.Site = e.opt.Site
		e.imu.Unlock()
		if v.Site == "" {
			v.Site = releaseDefaultSite()
		}
	}
	if v.Login.State == "" {
		v.Login.State = "idle"
	}
	if a := e.st.Accounts[e.st.Active]; a != nil {
		id := a.Identity
		v.Account, v.SignedIn, v.Companies = &id, a.SignedIn, len(a.Companies)
	}
	now := e.opt.Now()
	for _, p := range e.st.Passes {
		if now.Before(p.ExpiresAt) {
			v.Companies++
		}
	}
	e.mu.Unlock()
	v.AppSubscribers = e.Bus.Handlers()
	v.Streams = e.runners.states()
	v.Autostart = e.autostartView()
	return v
}

// CompanyScope restricts a temporary guest Space Pass entry to one Space.
type CompanyScope struct {
	SpaceID   string `json:"space_id"`
	SpaceName string `json:"space_name,omitempty"`
}

// CompanyView is one company of the active account (or a joined Space Pass).
type CompanyView struct {
	Slug       string            `json:"slug"`
	Name       string            `json:"name"`
	Role       string            `json:"role"`
	Origin     string            `json:"origin"`
	APIPrefix  string            `json:"api_prefix"`
	MCPURL     string            `json:"mcp_url"`
	EventsURL  string            `json:"events_url"`
	Enrolled   bool              `json:"enrolled"`
	User       string            `json:"user,omitempty"`
	DeviceID   string            `json:"device_id,omitempty"`
	ConfigPath string            `json:"config_path,omitempty"`
	AutoOpen   string            `json:"auto_open"`
	BaseFolder string            `json:"base_folder,omitempty"`
	Projects   map[string]string `json:"projects"`
	ScanRoots  []string          `json:"scan_roots,omitempty"`
	Stream     string            `json:"stream,omitempty"`
	ExpiresAt  *time.Time        `json:"expires_at,omitempty"`
	Scope      *CompanyScope     `json:"scope,omitempty"`
	// SyncError is the last sync failure for this company: route, HTTP
	// status and hub code. Empty after a good sync.
	SyncError string `json:"sync_error,omitempty"`
	// DirectoryState is the site's delivery state of this membership to
	// the hub (sync_state of GET /api/me/companies): ready, pending,
	// link_required or failed. Omitted when the site does not report it
	// (older sites) and for Space Passes. Enrolled stays the device fact.
	DirectoryState string `json:"directory_state,omitempty"`
	// Features is what this company's hub announced in its last hello
	// (for example space_sessions_v1). Empty until a hello succeeded.
	Features []string `json:"features"`
}

// Companies lists the active account's companies with local prefs, plus active
// temporary Space Passes joined across external hubs.
func (e *Engine) Companies() []CompanyView {
	streams := e.runners.states()
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []CompanyView{}
	if a := e.st.Accounts[e.st.Active]; a != nil {
		for _, c := range a.Companies {
			v := CompanyView{Slug: c.Slug, Name: c.DisplayName(), Role: c.Role, Origin: c.Origin(), APIPrefix: c.APIPrefix, MCPURL: c.MCPURL,
				EventsURL: c.EventsURL, AutoOpen: "projects", Projects: map[string]string{}, Stream: streams[c.Slug], SyncError: e.syncErrors[e.st.Active][c.Slug],
				DirectoryState: c.DirectoryState(), Features: e.hubFeatureList(e.st.Active, c.Slug)}
			if d := a.Devices[c.Slug]; d != nil && !d.Retired {
				v.Enrolled, v.User, v.DeviceID = true, d.User, d.DeviceID
				v.ConfigPath = e.files.ConfigPath(e.st.Active, c.Slug)
			}
			if p := a.Prefs[c.Slug]; p != nil {
				v.AutoOpen, v.BaseFolder = p.AutoOpen, p.BaseFolder
				v.ScanRoots = append([]string(nil), p.ScanRoots...)
				for k, f := range p.Projects {
					v.Projects[k] = f
				}
			}
			out = append(out, v)
		}
	}
	now := e.opt.Now()
	for _, p := range e.st.Passes {
		if now.Before(p.ExpiresAt) {
			out = append(out, passCompanyView(p))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

// AccountView is one site account known on this machine.
type AccountView struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	Name     string `json:"name"`
	Active   bool   `json:"active"`
	SignedIn bool   `json:"signed_in"`
	// Companies is the number of companies from the last sync of the account.
	Companies int `json:"companies"`
}

// Accounts lists the accounts known on this machine, the active one first.
func (e *Engine) Accounts() []AccountView {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []AccountView{}
	for id, a := range e.st.Accounts {
		out = append(out, AccountView{ID: id, Email: a.Identity.Email, Name: a.Identity.Name, Active: id == e.st.Active,
			SignedIn: a.SignedIn, Companies: len(a.Companies)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		if out[i].Email != out[j].Email {
			return out[i].Email < out[j].Email
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ProjectView is a catalog project with its local folder.
type ProjectView struct {
	remote.Project
	Folder string `json:"folder,omitempty"`
}

// Projects reads the hub catalog with the device bearer and joins the
// local folder map.
func (e *Engine) Projects(ctx context.Context, slug string) ([]ProjectView, error) {
	return e.projects(ctx, slug, true)
}

func (e *Engine) projects(ctx context.Context, slug string, handleDenial bool) ([]ProjectView, error) {
	e.mu.Lock()
	active := e.st.Active
	e.mu.Unlock()
	lease, err := e.OpenHubProxy(ctx, active, slug)
	if errors.Is(err, ErrVaultUnavailable) {
		return nil, fmt.Errorf("company %q: %w", slug, err)
	}
	if err != nil {
		return nil, fmt.Errorf("company %q is not connected on this computer", slug)
	}
	defer lease.Close()
	cred := lease.credential()
	catalog, err := e.hub.Projects(lease.ctx, cred.company, cred.bearer)
	if handleDenial && remote.Denied(err) {
		e.hubDenied(cred.account, slug, cred.bearer)
	}
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.st.Active != cred.account {
		return nil, errors.New("the account changed")
	}
	prefs := e.st.Accounts[cred.account].Prefs[slug]
	out := make([]ProjectView, 0, len(catalog))
	for _, p := range catalog {
		v := ProjectView{Project: p}
		if prefs != nil {
			v.Folder = prefs.Projects[p.ID]
		}
		out = append(out, v)
	}
	return out, nil
}

// deviceCred is a device credential of the active account with the company
// copied under mu, which guards Device.Company.
type deviceCred struct {
	account string
	dev     *Device
	company remote.Company
	bearer  string
}

// byeDevice reads the active account's credential for slug so that a
// closing session can say bye. It refuses a signed-out account, a device
// being removed, and a bearer read across a sign-out or a replacement of the
// bearer. Unlike bindingLocked it serves an account being deactivated, whose
// sessions say bye after its leases ended; every other hub call takes a
// lease (OpenHubProxy).
func (e *Engine) byeDevice(slug string) (deviceCred, error) {
	notConnected := fmt.Errorf("company %q is not connected on this computer", slug)
	e.mu.Lock()
	account := e.st.Active
	a := e.st.Accounts[account]
	var dev *Device
	if a != nil && a.SignedIn {
		dev = a.Devices[slug]
	}
	live := dev != nil && !dev.Retired
	var accountEpoch, deviceEpoch uint64
	if live {
		accountEpoch, deviceEpoch = a.epoch, dev.epoch
	}
	e.mu.Unlock()
	if !live {
		return deviceCred{}, notConnected
	}
	bearer, err := e.opt.Vault.Get(deviceKey(account, slug))
	if err != nil {
		return deviceCred{}, err
	}
	e.mu.Lock()
	live = a.SignedIn && a.epoch == accountEpoch && !dev.Retired && dev.epoch == deviceEpoch
	company := dev.Company
	e.mu.Unlock()
	if !live {
		return deviceCred{}, notConnected
	}
	return deviceCred{account: account, dev: dev, company: company, bearer: bearer}, nil
}

// PrefsChange updates local routing prefs. Nil fields are unchanged; an
// empty BaseFolder clears it.
type PrefsChange struct {
	AutoOpen   *string   `json:"auto_open"`
	BaseFolder *string   `json:"base_folder"`
	ScanRoots  *[]string `json:"scan_roots"`
}

var (
	ErrAccountRequired = errors.New("expected Megamind account is required")
	ErrAccountChanged  = errors.New("active Megamind account changed; discard this operation")
)

// checkWriteAccountLocked is called with op held, as are the mutation and
// its side effects. Login, logout and account switching all take op.
func (e *Engine) checkWriteAccountLocked(expected string) error {
	if expected == "" {
		return ErrAccountRequired
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.st.Accounts[expected]
	if e.st.Active != expected || a == nil || !a.SignedIn {
		return ErrAccountChanged
	}
	return nil
}

// SetPrefs changes routing prefs, pushes §7 prefs and snapshots the response
// while the expected account is still active.
func (e *Engine) SetPrefs(ctx context.Context, expected, slug string, change PrefsChange) ([]CompanyView, error) {
	e.op.Lock()
	defer e.op.Unlock()
	if err := e.checkWriteAccountLocked(expected); err != nil {
		return nil, err
	}
	folder := ""
	if change.AutoOpen != nil && *change.AutoOpen != "projects" && *change.AutoOpen != "all" && *change.AutoOpen != "off" {
		return nil, errors.New("auto_open must be projects, all or off")
	}
	if change.BaseFolder != nil && *change.BaseFolder != "" {
		var err error
		if folder, err = CanonicalFolder(*change.BaseFolder); err != nil {
			return nil, err
		}
	}
	var roots []string
	if change.ScanRoots != nil {
		for _, root := range *change.ScanRoots {
			canonical, err := CanonicalFolder(root)
			if err != nil {
				return nil, err
			}
			roots = append(roots, canonical)
		}
	}
	account, err := e.updatePrefs(slug, folder, func(p *Prefs) {
		if change.ScanRoots != nil {
			p.ScanRoots = roots
		}
		if change.AutoOpen != nil {
			p.AutoOpen = *change.AutoOpen
		}
		if change.BaseFolder != nil {
			p.BaseFolder = folder
		}
	})
	if err != nil {
		return nil, err
	}
	if err := e.pushPrefs(ctx, account, slug); err != nil {
		return nil, err
	}
	return e.Companies(), nil
}

// MapProject maps project to a local folder; an empty folder unmaps it.
// The folder never leaves this computer; the next presence hello reports
// only the mapped project ids.
func (e *Engine) MapProject(expected, slug, project, folder string) (string, error) {
	e.op.Lock()
	defer e.op.Unlock()
	if err := e.checkWriteAccountLocked(expected); err != nil {
		return "", err
	}
	return e.mapProjectLocked(slug, project, folder)
}

func (e *Engine) mapProjectLocked(slug, project, folder string) (string, error) {
	if !remote.ProjectID.MatchString(project) {
		return "", fmt.Errorf("invalid project id %q", project)
	}
	canonical := ""
	if folder != "" {
		var err error
		if canonical, err = CanonicalFolder(folder); err != nil {
			return "", err
		}
	}
	account, err := e.updatePrefs(slug, canonical, func(p *Prefs) {
		if canonical == "" {
			delete(p.Projects, project)
		} else {
			p.Projects[project] = canonical
		}
	})
	if err == nil {
		e.runners.presenceNow(account, slug)
	}
	return canonical, err
}

func (e *Engine) updatePrefs(slug, folder string, change func(*Prefs)) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	account := e.st.Active
	a := e.st.Accounts[account]
	if a == nil {
		return "", ErrSignedOut
	}
	if _, ok := a.company(slug); !ok {
		return "", fmt.Errorf("unknown Megamind company %q", slug)
	}
	if folder != "" && ownedFolder(e.onboardOwnershipLocked(), slug, folder) {
		return "", errors.New("this folder belongs to another company or account")
	}
	previous := a.Prefs[slug]
	p := defaultPrefs()
	if previous != nil {
		*p = *previous
		p.Projects = maps.Clone(previous.Projects)
	}
	change(p)
	p.Dirty = true
	a.Prefs[slug] = p
	if err := e.saveLocked(); err != nil {
		if previous == nil {
			delete(a.Prefs, slug)
		} else {
			a.Prefs[slug] = previous
		}
		return "", err
	}
	return account, nil
}

func belongsToOther(a *Account, slug, folder string) bool {
	for other, p := range a.Prefs {
		if other == slug {
			continue
		}
		if samePath(p.BaseFolder, folder) {
			return true
		}
		for _, f := range p.Projects {
			if samePath(f, folder) {
				return true
			}
		}
	}
	return false
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

var windowsDrive = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// NativeFolder refuses network paths, NUL bytes and paths of another OS.
func NativeFolder(path string) bool {
	if strings.ContainsRune(path, 0) || strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//") ||
		strings.HasPrefix(path, `/\`) || strings.HasPrefix(path, `\/`) {
		return false
	}
	if runtime.GOOS == "windows" {
		return windowsDrive.MatchString(path) && !strings.Contains(path[2:], ":")
	}
	return filepath.IsAbs(path) && !strings.Contains(path, `\`)
}

// CanonicalFolder resolves symlinks and requires an existing local
// directory.
func CanonicalFolder(path string) (string, error) {
	if !NativeFolder(path) {
		return "", errors.New("the folder must be an absolute local path")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("folder unavailable: %w", err)
	}
	real, err = filepath.Abs(real)
	if err != nil || !NativeFolder(real) {
		return "", errors.New("the folder must be an absolute local path")
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return "", errors.New("not a folder")
	}
	return realFolderCase(real)
}

// OwnerConsentURL is the owner-consent entry (docs/owner-consent-entry.md):
// only for a company of the active account, only on its HTTPS origin, and
// only when origin is exactly that company origin.
func (e *Engine) OwnerConsentURL(slug, origin, client string) (string, error) {
	e.mu.Lock()
	a := e.st.Accounts[e.st.Active]
	var c remote.Company
	ok := false
	if a != nil {
		c, ok = a.company(slug)
	}
	e.mu.Unlock()
	if !ok {
		return "", errors.New("the company is no longer available")
	}
	endpoint, err := remote.SafeHTTPS(c.MCPURL)
	if err != nil || endpoint.Scheme+"://"+endpoint.Host != origin {
		return "", errors.New("origin is not this company's HTTPS origin")
	}
	u := &url.URL{Scheme: "https", Host: endpoint.Host, Path: "/static/owner-consent"}
	if client != "" {
		u.RawQuery = url.Values{"client": {client}}.Encode()
	}
	return u.String(), nil
}
