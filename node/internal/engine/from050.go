package engine

import (
	"context"
	"errors"

	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

// The bridge from mm 0.5.0, the only mm with version 1 of the state. It knew
// one site, with one refresh token per account, and companies that could have
// addresses of their own. On the day those addresses became servers, each one
// started with a copy of the site's sign-ins, so each takes that token once
// and gives its own. An account whose companies were all at the site's
// address goes the same way, with one server.
//
// Nothing else reads this: a company at another address than its server is
// refused (remote.Site.Companies), and version 2 is never converted.
//
// Delete with the other half of the bridge (docs/mm-releases.md): this file,
// its test, Server.From050, Account.Home050 and the calls to them.

const stateVersion = 2

// key050 is where mm 0.5.0 kept the account's refresh token.
func key050(account string) string { return "refresh." + account }

// convert050 gives each account its servers. Nothing is asked and nothing is
// written here: the first change saves it, and until then a restart converts
// again.
func (st *State) convert050() {
	if st.Version >= stateVersion {
		return
	}
	st.Version = stateVersion
	for _, a := range st.Accounts {
		a.Servers, a.Home050 = nil, true
		add := func(address string) {
			if address != "" && a.server(address) == nil {
				a.Servers = append(a.Servers, &Server{Site: address, Identity: a.Identity, SignedIn: a.SignedIn, From050: a.SignedIn})
			}
		}
		for _, c := range a.Companies {
			add(c.Origin())
			if p := a.Prefs[c.Slug]; p != nil {
				p.Server = c.Origin()
			}
		}
		if len(a.Companies) == 0 {
			add(st.Site)
		}
		if len(a.Servers) != 1 || a.Servers[0].Site != st.Site {
			continue
		}
		// The site itself: companies that are not listed now were there too.
		for _, p := range a.Prefs {
			p.Server = st.Site
		}
		a.Servers[0].Left = !a.SignedIn && len(a.Companies) == 0 // mm logout
	}
	if a := st.Accounts[st.Active]; a != nil {
		st.Site = a.site()
	}
}

// refresh050 trades the token of mm 0.5.0 for a session of this server. The
// token stays until every server answered.
func (e *Engine) refresh050(ctx context.Context, account, address string, oidc *remote.OIDC) (remote.Tokens, error) {
	e.mu.Lock()
	a := e.st.Accounts[account]
	waiting := a != nil && a.server(address) != nil && a.server(address).From050
	e.mu.Unlock()
	if !waiting {
		return remote.Tokens{}, ErrSignedOut
	}
	old, err := e.opt.Vault.Get(key050(account))
	if errors.Is(err, vault.ErrNotFound) {
		return remote.Tokens{}, ErrSignedOut
	}
	if err != nil {
		return remote.Tokens{}, err
	}
	return oidc.Refresh(ctx, old)
}

// answered050 records that a server took or refused the token of mm 0.5.0, or
// was left. After the last one the token is deleted.
func (e *Engine) answered050(account, address string) {
	e.mu.Lock()
	a, waiting, last := e.st.Accounts[account], false, false
	if a != nil {
		for _, s := range a.Servers {
			if s.Site == address && s.From050 {
				s.From050, last = false, true
				e.saveLocked()
			}
			waiting = waiting || s.From050
		}
	}
	e.mu.Unlock()
	if last && !waiting {
		if err := e.opt.Vault.Delete(key050(account)); err != nil {
			e.logf("mm: could not delete the old refresh token: %v", err)
		}
	}
}

// home050 finds the home of an account that came from 0.5.0: the only server
// that lists this computer in its personal area already. While one did not
// answer mm waits; if none or several do, the person chooses.
func (e *Engine) home050(ctx context.Context, account string, answered map[string]listing) {
	e.mu.Lock()
	a := e.st.Accounts[account]
	open := a.Home050 && len(answered) > 0
	for _, s := range a.present() {
		if _, ok := answered[s.Site]; s.SignedIn && !ok {
			open = false
		}
	}
	device := a.PersonalDevice
	e.mu.Unlock()
	if !open {
		return
	}
	var know []string
	for address, l := range answered {
		ok, err := l.site.PersonalKnows(ctx, l.access, device)
		if err != nil {
			e.logf("mm: personal area of %s: %v", address, err)
			return
		}
		if ok {
			know = append(know, address)
		}
	}
	e.mu.Lock()
	a.Home050 = false
	if len(know) == 1 {
		a.Home = know[0]
	}
	e.saveLocked()
	e.mu.Unlock()
	e.personalChanged()
	e.Bus.Publish("account", e.Status())
}
