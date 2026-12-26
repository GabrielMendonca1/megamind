package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"megamind/node/internal/agentfiles"
	"megamind/node/internal/remote"
)

// Servers of an account. A person is one account on this computer, with
// companies that come from several Megamind servers, each with its own
// accounts, sign-in and address. A server is trusted for its own companies
// only: a company is reached at the address of the server that lists it
// (remote.Site.Companies checks it), so Company.Origin is its server.

// Server is one address the account signed in to.
type Server struct {
	Site string `json:"site"`
	// Identity is the person's account at this server. Another server may
	// know the same person by another id and e-mail.
	Identity remote.Identity `json:"identity"`
	SignedIn bool            `json:"signed_in"`
	// Left: the person signed out of it. It stays only so that a new sign-in
	// with the same identity finds this account.
	Left bool `json:"left,omitempty"`
	// Error is why the server's last sync failed, why it ended the session,
	// or which of its companies are refused.
	Error string `json:"error,omitempty"`
	// From050: its session is still the token mm 0.5.0 left (from050.go).
	From050 bool `json:"from_050,omitempty"`
}

var (
	// ErrUnknownServer means the account is not signed in to that address.
	ErrUnknownServer = errors.New("this account is not signed in to that server (mm status lists them)")
	errNoHome        = errors.New("personal sessions stay on this computer: mm home <server address> chooses a server for them")
)

// server returns the account's entry for an address, unless it was left.
func (a *Account) server(site string) *Server {
	for _, s := range a.Servers {
		if s.Site == site && !s.Left {
			return s
		}
	}
	return nil
}

// serving is the server of a company, when the account is signed in to it.
func (a *Account) serving(c remote.Company) *Server {
	if s := a.server(c.Origin()); s != nil && s.SignedIn {
		return s
	}
	return nil
}

func (a *Account) present() (out []*Server) {
	for _, s := range a.Servers {
		if !s.Left {
			out = append(out, s)
		}
	}
	return
}

func (a *Account) signedIn() []*Server {
	return slices.DeleteFunc(a.present(), func(s *Server) bool { return !s.SignedIn })
}

// settle derives what the account shows from its servers: it is signed in
// while one of them is, and has the name and e-mail of the first.
func (a *Account) settle() {
	was := a.SignedIn
	a.SignedIn = slices.ContainsFunc(a.Servers, func(s *Server) bool { return s.SignedIn })
	if was && !a.SignedIn {
		a.epoch++
	}
	if on := a.present(); len(on) > 0 {
		a.Identity.Email, a.Identity.Name = on[0].Identity.Email, on[0].Identity.Name
	}
}

// signIn records a sign-in at one server.
func (a *Account) signIn(site string, id remote.Identity) {
	a.Servers = slices.DeleteFunc(a.Servers, func(s *Server) bool { return s.Site == site && s.Left })
	s := a.server(site)
	if s == nil {
		s = &Server{Site: site}
		a.Servers = append(a.Servers, s)
	}
	s.Identity, s.SignedIn, s.Error = id, true, ""
	a.settle()
}

// signInAs says which account on this computer a sign-in belongs to
// (docs/client-daemon.md, "Another server or another person").
func (st *State) signInAs(site, id string) string {
	at := func(a *Account, live bool) bool {
		return slices.ContainsFunc(a.Servers, func(s *Server) bool { return s.Site == site && s.Identity.ID == id && (s.SignedIn || !live) })
	}
	active := st.Accounts[st.Active]
	if active != nil && at(active, false) {
		return st.Active
	}
	for _, live := range []bool{true, false} {
		if !live && active != nil && active.server(site) == nil {
			return st.Active // a server the active account does not use yet: add it
		}
		for _, key := range sortedKeys(st.Accounts) {
			if at(st.Accounts[key], live) {
				return key
			}
		}
	}
	// A new account. Its key here is its id at this server, unless another
	// server's person already has that id.
	for key := id; ; key = "acc_" + strings.ToLower(rand.Text())[:20] {
		if st.Accounts[key] == nil {
			return key
		}
	}
}

// endpoint is one server as mm talks to it.
type endpoint struct {
	oidc *remote.OIDC
	site *remote.Site
	// refresh serializes token refreshes at this server.
	refresh sync.Mutex
}

func (e *Engine) at(address string) (*endpoint, error) {
	e.imu.Lock()
	defer e.imu.Unlock()
	if ep := e.endpoints[address]; ep != nil {
		return ep, nil
	}
	oidc, err := remote.NewOIDC(address, e.opt.HTTP)
	if err != nil {
		return nil, err
	}
	oidc.Now = e.opt.Now
	ep := &endpoint{oidc: oidc, site: &remote.Site{Issuer: address, HTTP: e.opt.HTTP}}
	e.endpoints[address] = ep
	return ep, nil
}

// loginAddress is the server of a sign-in that names none: of the active
// account the first that needs it, else the first; without one the configured
// server, then the last used.
func (e *Engine) loginAddress() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := e.st.Accounts[e.st.Active]; a != nil {
		for _, s := range a.present() {
			if !s.SignedIn {
				return s.Site
			}
		}
		return a.site()
	}
	if e.opt.Site != "" {
		return e.opt.Site
	}
	return e.st.Site
}

// home is the server of the personal sessions, or nil.
func (a *Account) home() *Server { return a.server(a.Home) }

// site is the one address for a client that knows only one: the first server.
func (a *Account) site() string {
	if on := a.present(); len(on) > 0 {
		return on[0].Site
	}
	return ""
}

// signedInTo lists the addresses the active account is signed in to, the home first.
func (e *Engine) signedInTo() (out []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := e.st.Accounts[e.st.Active]; a != nil {
		for _, s := range a.signedIn() {
			out = append(out, s.Site)
		}
		slices.SortStableFunc(out, func(x, y string) int {
			switch a.Home {
			case x:
				return -1
			case y:
				return 1
			}
			return 0
		})
	}
	return
}

// gather asks every server at once.
func gather[T any](servers []string, ask func(address string) T) []T {
	out := make([]T, len(servers))
	var waiting sync.WaitGroup
	for i, address := range servers {
		waiting.Go(func() { out[i] = ask(address) })
	}
	waiting.Wait()
	return out
}

// listing is what one server answered to a sync.
type listing struct {
	address, access string
	site            *remote.Site
	companies       []remote.Company
	err             error
}

// list asks one server for the account's companies. A refused session ends
// here, at that server only.
func (e *Engine) list(ctx context.Context, account, address string) (l listing) {
	l.address = address
	ep, err := e.at(address)
	if err != nil {
		l.err = err
		return
	}
	l.site = ep.site
	if l.access, l.err = e.accessToken(ctx, account, address); l.err == nil {
		l.companies, l.err = l.site.Companies(ctx, l.access)
		if remote.HTTPStatus(l.err) == http.StatusUnauthorized {
			// The cached access token may be stale (clock jump, server
			// restart): refresh once before believing the server. Only a
			// refresh it rejects, or a second 401 with a fresh token, ends
			// the session.
			if l.access, l.err = e.freshAccessToken(ctx, account, address, l.access); l.err == nil {
				l.companies, l.err = l.site.Companies(ctx, l.access)
				if remote.HTTPStatus(l.err) == http.StatusUnauthorized {
					l.err = fmt.Errorf("%w (%v)", ErrSignedOut, l.err)
				}
			}
		}
	}
	if errors.Is(l.err, ErrSignedOut) {
		e.serverSignedOut(account, address, l.err)
	}
	return
}

// take puts the companies of the servers that answered in the account and
// returns the devices to drop. Servers that did not answer keep theirs. A
// slug belongs to the server that has it: the second one is refused.
func (a *Account) take(answered map[string]listing) (stale []string) {
	owner := map[string]string{}
	for _, c := range a.Companies {
		owner[c.Slug] = c.Origin()
	}
	for slug, dev := range a.Devices {
		owner[slug] = dev.Company.Origin()
	}
	companies := []remote.Company{}
	for _, s := range a.present() {
		l, ok := answered[s.Site]
		if !ok {
			for _, c := range a.Companies {
				if c.Origin() == s.Site {
					companies = append(companies, c)
				}
			}
			continue
		}
		var refused []string
		for _, c := range l.companies {
			if o := owner[c.Slug]; o != "" && o != s.Site {
				refused = append(refused, fmt.Sprintf("company %q of %s is left out: this computer already has a company %q of %s", c.Slug, s.Site, c.Slug, o))
				continue
			}
			owner[c.Slug] = s.Site
			companies = append(companies, c)
		}
		s.Error = strings.Join(refused, "; ")
	}
	a.Companies = companies
	for _, c := range companies {
		// Folders chosen for a company of the same name at another server.
		if p := a.Prefs[c.Slug]; p != nil && p.Server != c.Origin() {
			delete(a.Prefs, c.Slug)
		}
	}
	for slug, dev := range a.Devices {
		// A retired device is one whose removal a restart interrupted:
		// finish it here and enroll a new device below.
		c, ok := a.company(slug)
		if !ok || dev.Retired || c.MCPURL != dev.Company.MCPURL || c.APIPrefix != dev.Company.APIPrefix {
			stale = append(stale, slug)
		}
	}
	return stale
}

// serverSignedOut records that a server ended this account's session (refresh
// rejected, or 401 with a fresh token). It never self-revokes devices or
// removes Agent files: only an explicit mm logout or mm switch does that
// (alignment §13). Device bearers stay valid at the companies, so open panes
// keep working; mm only needs mm login again to talk to the server. Until
// then mm itself grants no hub proxy lease or MCP hub call for its companies
// and runs no inbox runner for them. Other servers do not notice.
func (e *Engine) serverSignedOut(account, address string, cause error) {
	var slugs []string
	e.mu.Lock()
	if a := e.st.Accounts[account]; a != nil {
		if s := a.server(address); s != nil {
			s.SignedIn, s.Error = false, "signed out by the server: run mm login "+address
		}
		a.settle()
		for slug, dev := range a.Devices {
			if dev.Company.Origin() == address {
				dev.epoch++
				slugs = append(slugs, slug)
			}
		}
	}
	delete(e.access, refreshKey(account, address))
	e.saveLocked()
	e.mu.Unlock()
	for _, slug := range slugs {
		e.endBindings(account, slug)
	}
	e.answered050(account, address)
	e.logf("mm: session ended at %s (%v): run mm login %s; devices kept", address, cause, address)
	e.Bus.Publish("account", e.Status())
}

// restoreSignIns signs in again, when mm starts, to the servers whose refresh
// token is still in the vault. A refused one never is: it is deleted before it
// is sent. mm 0.6.0 took a Keychain that did not answer for a missing token and
// left people signed out with a good one. The next sync asks the server.
func (e *Engine) restoreSignIns() {
	type lost struct{ account, site string }
	var out []lost
	e.mu.Lock()
	for id, a := range e.st.Accounts {
		for _, s := range a.present() {
			if !s.SignedIn {
				out = append(out, lost{id, s.Site})
			}
		}
	}
	e.mu.Unlock()
	for _, l := range out {
		if _, err := e.opt.Vault.Get(refreshKey(l.account, l.site)); err != nil {
			continue
		}
		e.mu.Lock()
		if a := e.st.Accounts[l.account]; a != nil {
			if s := a.server(l.site); s != nil && !s.SignedIn {
				s.SignedIn, s.Error = true, ""
				a.settle()
				e.saveLocked()
				e.logf("mm: %s: signed in again with the token mm still had", l.site)
			}
		}
		e.mu.Unlock()
	}
}

// leave signs out of one server: its devices are revoked and its files
// deleted. op must be held.
func (e *Engine) leave(ctx context.Context, account, address string) error {
	e.mu.Lock()
	a := e.st.Accounts[account]
	var slugs []string
	for slug, dev := range a.Devices {
		if dev.Company.Origin() == address {
			slugs = append(slugs, slug)
		}
	}
	e.mu.Unlock()
	for _, slug := range slugs {
		e.dropDevice(account, slug, true)
	}
	e.mu.Lock()
	a.forget(a.server(address))
	a.settle()
	delete(e.access, refreshKey(account, address))
	personal := len(a.Companies) == 0
	e.saveLocked()
	e.mu.Unlock()
	e.answered050(account, address)
	err := e.opt.Vault.Delete(refreshKey(account, address))
	if personal {
		err = errors.Join(err, e.files.Activate(agentfiles.Active{Personal: true}))
	}
	e.personalChanged()
	e.Bus.Publish("account", e.Status())
	e.Bus.Publish("companies", e.Companies())
	e.revokePending(ctx)
	return err
}

// canRefresh is nil when one server still gives the account a token. A server
// that refuses is signed out; the others decide.
func (e *Engine) canRefresh(ctx context.Context, account string, a *Account) error {
	e.mu.Lock()
	on := a.signedIn()
	e.mu.Unlock()
	err := ErrSignInRequired
	for _, s := range on {
		_, cause := e.accessToken(ctx, account, s.Site)
		if cause == nil {
			return nil
		}
		if errors.Is(cause, ErrSignedOut) {
			e.serverSignedOut(account, s.Site, cause)
		} else {
			err = cause
		}
	}
	return err
}

// forget drops what the account knows from a server the person left.
func (a *Account) forget(s *Server) {
	s.SignedIn, s.Left, s.Error = false, true, ""
	a.Companies = slices.DeleteFunc(a.Companies, func(c remote.Company) bool { return c.Origin() == s.Site })
}

// SetHome chooses the server that receives the personal sessions, "" for none.
// The old one forgets this computer. mm never chooses by itself: what a person
// does outside a company is not for that company's server.
func (e *Engine) SetHome(ctx context.Context, address string) error {
	e.op.Lock()
	defer e.op.Unlock()
	e.mu.Lock()
	a := e.st.Accounts[e.st.Active]
	if a == nil || address != "" && a.server(address) == nil {
		e.mu.Unlock()
		return ErrUnknownServer
	}
	old, device := a.Home, a.PersonalDevice
	a.Home = address
	err := e.saveLocked()
	e.mu.Unlock()
	if old != address && device != "" {
		e.personalMu.Lock() // after a report on its way
		defer e.personalMu.Unlock()
		if t, err := e.siteTargetAt(ctx, old); err == nil {
			if err := t.site.PersonalForget(ctx, t.access, device); err != nil {
				e.logf("mm: %s still lists this computer's personal sessions: %v", old, err)
			}
		}
	}
	e.personalChanged()
	wake(e.homeKick)
	e.Bus.Publish("account", e.Status())
	return err
}

// foreignFolders tells whether a folder is in a project of a company of
// another server than the active account's home, also one the person left:
// what happens there is not for the home to see.
func (e *Engine) foreignFolders() func(cwd string) bool {
	var folders []string
	e.mu.Lock()
	if a := e.st.Accounts[e.st.Active]; a != nil {
		for _, p := range a.Prefs {
			if p.Server != a.Home {
				folders = slices.AppendSeq(folders, maps.Values(p.Projects))
			}
		}
	}
	e.mu.Unlock()
	return func(cwd string) bool {
		return slices.ContainsFunc(folders, func(folder string) bool { return within(cwd, folder) })
	}
}

// accountAt is the person's id at the server of c, or "".
func (e *Engine) accountAt(account string, c remote.Company) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := e.st.Accounts[account]; a != nil {
		if s := a.serving(c); s != nil {
			return s.Identity.ID
		}
	}
	return ""
}

// inReach reports whether a session is the business of the company c: it uses
// c, or belongs to the same server (a personal session, to the home).
func (e *Engine) inReach(s *localSessionState, c remote.Company) bool {
	if s.usesHub(c.Slug) {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	a := e.st.Accounts[s.account]
	if a == nil {
		return false
	}
	if s.company == "" {
		return a.Home == c.Origin()
	}
	own, ok := a.company(s.company)
	return ok && own.Origin() == c.Origin()
}

// refreshKey is the vault key of the account's session at one server.
func refreshKey(account, address string) string {
	sum := sha256.Sum256([]byte(address))
	return "refresh." + account + "." + hex.EncodeToString(sum[:16])
}
