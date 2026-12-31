// Package engine is the Megamind client protocol on one machine: account
// session, company enrollment, Agent files, local folder mapping and the
// inbox_open command loop. The CLI and the local API both drive it.
package engine

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"megamind/node/internal/agentfiles"
	"megamind/node/internal/fsx"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

// Version is the mm build version.
var Version = "dev"

// ReleaseChannel is set by release.sh. Development builds leave it empty.
var ReleaseChannel string

// ErrNoSite means no site issuer is configured.
var ErrNoSite = errors.New("which server? use mm login <server address>, for example mm login megamind.acme.com")

// ErrSignedOut means the active account has no usable session.
var ErrSignedOut = errors.New("signed out of Megamind: run mm login")

// Options configures an Engine.
type Options struct {
	// ReadAutostart overrides the system detector, for tests.
	ReadAutostart func() AutostartView
	// HubProxyHeaderTimeout overrides the upstream proxy header timeout in tests.
	HubProxyHeaderTimeout time.Duration
	Layout                paths.Layout
	Vault                 vault.Vault
	HTTP                  *http.Client
	// Site is the server to sign in to when mm login names none
	// (MEGAMIND_DIRECTORY_URL, which a server's installer sets).
	Site string
	// Browser opens a URL in the system browser.
	Browser func(string) error
	// Launcher starts a headless Agent; nil disables the fallback.
	Launcher Launcher
	// Desk starts Agents as the person's terminals (herdr-core); nil starts
	// them headless.
	Desk Desk
	// ChildIdleClose is how long a child session that delivered stays idle
	// before mm closes it: 0 is DefaultChildIdleClose, negative never.
	ChildIdleClose time.Duration
	// TurnTextWait is how long the end of a Pi turn may wait for the turn's
	// text (waitForText in sessions.go); 0 shows it at once.
	TurnTextWait time.Duration
	// ProcessParent overrides the parent process lookup in tests.
	ProcessParent func(pid int) int
	// Hostname overrides the machine name used in device labels.
	Hostname string
	// MachineName replaces the OS machine-name lookup when Hostname is unset.
	MachineName func() string
	// Logf receives diagnostics; nil uses the standard logger.
	Logf func(string, ...any)
	// Now is the clock (tests).
	Now func() time.Time
	// SessionProcessBirth overrides OS process identity lookup in tests.
	SessionProcessBirth func(context.Context, int) (time.Time, error)
	// OnboardHome and OnboardFS override the local scan inputs in tests.
	OnboardHome string
	OnboardFS   OnboardFS
	// OutboxHold overrides the default 30 s auto-reply hold window in tests.
	OutboxHold time.Duration
	// OutboxTimer schedules an outbox auto-send after d; nil uses
	// time.AfterFunc. Tests fire it by hand instead of racing a real hold.
	OutboxTimer func(d time.Duration, f func()) Timer
}

// Timer is a scheduled call that can be cancelled (time.Timer satisfies it).
type Timer interface{ Stop() bool }

// Engine owns the state of one MEGAMIND_HOME root.
type Engine struct {
	opt   Options
	files *agentfiles.Files
	hub   *remote.Hub

	imu       sync.Mutex // guards endpoints
	endpoints map[string]*endpoint
	op        sync.Mutex // serializes protocol operations, like the App's serialize()
	mu        sync.Mutex // guards st and access
	st        *State
	// access caches the short-lived access token of each account at each
	// server, by refreshKey. It is never persisted.
	access map[string]remote.Tokens
	// status is what mm saw of each company, by account and slug
	// (company_sync.go). Not persisted.
	status map[[2]string]*companyStatus

	sessions   sessionStore
	delivery   deliveryState
	proxies    hubProxies
	outbox     outboxStore
	teams      teamStore
	hive       hiveState
	autostart  autostartCache
	agentPaths sync.Mutex                   // serializes headless launches with onboarding renames
	onboard    map[string]*savedOnboardPlan // guarded by op
	login      LoginStatus
	Bus        *Bus
	runners    *runners
	kick       chan struct{}
	// personalKick asks for a personal report now.
	personalKick chan struct{}
	// homeKick: a home was chosen, its commands need not wait for the next try.
	homeKick chan struct{}
	// personalMu keeps a change of the home and a report apart.
	personalMu sync.Mutex
	// deskAnyRoot lets tests use the Desk from a temporary root.
	deskAnyRoot bool
	// startedProcess and tmuxAttached replace the process table and tmux in
	// tests (session_opener.go); set both.
	startedProcess func(ctx context.Context, pid int) (startedProcess, error)
	tmuxAttached   func(ctx context.Context, socket, tty string) (bool, error)
	// bg tracks goroutines that touch state, so Run returns only after them.
	bg sync.WaitGroup
	// commands counts hub device commands executing (InFlight).
	commands atomic.Int32
	// sendingResults: sendTaskResults runs, one at a time.
	sendingResults atomic.Bool
}

// Look up the device name once, before publishing the first account.
// A fresh install doesn't need a system query (scutil on macOS) just to
// serve status. Only enrolled devices and personal reports use the name.
func (opt *Options) initHostname() {
	if opt.Hostname != "" {
		return
	}
	if opt.MachineName == nil {
		opt.MachineName = systemMachineName
	}
	opt.Hostname = opt.MachineName()
}

// New loads state and prepares the engine. It performs no network I/O.
func New(opt Options) (*Engine, error) {
	if opt.HTTP == nil {
		opt.HTTP = remote.NewHTTPClient()
	}
	if opt.Logf == nil {
		opt.Logf = log.Printf
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.OutboxHold <= 0 {
		opt.OutboxHold = defaultOutboxHold
	}
	if opt.Browser == nil {
		opt.Browser = OpenBrowser
	}
	for _, dir := range []string{opt.Layout.Root, opt.Layout.State, filepath.Join(opt.Layout.State, "local-inbox")} {
		if err := fsx.ProtectDir(dir); err != nil {
			return nil, err
		}
	}
	st, err := loadState(opt.Layout.StateFile())
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", opt.Layout.StateFile(), err)
	}
	if len(st.Accounts) != 0 {
		opt.initHostname()
	}
	e := &Engine{
		opt: opt, files: agentfiles.New(opt.Layout.Root), hub: &remote.Hub{HTTP: opt.HTTP}, st: st,
		endpoints: map[string]*endpoint{}, access: map[string]remote.Tokens{}, status: map[[2]string]*companyStatus{},
		Bus: NewBus(), sessions: newSessionStore(), outbox: outboxStore{items: map[string]*outboxEntry{}},
		kick: make(chan struct{}, 1), personalKick: make(chan struct{}, 1), homeKick: make(chan struct{}, 1), hive: newHiveState(),
	}
	e.runners = newRunners(e)
	e.gcLocalInboxes()
	e.loadStartedTasks()
	e.loadTeamRuns()
	e.loadTeamActs()
	return e, nil
}

// saveLocked persists state; e.mu must be held.
func (e *Engine) saveLocked() error {
	err := saveState(e.opt.Layout.StateFile(), e.st)
	if err != nil {
		e.logf("mm: could not save state: %v", err)
	}
	return err
}

func (e *Engine) logf(format string, args ...any) { e.opt.Logf(format, args...) }

// wake sends on a channel of one place without waiting.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// pause waits d, or less when wake fires. It reports whether ctx goes on.
func pause(ctx context.Context, d time.Duration, wake <-chan struct{}) bool {
	select {
	case <-ctx.Done():
	case <-wake:
	case <-time.After(d):
	}
	return ctx.Err() == nil
}

// Kick asks the daemon loop to sync soon.
func (e *Engine) Kick() { wake(e.kick) }

func osName() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// retryable reports a network failure or a 5xx.
func retryable(err error) bool {
	status := remote.HTTPStatus(err)
	return err != nil && (status == 0 || status >= 500)
}

// refreshRejected: only the token endpoint refusing the grant (400
// invalid_grant, 401) ends the session. Timeouts, resets, proxy 5xx, 429 and
// discovery failures keep the refresh token for the next try: a network blip
// must never sign the person out and revoke every device.
func refreshRejected(err error) bool {
	status := remote.HTTPStatus(err)
	return status == http.StatusBadRequest || status == http.StatusUnauthorized
}

// accessToken returns a valid access token of account at one server, rotating
// the refresh token when needed. A refresh token is deleted from the vault
// before it is sent: a spent token is never reused (contract §2.3).
//
// Refreshes at a server are serialized: several loops (sync, the personal
// area, integrations) ask at once when the daemon starts, and a refresh token
// presented twice makes the server revoke the whole family.
func (e *Engine) accessToken(ctx context.Context, account, address string) (siteTarget, error) {
	return e.siteAccess(ctx, account, address, "")
}

// siteAccess keeps the access token paired with its server. If stale was
// just refused, use another caller's replacement or refresh it here.
func (e *Engine) siteAccess(ctx context.Context, account, address, stale string) (siteTarget, error) {
	ep, err := e.at(address)
	if err != nil {
		return siteTarget{}, err
	}
	access, err := e.freshAccessToken(ctx, account, ep, stale)
	return siteTarget{site: ep.site, access: access}, err
}

func (e *Engine) freshAccessToken(ctx context.Context, account string, ep *endpoint, stale string) (string, error) {
	address := ep.site.Issuer
	key := refreshKey(account, address)
	cachedToken := func() (string, bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		cached, ok := e.access[key]
		if ok && cached.AccessToken != stale && cached.ExpiresAt.Round(0).After(e.opt.Now().Round(0).Add(30*time.Second)) {
			return cached.AccessToken, true
		}
		return "", false
	}
	if token, ok := cachedToken(); ok {
		return token, nil
	}
	ep.refresh.Lock()
	defer ep.refresh.Unlock()
	if token, ok := cachedToken(); ok {
		return token, nil // another caller refreshed while this one waited
	}
	var tokens remote.Tokens
	for attempt := 0; ; attempt++ {
		refresh, err := e.opt.Vault.Get(key)
		if errors.Is(err, vault.ErrNotFound) {
			if tokens, err = e.refresh050(ctx, account, address, ep.oidc); err == nil {
				break
			}
			if refreshRejected(err) {
				err = fmt.Errorf("%w (%v)", ErrSignedOut, err)
			}
			return "", err
		}
		if err != nil {
			return "", err
		}
		if err := e.opt.Vault.Delete(key); err != nil {
			return "", err
		}
		tokens, err = ep.oidc.Refresh(ctx, refresh)
		if err == nil {
			break
		}
		if !refreshRejected(err) {
			if restore := e.opt.Vault.Set(key, refresh); restore != nil {
				e.logf("mm: could not restore refresh token: %v", restore)
			}
			return "", err
		}
		// Refused. Another process of this root (an mm command next to the
		// daemon) may have rotated it meanwhile: then the vault holds a newer
		// token, and that one, not a sign-out, is the answer.
		if newer, err := e.opt.Vault.Get(key); attempt == 0 && err == nil && newer != "" && newer != refresh {
			e.logf("mm: refresh token rotated by another process; retrying with the newer one")
			continue
		}
		return "", fmt.Errorf("%w (%v)", ErrSignedOut, err)
	}
	if err := e.opt.Vault.Set(key, tokens.RefreshToken); err != nil {
		return "", err
	}
	e.answered050(account, address)
	e.mu.Lock()
	e.access[key] = tokens
	e.mu.Unlock()
	return tokens.AccessToken, nil
}

// LoginStatus reports the last sign-in attempt.
type LoginStatus struct {
	State string `json:"state"` // idle, pending, done, failed
	Error string `json:"error,omitempty"`
	// Site is the server of the sign-in.
	Site string `json:"site,omitempty"`
	// Warning is set with state "done" when the account signed in but some
	// companies did not sync yet (retried by the sync loop).
	Warning      string `json:"warning,omitempty"`
	AuthorizeURL string `json:"authorize_url,omitempty"`
}

// StartLogin begins the browser sign-in at a server ("" is loginAddress). It
// returns the authorization URL once the loopback listener is ready; done
// receives the outcome. With openBrowser false the caller must deliver the
// URL to a browser itself.
func (e *Engine) StartLogin(ctx context.Context, address string, openBrowser bool) (string, <-chan error, error) {
	if address == "" {
		address = e.loginAddress()
	}
	if address == "" {
		return "", nil, ErrNoSite
	}
	ep, err := e.at(address)
	if err != nil {
		return "", nil, err
	}
	e.mu.Lock()
	if e.login.State == "pending" {
		e.mu.Unlock()
		return "", nil, errors.New("a sign-in is already in progress")
	}
	e.login = LoginStatus{State: "pending", Site: address}
	e.mu.Unlock()
	urlCh := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, _, err := ep.oidc.SignIn(ctx, func(u string) error {
			e.mu.Lock()
			e.login.AuthorizeURL = u
			e.mu.Unlock()
			urlCh <- u
			if openBrowser {
				return e.opt.Browser(u)
			}
			return nil
		}, func(ctx context.Context, account string, tokens remote.Tokens) error {
			return e.finishLogin(ctx, ep.site, account, tokens)
		})
		e.mu.Lock()
		e.login = LoginStatus{State: "done", Site: address}
		if _, ok := errors.AsType[*SyncIncompleteError](err); ok {
			e.login.Warning = err.Error()
		} else if err != nil {
			e.login.State = "failed"
			e.login.Error = err.Error()
		}
		e.mu.Unlock()
		e.Bus.Publish("account", e.Status())
		close(urlCh)
		done <- err
	}()
	if u, ok := <-urlCh; ok {
		return u, done, nil
	}
	return "", nil, <-done
}

// loginCommitTimeout bounds the durable part of a sign-in once it started.
const loginCommitTimeout = 2 * time.Minute

func (e *Engine) finishLogin(ctx context.Context, site *remote.Site, subject string, tokens remote.Tokens) error {
	id, err := site.Me(ctx, tokens.AccessToken)
	if err != nil {
		return err
	}
	if id.ID != subject {
		return errors.New("Megamind account identity mismatch")
	}
	e.op.Lock()
	defer e.op.Unlock()
	// Fence: the sign-in deadline and the start of the commit are one
	// decision. Once BeginCommit succeeds, SignIn waits for this commit and
	// reports its result, so it continues under its own bound.
	if !remote.BeginCommit(ctx) {
		return cmp.Or(ctx.Err(), context.DeadlineExceeded)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loginCommitTimeout)
	defer cancel()
	e.mu.Lock()
	previous, account := e.st.Active, e.st.signInAs(site.Issuer, id.ID)
	first := len(e.st.Accounts) == 0
	e.mu.Unlock()
	if first {
		e.opt.initHostname()
	}
	key := refreshKey(account, site.Issuer)
	if err := e.opt.Vault.Set(key, tokens.RefreshToken); err != nil {
		return err
	}
	if previous == "" {
		e.closeBoundSessions(ctx, func(*localSessionState) bool { return true })
	} else if previous != account {
		e.deactivate(ctx, false, account)
	}
	e.mu.Lock()
	e.access[key] = tokens
	e.st.Site = site.Issuer
	a := e.st.Accounts[account]
	if a == nil {
		a = &Account{Identity: remote.Identity{ID: account}, Devices: map[string]*Device{}, Prefs: map[string]*Prefs{}, Companies: []remote.Company{}}
		e.st.Accounts[account] = a
	}
	a.signIn(site.Issuer, id)
	e.st.Active = account
	e.saveLocked()
	e.mu.Unlock()
	e.answered050(account, site.Issuer)
	// The account is committed: a sync failure now (network, a hub down) is
	// retried by the sync loop. A per-company failure is returned as
	// *SyncIncompleteError, which StartLogin reports as a signed-in warning.
	err = e.syncCompanies(ctx, true, true)
	e.mu.Lock()
	refused := a.signedInAt(site.Issuer) == nil
	e.mu.Unlock()
	var inc *SyncIncompleteError
	switch {
	case refused:
		return ErrSignedOut
	case errors.As(err, &inc):
		return err
	case err != nil:
		e.logf("mm: first sync after sign-in failed, will retry: %v", err)
	}
	return nil
}

// SyncIncompleteError reports companies whose sync failed. After a sign-in
// it is a warning: the account is signed in and the sync loop retries.
type SyncIncompleteError struct{ Detail string }

// SignedInWarning marks it as a signed-in outcome for the browser page.
func (*SyncIncompleteError) SignedInWarning() {}

func (e *SyncIncompleteError) Error() string {
	return "Megamind company sync incomplete:\n  " + e.Detail
}

// Logout signs out: devices are self-revoked, Agent files deleted and
// active.json set to signed_out. The refresh tokens are forgotten. With an
// address it does so for that server only, unless it is the last one.
func (e *Engine) Logout(ctx context.Context, address string) error {
	e.op.Lock()
	defer e.op.Unlock()
	if address != "" {
		e.mu.Lock()
		account, a := e.st.active()
		known := a != nil && a.server(address) != nil
		others := known && len(a.present()) > 1
		e.mu.Unlock()
		if !known {
			return ErrUnknownServer
		}
		if others {
			return e.leave(ctx, account, address)
		}
	}
	e.deactivate(ctx, true, "")
	return nil
}

// ErrUnknownAccount means the account never signed in on this machine.
var ErrUnknownAccount = errors.New("unknown Megamind account on this computer")

// ErrSignInRequired means the account has no usable session here.
var ErrSignInRequired = errors.New("this Megamind account must sign in again: run mm login")

// SwitchAccount makes another signed-in account active. The old account
// keeps its session, companies, prefs and folder map; its devices are
// self-revoked and its Agent files deleted (contract §6 "account switch").
// The new account then syncs and enrolls its companies again. The switch
// is refused, and nothing changes, when the account cannot refresh.
func (e *Engine) SwitchAccount(ctx context.Context, account string) error {
	e.op.Lock()
	defer e.op.Unlock()
	e.mu.Lock()
	a := e.st.Accounts[account]
	active := e.st.Active
	signedIn := a != nil && a.SignedIn
	e.mu.Unlock()
	if a == nil {
		return ErrUnknownAccount
	}
	if !signedIn {
		return ErrSignInRequired
	}
	if account == active {
		return e.syncCompanies(ctx, false, true)
	}
	if err := e.canRefresh(ctx, account, a); err != nil {
		return err
	}
	e.deactivate(ctx, false, account)
	err := e.syncCompanies(ctx, false, true)
	e.Bus.Publish("account", e.Status())
	return err
}

// deactivate is the App's deactivate(): op must be held.
func (e *Engine) deactivate(ctx context.Context, forget bool, switchingTo string) {
	e.mu.Lock()
	account, a := e.st.active()
	if a != nil {
		a.leaving = true
		a.epoch++
	}
	e.mu.Unlock()
	e.endBindings(account, "")
	e.closeBoundSessions(ctx, func(*localSessionState) bool { return true })
	if a != nil {
		e.mu.Lock()
		slugs := a.devicesOf("")
		e.mu.Unlock()
		for _, slug := range slugs {
			e.dropDevice(account, slug, true)
		}
		e.mu.Lock()
		left := a.present()
		if forget {
			e.st.Site = a.site()
		}
		for _, s := range left {
			delete(e.access, refreshKey(account, s.Site))
			if forget {
				a.forget(s)
			}
		}
		a.settle()
		e.saveLocked()
		e.mu.Unlock()
		if forget {
			for _, s := range left {
				e.answered050(account, s.Site)
				if err := e.opt.Vault.Delete(refreshKey(account, s.Site)); err != nil {
					e.logf("mm: could not delete refresh token: %v", err)
				}
			}
		}
		if err := e.files.Remove(account, ""); err != nil {
			e.logf("mm: could not remove company files: %v", err)
		}
	}
	e.mu.Lock()
	e.st.Active = switchingTo
	if a != nil {
		a.leaving = false
	}
	e.saveLocked()
	e.mu.Unlock()
	if err := e.files.Activate(agentfiles.Active{SignedOut: true}); err != nil {
		e.logf("mm: could not write active.json: %v", err)
	}
	e.Bus.Publish("account", e.Status())
	if switchingTo == "" {
		e.revokePending(ctx)
	}
}

// dropDevice removes a device's files and state. With revoke its bearer is
// queued for self-revoke; otherwise it is deleted. op must be held. Bound
// sessions say bye with the device before it is retired.
func (e *Engine) dropDevice(account, slug string, revoke bool) {
	e.closeBoundSessions(context.Background(), func(s *localSessionState) bool { return s.account == account && s.usesHub(slug) })
	a, dev, _ := e.retireDevice(account, slug)
	// A dropped device is enrolled again at the next sync, not after the
	// retry schedule of an earlier failure of the old device.
	e.mu.Lock()
	e.statusLocked(account, slug).retry = companyRetry{}
	e.mu.Unlock()
	if err := e.files.Remove(account, slug); err != nil {
		e.logf("mm: could not remove %s files: %v", slug, err)
	}
	if dev == nil {
		return
	}
	bearer, err := e.opt.Vault.Get(deviceKey(account, slug))
	if err == nil && revoke {
		e.queueRevoke(dev.Company, bearer)
	}
	if err := e.opt.Vault.Delete(deviceKey(account, slug)); err != nil {
		e.logf("mm: could not delete %s bearer: %v", slug, err)
	}
	e.mu.Lock()
	delete(a.Devices, slug)
	e.saveLocked()
	e.mu.Unlock()
	e.Bus.Publish("companies", e.Companies())
}

// retireDevice marks the device of account and slug as being removed, so it
// grants no new credential, saves the mark so it survives a restart, and
// ends its leases and runners. It returns the account, the device, which
// stays in state until dropDevice deletes it, and the error of saving the
// mark.
func (e *Engine) retireDevice(account, slug string) (*Account, *Device, error) {
	e.mu.Lock()
	a := e.st.Accounts[account]
	dev := a.device(slug)
	var err error
	if dev != nil {
		dev.Retired = true
		dev.epoch++
		err = e.saveLocked()
	}
	e.mu.Unlock()
	e.endBindings(account, slug)
	return a, dev, err
}

// queueRevoke persists a bearer for devices/self/revoke and returns its key.
func (e *Engine) queueRevoke(c remote.Company, bearer string) string {
	key := "pending." + randomHex(12)
	if err := e.opt.Vault.Set(key, bearer); err != nil {
		e.logf("mm: could not keep bearer for revocation: %v", err)
		return ""
	}
	e.mu.Lock()
	e.st.Pending = append(e.st.Pending, &Pending{Key: key, Company: c, Since: e.opt.Now()})
	e.saveLocked()
	e.mu.Unlock()
	return key
}

func (e *Engine) forgetPending(key string) {
	_ = e.opt.Vault.Delete(key)
	e.mu.Lock()
	e.st.Pending = slices.DeleteFunc(e.st.Pending, func(p *Pending) bool { return p.Key == key })
	e.saveLocked()
	e.mu.Unlock()
}

// revokePending retries self-revoke with exponential backoff (1 min to 1 h).
func (e *Engine) revokePending(ctx context.Context) {
	e.mu.Lock()
	due := []*Pending{}
	now := e.opt.Now()
	for _, p := range e.st.Pending {
		if !p.Next.After(now) {
			due = append(due, p)
		}
	}
	e.mu.Unlock()
	for _, p := range due {
		bearer, err := e.opt.Vault.Get(p.Key)
		if errors.Is(err, vault.ErrNotFound) {
			e.forgetPending(p.Key)
			continue
		}
		if err == nil {
			err = e.hub.SelfRevoke(ctx, p.Company, bearer)
		}
		if err == nil {
			e.forgetPending(p.Key)
			continue
		}
		e.mu.Lock()
		p.Attempts++
		wait := time.Minute << min(p.Attempts-1, 6)
		p.Next = e.opt.Now().Add(min(wait, time.Hour))
		e.saveLocked()
		e.mu.Unlock()
		e.logf("mm: self-revoke for %s pending: %v", p.Company.Slug, err)
	}
}

// Sync refreshes companies, enrolls new ones, removes lost ones and retries
// pending revocations. A failing company is retried on its own schedule
// (company_sync.go); SyncNow is the explicit request that retries it now.
func (e *Engine) Sync(ctx context.Context) error {
	e.op.Lock()
	defer e.op.Unlock()
	return e.syncCompanies(ctx, false, false)
}

// syncCompanies is the sync; force retries companies waiting on a schedule.
func (e *Engine) syncCompanies(ctx context.Context, afterLogin, force bool) error {
	e.revokePending(ctx)
	e.mu.Lock()
	account, a := e.st.active()
	if a == nil {
		e.mu.Unlock()
		return nil
	}
	asked := a.signedIn()
	e.mu.Unlock()
	if len(asked) == 0 {
		return ErrSignedOut // keep devices and files; wait for mm login
	}
	// Each server answers for its own companies. One that does not answer
	// keeps them as they are and never holds back another.
	listings := gather(asked, func(address string) listing { return e.list(ctx, account, address) })
	answered := map[string]listing{}
	var errs []error
	e.mu.Lock()
	for i, l := range listings {
		address := asked[i]
		if l.err == nil {
			answered[address] = l
			continue
		}
		errs = append(errs, l.err)
		if s := a.signedInAt(address); s != nil {
			if s.Error != l.err.Error() {
				e.logf("mm: %s: %v", address, l.err)
			}
			s.Error = l.err.Error()
		}
	}
	if len(answered) == 0 {
		e.saveLocked()
		e.mu.Unlock()
		return errors.Join(errs...)
	}
	stale, failed := a.take(answered)
	if !afterLogin {
		failed = nil // name conflicts stay visible in status
	}
	companies := a.Companies // only changes under op
	announce := afterLogin || slices.ContainsFunc(companies, func(c remote.Company) bool {
		return a.Devices[c.Slug] == nil
	})
	e.saveLocked()
	e.mu.Unlock()
	for _, slug := range stale {
		e.dropDevice(account, slug, true)
	}
	marker := agentfiles.Active{Account: account}
	if len(companies) == 0 {
		marker = agentfiles.Active{Personal: true}
	}
	if err := e.files.Activate(marker); err != nil {
		return err
	}
	// Publish errors together at the end. A missing slug means the
	// company has gone, so its old retry schedule no longer applies.
	causes := make(map[string]string, len(companies))
	for _, c := range companies {
		address := c.Origin()
		l, ok := answered[address]
		e.mu.Lock()
		status := e.statusLocked(account, c.Slug)
		causes[c.Slug] = ""
		if !ok {
			if s := a.server(address); s != nil {
				causes[c.Slug] = s.Site + ": " + s.Error
			}
			e.mu.Unlock()
			continue
		}
		if status.retry.waiting(force, e.opt.Now()) {
			causes[c.Slug] = status.syncError
			e.mu.Unlock()
			continue
		}
		e.mu.Unlock()
		err := e.ensureDevice(ctx, l.siteTarget, account, c)
		e.mu.Lock()
		if err == nil {
			status.retry = companyRetry{}
		} else {
			status.retry.failed(err, e.opt.Now())
		}
		e.mu.Unlock()
		if err != nil {
			e.logf("mm: %s: %v", c.Slug, err)
			failed = append(failed, c.Slug+": "+err.Error())
			causes[c.Slug] = err.Error()
		}
	}
	e.mu.Lock()
	for key, status := range e.status {
		if key[0] == account {
			cause, listed := causes[key[1]]
			status.syncError = cause
			if !listed {
				status.retry = companyRetry{}
			}
		}
	}
	e.mu.Unlock()
	e.revokePending(ctx)
	e.Bus.Publish("companies", e.Companies())
	e.runners.reconcile()
	if len(failed) > 0 {
		return &SyncIncompleteError{Detail: strings.Join(failed, "\n  ")}
	}
	if announce {
		// Announcements never apply changes and must not fail sign-in or sync.
		planCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if plan, err := e.onboardPlanLocked(planCtx, "", false); err == nil {
			e.Bus.Publish("onboard", plan)
			e.logf("mm: onboarding plan ready for %d companies; run mm onboard to review", len(plan.Companies))
		} else if planCtx.Err() == nil {
			e.logf("mm: onboard: %v", err)
		}
	}
	return nil
}

// ensureDevice enrolls c if needed, rewrites its Agent files and pushes
// dirty prefs.
func (e *Engine) ensureDevice(ctx context.Context, source siteTarget, account string, c remote.Company) error {
	e.mu.Lock()
	a := e.st.Accounts[account]
	dev := a.Devices[c.Slug]
	e.mu.Unlock()
	if dev == nil {
		var err error
		if dev, err = e.enroll(ctx, source, account, c); err != nil {
			return err
		}
	}
	bearer, err := e.opt.Vault.Get(deviceKey(account, c.Slug))
	if err != nil {
		// A device without its bearer is unusable; enroll again next time.
		e.mu.Lock()
		dev.Retired = true
		dev.epoch++
		delete(a.Devices, c.Slug)
		e.saveLocked()
		e.mu.Unlock()
		e.endBindings(account, c.Slug)
		return fmt.Errorf("device bearer missing: %w", err)
	}
	e.mu.Lock()
	dev.Company = c
	e.saveLocked()
	e.mu.Unlock()
	if err := e.writeFiles(account, c, bearer); err != nil {
		return err
	}
	return e.pushPrefs(ctx, account, c.Slug)
}

func (e *Engine) writeFiles(account string, c remote.Company, bearer string) error {
	return e.files.Write(account, agentfiles.Company{Slug: c.Slug, Name: c.DisplayName(), MCPURL: c.MCPURL, EventsURL: c.EventsURL}, bearer)
}

// enroll registers this computer: the bearer is saved for revocation first, so
// even a crash after an accepted request leaves it revocable.
func (e *Engine) enroll(ctx context.Context, source siteTarget, account string, c remote.Company) (*Device, error) {
	bearer, hash := remote.NewBearer()
	pending := e.queueRevoke(c, bearer)
	if pending == "" {
		return nil, errors.New("could not store the new device bearer")
	}
	label := deviceLabel(runtime.GOOS, e.opt.Hostname)
	info, err := source.site.AddDevice(ctx, source.access, c.Slug, hash, label)
	if retryable(err) {
		info, err = source.site.AddDevice(ctx, source.access, c.Slug, hash, label)
	}
	if err != nil {
		return nil, fmt.Errorf("register this computer: %w", err)
	}
	if err := e.opt.Vault.Set(deviceKey(account, c.Slug), bearer); err != nil {
		return nil, err
	}
	e.mu.Lock()
	a := e.st.Accounts[account]
	dev := &Device{Company: c, DeviceID: info.DeviceID, User: info.User, Role: info.Role, Session: mcp.NewUUID(), Created: e.opt.Now()}
	a.Devices[c.Slug] = dev
	p := a.prefs(c.Slug)
	p.Dirty = true
	p.SyncedLabel = ""
	e.saveLocked()
	e.mu.Unlock()
	// The device is now owned by state; drop the revocation entry but keep
	// the vault copy under the device key.
	e.forgetPending(pending)
	return dev, nil
}

func (e *Engine) pushPrefs(ctx context.Context, account, slug string) error {
	e.mu.Lock()
	a := e.st.Accounts[account]
	dev := a.Devices[slug]
	p := a.prefs(slug)
	label := deviceLabel(runtime.GOOS, e.opt.Hostname)
	dirty := p.Dirty || p.SyncedLabel != label
	body := remote.Prefs{AutoOpen: p.AutoOpen, HomeSet: p.BaseFolder != "", OS: osName(), Label: label}
	live := dev != nil && !dev.Retired
	e.mu.Unlock()
	if !dirty || !live {
		return nil
	}
	bearer, err := e.opt.Vault.Get(deviceKey(account, slug))
	if err != nil {
		return err
	}
	err = e.hub.PutPrefs(ctx, dev.Company, bearer, body)
	// Older hubs strictly decode the original three-field prefs payload.
	if status, ok := errors.AsType[*remote.StatusError](err); ok && status.Status == http.StatusBadRequest && status.Code == "invalid_request" {
		body.Label = ""
		err = e.hub.PutPrefs(ctx, dev.Company, bearer, body)
	}
	if err != nil {
		return fmt.Errorf("device prefs: %w", err)
	}
	e.mu.Lock()
	if cur := a.Prefs[slug]; cur == p && cur.AutoOpen == body.AutoOpen && (cur.BaseFolder != "") == body.HomeSet {
		cur.Dirty = false
		cur.SyncedLabel = body.Label
	}
	e.saveLocked()
	e.mu.Unlock()
	return nil
}

// hubDenied handles a 401/403 from a hub: the Agent loses the company at
// once, the bearer is queued for revocation and a sync decides whether the
// account is still a member (and then enrolls a new device).
func (e *Engine) hubDenied(account, slug, bearer string) {
	e.bg.Go(func() {
		e.op.Lock()
		current, err := e.opt.Vault.Get(deviceKey(account, slug))
		if err == nil && current == bearer {
			e.logf("mm: %s refused the device; removing its Agent files", slug)
			e.dropDevice(account, slug, true)
		}
		e.op.Unlock()
		e.Kick()
	})
}

// Rotate replaces a company's device bearer (POST /devices/rotate).
func (e *Engine) Rotate(ctx context.Context, slug string) error {
	e.op.Lock()
	defer e.op.Unlock()
	e.mu.Lock()
	account, a := e.st.active()
	dev := a.device(slug)
	live := dev != nil && !dev.Retired
	e.mu.Unlock()
	if !live {
		return fmt.Errorf("company %q is not enrolled", slug)
	}
	key := deviceKey(account, slug)
	old, err := e.opt.Vault.Get(key)
	if err != nil {
		return err
	}
	// End sessions mirrored by this generation before changing the hub bearer.
	e.closeBoundSessions(ctx, func(s *localSessionState) bool { return s.account == account && s.usesHub(slug) })
	fresh, err := e.hub.Rotate(ctx, dev.Company, old)
	if retryable(err) {
		fresh, err = e.hub.Rotate(ctx, dev.Company, old) // same credential within the grace window
	}
	if remote.Denied(err) {
		e.dropDevice(account, slug, false)
		e.Kick()
		return err
	}
	if err != nil {
		return err
	}
	if err := e.opt.Vault.Set(key, fresh); err != nil {
		// The hub replaced the bearer but the new one could not be stored, so
		// the stored one is stale: retire the device and save that before
		// any network call, revoke the new bearer (or queue it), drop the
		// device and enroll again on the next sync. If the mark could not be
		// saved, delete the stale bearer so a restart cannot use it.
		if _, _, serr := e.retireDevice(account, slug); serr != nil {
			if derr := e.opt.Vault.Delete(key); derr != nil {
				e.logf("mm: %s: the stale bearer could be neither marked retired nor deleted: %v", slug, derr)
			}
		}
		if rerr := e.hub.SelfRevoke(ctx, dev.Company, fresh); rerr != nil && e.queueRevoke(dev.Company, fresh) == "" {
			e.logf("mm: %s: the rotated bearer could be neither stored nor revoked: %v", slug, rerr)
		}
		e.dropDevice(account, slug, false)
		e.Kick()
		return err
	}
	// The new bearer is stored before the epoch moves, so a credential read
	// at the new epoch is the new bearer.
	e.mu.Lock()
	dev.epoch++
	dev.Rotated = e.opt.Now()
	e.saveLocked()
	e.mu.Unlock()
	e.endBindings(account, slug)
	err = e.writeFiles(account, dev.Company, fresh)
	e.runners.reconcile()
	return err
}

// rotateDue rotates bearers older than 30 days.
func (e *Engine) rotateDue(ctx context.Context) {
	const maxAge = 30 * 24 * time.Hour
	e.mu.Lock()
	var due []string
	if a := e.st.Accounts[e.st.Active]; a != nil {
		for slug, d := range a.Devices {
			if d.Retired {
				continue
			}
			last := d.Rotated
			if last.IsZero() {
				last = d.Created
			}
			if e.opt.Now().Sub(last) > maxAge {
				due = append(due, slug)
			}
		}
	}
	e.mu.Unlock()
	for _, slug := range due {
		if err := e.Rotate(ctx, slug); err != nil {
			e.logf("mm: rotate %s: %v", slug, err)
		}
	}
}

// Run is the daemon loop: sync every minute (sooner after a failure or a
// kick), rotate bearers older than 30 days, and keep inbox runners alive.
func (e *Engine) Run(ctx context.Context) {
	e.restoreSignIns()
	e.runners.enable()
	e.restoreOutbox()
	var loops sync.WaitGroup
	defer loops.Wait()
	loops.Go(func() { e.runSessionSweep(ctx) })
	loops.Go(func() { e.runPersonal(ctx) })
	loops.Go(func() { e.everyHiveCompany(ctx, nil, e.lookAround) })
	loops.Go(func() { e.everyHiveCompany(ctx, e.hive.clone, e.keepProjects) })
	loops.Go(func() { e.sayHiveStates(ctx) })
	defer e.bg.Wait()
	defer e.stopOutboxTimers()
	defer e.runners.stopAll()
	delay := time.Duration(0)
	failures := 0
	for pause(ctx, delay, e.kick) {
		if err := e.Sync(ctx); err != nil && ctx.Err() == nil {
			e.logf("mm: sync: %v", err)
			failures++
		} else {
			failures = 0
		}
		delay = loopDelay(failures, e.nextRetry())
		e.rotateDue(ctx)
		e.runners.reconcile()
	}
}
