package engine

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

type hubProxies struct {
	mu     sync.Mutex
	active map[*HubProxy]bool // value says whether the lease holds an SSE slot
	// stopped, when set by a test, runs after endBindings has stopped the
	// matching runners and leases and released mu.
	stopped func(account, slug string)
}

// HubProxy is an account-bound lease; the bearer stays inside the engine.
// MCP hub calls hold one too.
type HubProxy struct {
	engine                *Engine
	account, slug, bearer string
	dev                   *Device
	Company               remote.Company
	ctx                   context.Context
	cancel                context.CancelFunc
	// asDevice, when set, is the device's own hub session that replaces the
	// caller's session_id: a personal session acting without presence.
	asDevice string
	// personalFolder is the folder name sent with a personal session
	// identity; the hub shows it to the owner only.
	personalFolder string
}

var ErrHubProxyAccountChanged = errors.New("active signed-in account changed")

// ErrVaultUnavailable is returned when the vault fails to read a device
// bearer, as opposed to the bearer being absent. It carries no detail of
// the backend error.
var ErrVaultUnavailable = errors.New("the device credential could not be read from the vault")

// binding identifies the account sign-in and device bearer generation a
// credential was read under.
type binding struct {
	dev          *Device
	accountEpoch uint64
	deviceEpoch  uint64
}

// bindingLocked returns the current binding of slug for account, which must
// be the active, signed-in account and not being deactivated, with a live
// device for slug. mu must be held.
//
// Every transition that ends a binding changes this state under mu (sign-out
// and deactivation move the account epoch, device removal retires the device,
// bearer replacement stores the new bearer and then moves the device epoch)
// and only then calls endBindings. A credential read between two calls that
// return the same binding is therefore current, and a holder registered
// under its own lock before the transition is cancelled by it.
func (e *Engine) bindingLocked(account, slug string) (binding, error) {
	a := e.st.Accounts[account]
	if account != e.st.Active || a == nil || !a.SignedIn || a.leaving {
		return binding{}, ErrHubProxyAccountChanged
	}
	_, allowed := a.company(slug)
	dev := a.Devices[slug]
	if !allowed || dev == nil || dev.Retired {
		return binding{}, ErrSessionNotFound
	}
	return binding{dev: dev, accountEpoch: a.epoch, deviceEpoch: dev.epoch}, nil
}

// OpenHubProxy registers a lease without waiting for op. It reads the bearer
// between two bindingLocked checks and registers under proxies.mu, which
// stopHubProxies takes after the transition, so a lease is either refused or
// cancelled.
func (e *Engine) OpenHubProxy(ctx context.Context, accountID, slug string) (*HubProxy, error) {
	e.mu.Lock()
	b, err := e.bindingLocked(accountID, slug)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	bearer, err := e.opt.Vault.Get(deviceKey(accountID, slug))
	if err != nil && !errors.Is(err, vault.ErrNotFound) {
		return nil, ErrVaultUnavailable
	}
	if err != nil || bearer == "" {
		return nil, ErrSessionNotFound
	}

	e.proxies.mu.Lock()
	defer e.proxies.mu.Unlock()
	e.mu.Lock()
	now, err := e.bindingLocked(accountID, slug)
	company := b.dev.Company
	e.mu.Unlock()
	if err != nil || now != b {
		return nil, ErrHubProxyAccountChanged
	}
	ctx, cancel := context.WithCancel(ctx)
	p := &HubProxy{engine: e, account: accountID, slug: slug, bearer: bearer, dev: b.dev, Company: company, ctx: ctx, cancel: cancel}
	if e.proxies.active == nil {
		e.proxies.active = make(map[*HubProxy]bool)
	}
	e.proxies.active[p] = false
	return p, nil
}

func (p *HubProxy) StartStream() bool {
	store := &p.engine.proxies
	store.mu.Lock()
	defer store.mu.Unlock()
	if p.ctx.Err() != nil {
		return false
	}
	if store.active[p] {
		return true
	}
	per, total := 0, 0
	for lease, streaming := range store.active {
		if streaming && lease.ctx.Err() == nil {
			total++
			if lease.slug == p.slug {
				per++
			}
		}
	}
	if per >= 8 || total >= 32 {
		return false
	}
	store.active[p] = true
	return true
}

func (p *HubProxy) Close() {
	p.cancel()
	store := &p.engine.proxies
	store.mu.Lock()
	defer store.mu.Unlock()
	delete(store.active, p)
}

// endBindings stops the inbox runners and cancels the hub proxy leases of
// account (of one slug, or all when slug is empty). Every transition that
// ends a binding calls it as soon as the transition is visible in state under
// mu, before any further file or network work; see bindingLocked.
func (e *Engine) endBindings(account, slug string) {
	if slug == "" {
		e.runners.stopAccount(account)
	} else {
		e.runners.stop(account, slug)
	}
	e.stopHubProxies(account, slug)
}

// stopHubProxies cancels the leases of account (of one slug, or all when
// slug is empty).
func (e *Engine) stopHubProxies(account, slug string) {
	e.proxies.mu.Lock()
	for p := range e.proxies.active {
		if p.account == account && (slug == "" || slug == p.slug) {
			p.cancel()
		}
	}
	stopped := e.proxies.stopped
	e.proxies.mu.Unlock()
	if stopped != nil {
		stopped(account, slug)
	}
}

func (p *HubProxy) Context() context.Context { return p.ctx }

func (p *HubProxy) credential() deviceCred {
	return deviceCred{account: p.account, dev: p.dev, company: p.Company, bearer: p.bearer}
}

func (p *HubProxy) Do(r *http.Request) (*http.Response, error) {
	r = r.WithContext(p.ctx)
	r.Header.Set("Authorization", "Bearer "+p.bearer)
	client := *p.engine.hub.HTTP
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	timeout := p.engine.opt.HubProxyHeaderTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	timer := time.AfterFunc(timeout, p.cancel)
	defer timer.Stop()
	return client.Do(r)
}

func (p *HubProxy) ContainsBearer(data []byte) bool { return bytes.Contains(data, []byte(p.bearer)) }

// BearerOverlap is how many trailing bytes of a scanned chunk a stream must
// hold back and scan again with the next chunk, so that a bearer split
// across chunks is still found.
func (p *HubProxy) BearerOverlap() int { return max(len(p.bearer)-1, 0) }

// PersonLease pins a read without an explicit account to the current sign-in,
// or resolves an active Space Pass joined on this machine (even without a Site).
// Mutations require the desktop's Megamind-Account header at the API boundary
// unless the target slug is a guest Space Pass.
func (e *Engine) PersonLease(ctx context.Context, account, slug string) (*HubProxy, error) {
	if e.IsGuestPass(slug) {
		return e.openPassProxy(ctx, slug)
	}
	if account == "" {
		e.mu.Lock()
		account = e.st.Active
		e.mu.Unlock()
	}
	return e.OpenHubProxy(ctx, account, slug)
}
