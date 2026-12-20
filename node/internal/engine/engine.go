// Package engine is the Megamind client protocol on one machine: account
// session, company enrollment, Agent files, local folder mapping and the
// inbox_open command loop. The CLI and the local API both drive it.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"

	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"megamind/node/internal/agentfiles"
	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

// Version is the mm build version.
var Version = "dev"

// ReleaseChannel is set by release.sh. Development builds leave it empty.
var ReleaseChannel string

func releaseDefaultSite() string {
	if ReleaseChannel == "production" {
		return "https://megamind.ogtecnologia.com.br"
	}
	return ""
}

// ErrNoSite means no site issuer is configured.
var ErrNoSite = errors.New("no Megamind site configured: set MEGAMIND_DIRECTORY_URL or pass --site")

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
	// Site is the configured issuer (MEGAMIND_DIRECTORY_URL or --site).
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
	site  *remote.Site
	hub   *remote.Hub
	oidc  *remote.OIDC

	imu sync.Mutex // guards oidc and site
	op  sync.Mutex // serializes protocol operations, like the App's serialize()
	mu  sync.Mutex // guards st and access
	st  *State
	// access caches the short-lived site access token of each account. It is
	// never persisted.
	access map[string]remote.Tokens
	// syncErrors holds the last company sync failure per account and slug
	// (route, status, hub code), cleared by a good sync. Not persisted.
	syncErrors map[string]map[string]string
	// retries holds the retry schedule of failing companies per account and
	// slug (company_sync.go). Not persisted.
	retries map[string]map[string]*companyRetry

	sessions   sessionStore
	features   hubFeatures
	delivery   deliveryState
	proxies    hubProxies
	outbox     outboxStore
	autostart  autostartCache
	agentPaths sync.Mutex                   // serializes headless launches with onboarding renames
	onboard    map[string]*savedOnboardPlan // guarded by op
	login      LoginStatus
	Bus        *Bus
	runners    *runners
	kick       chan struct{}
	// personalKick asks for a personal report now.
	personalKick chan struct{}
	// refreshMu serializes site token refreshes (accessToken).
	refreshMu sync.Mutex
	// deskAnyRoot lets tests use the Desk from a temporary root.
	deskAnyRoot bool
	// bg tracks goroutines that touch state, so Run returns only after them.
	bg sync.WaitGroup
	// commands counts hub device commands executing (InFlight).
	commands atomic.Int32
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
	if opt.Hostname == "" {
		if opt.MachineName == nil {
			opt.MachineName = systemMachineName
		}
		opt.Hostname = opt.MachineName()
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
	e := &Engine{opt: opt, files: agentfiles.New(opt.Layout.Root), hub: &remote.Hub{HTTP: opt.HTTP}, st: st,
		access: map[string]remote.Tokens{}, Bus: NewBus(), kick: make(chan struct{}, 1), personalKick: make(chan struct{}, 1)}
	e.runners = newRunners(e)
	e.gcLocalInboxes()
	return e, nil
}

// issuer resolves the site: configured value, else the one in state. A
// signed-in account is bound to its site.
func (e *Engine) issuer() (*remote.OIDC, *remote.Site, error) {
	e.mu.Lock()
	stored, active := e.st.Site, e.st.Active
	e.mu.Unlock()
	e.imu.Lock()
	site := e.opt.Site
	e.imu.Unlock()
	if site == "" {
		site = stored
	}
	if site == "" {
		site = releaseDefaultSite()
	}
	if site == "" {
		return nil, nil, ErrNoSite
	}
	if stored != "" && site != stored && active != "" {
		return nil, nil, fmt.Errorf("signed in to %s; run mm logout before using %s", stored, site)
	}
	e.imu.Lock()
	defer e.imu.Unlock()
	if e.oidc == nil || e.oidc.Issuer != site {
		o, err := remote.NewOIDC(site, e.opt.HTTP)
		if err != nil {
			return nil, nil, err
		}
		o.Now = e.opt.Now
		e.oidc, e.site = o, &remote.Site{Issuer: site, HTTP: e.opt.HTTP}
	}
	return e.oidc, e.site, nil
}

// SetSite changes the configured site; it is refused while an account of
// another site is active.
func (e *Engine) SetSite(site string) error {
	if _, err := remote.NewOIDC(site, e.opt.HTTP); err != nil {
		return err
	}
	e.mu.Lock()
	stored, active := e.st.Site, e.st.Active
	e.mu.Unlock()
	if active != "" && stored != "" && stored != site {
		return fmt.Errorf("signed in to %s; run mm logout before using %s", stored, site)
	}
	e.imu.Lock()
	e.opt.Site = site
	e.imu.Unlock()
	return nil
}

// saveLocked persists state; e.mu must be held.
func (e *Engine) saveLocked() error {
	if err := saveState(e.opt.Layout.StateFile(), e.st); err != nil {
		e.opt.Logf("mm: could not save state: %v", err)
		return err
	}
	return nil
}

func (e *Engine) logf(format string, args ...any) { e.opt.Logf(format, args...) }

// Kick asks the daemon loop to sync soon.
func (e *Engine) Kick() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

func osName() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func uuid4() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// retryable reports a network failure or a 5xx.
func retryable(err error) bool {
	return err != nil && (remote.HTTPStatus(err) == 0 || remote.HTTPStatus(err) >= 500)
}

// transient reports an error after which a refresh token was certainly not
// presented to the site: a failed dial, or a rate-limit refusal.

// refreshRejected: only the token endpoint refusing the grant (400
// invalid_grant, 401) ends the session. Timeouts, resets, proxy 5xx, 429 and
// discovery failures keep the refresh token for the next try: a network blip
// must never sign the person out and revoke every device.
func refreshRejected(err error) bool {
	switch remote.HTTPStatus(err) {
	case http.StatusBadRequest, http.StatusUnauthorized:
		return true
	}
	return false
}

// accessToken returns a valid site access token for account, rotating the
// refresh token when needed. A refresh token is deleted from the vault
// before it is sent: a spent token is never reused (contract §2.3).
//
// Refreshes are serialized: several loops (sync, the personal area,
// integrations) ask at once when the daemon starts, and a refresh token
// presented twice makes the site revoke the whole family.
func (e *Engine) accessToken(ctx context.Context, account string) (string, error) {
	return e.freshAccessToken(ctx, account, "")
}

// freshAccessToken is accessToken for a caller whose token stale was just
// refused: a token another caller obtained meanwhile is used as is.
func (e *Engine) freshAccessToken(ctx context.Context, account, stale string) (string, error) {
	cachedToken := func() (string, bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		cached, ok := e.access[account]
		if ok && cached.AccessToken != stale && cached.ExpiresAt.Round(0).After(e.opt.Now().Round(0).Add(30*time.Second)) {
			return cached.AccessToken, true
		}
		return "", false
	}
	if token, ok := cachedToken(); ok {
		return token, nil
	}
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	if token, ok := cachedToken(); ok {
		return token, nil // another caller refreshed while this one waited
	}
	oidc, _, err := e.issuer()
	if err != nil {
		return "", err
	}
	var tokens remote.Tokens
	for attempt := 0; ; attempt++ {
		refresh, err := e.opt.Vault.Get(refreshKey(account))
		if errors.Is(err, vault.ErrNotFound) {
			return "", ErrSignedOut
		}
		if err != nil {
			return "", err
		}
		if err := e.opt.Vault.Delete(refreshKey(account)); err != nil {
			return "", err
		}
		tokens, err = oidc.Refresh(ctx, refresh)
		if err == nil {
			break
		}
		if !refreshRejected(err) {
			if restore := e.opt.Vault.Set(refreshKey(account), refresh); restore != nil {
				e.logf("mm: could not restore refresh token: %v", restore)
			}
			return "", err
		}
		// Refused. Another process of this root (an mm command next to the
		// daemon) may have rotated it meanwhile: then the vault holds a newer
		// token, and that one, not a sign-out, is the answer.
		if newer, err := e.opt.Vault.Get(refreshKey(account)); attempt == 0 && err == nil && newer != "" && newer != refresh {
			e.logf("mm: refresh token rotated by another process; retrying with the newer one")
			continue
		}
		return "", fmt.Errorf("%w (%v)", ErrSignedOut, err)
	}
	if err := e.opt.Vault.Set(refreshKey(account), tokens.RefreshToken); err != nil {
		return "", err
	}
	e.mu.Lock()
	e.access[account] = tokens
	e.mu.Unlock()
	return tokens.AccessToken, nil
}

// LoginStatus reports the last sign-in attempt.
type LoginStatus struct {
	State string `json:"state"` // idle, pending, done, failed
	Error string `json:"error,omitempty"`
	// Warning is set with state "done" when the account signed in but some
	// companies did not sync yet (retried by the sync loop).
	Warning      string `json:"warning,omitempty"`
	AuthorizeURL string `json:"authorize_url,omitempty"`
}

// StartLogin begins the browser sign-in. It returns the authorization URL
// once the loopback listener is ready; done receives the outcome. With
// openBrowser false the caller must deliver the URL to a browser itself.
func (e *Engine) StartLogin(ctx context.Context, openBrowser bool) (string, <-chan error, error) {
	oidc, site, err := e.issuer()
	if err != nil {
		return "", nil, err
	}
	e.mu.Lock()
	if e.login.State == "pending" {
		e.mu.Unlock()
		return "", nil, errors.New("a sign-in is already in progress")
	}
	e.login = LoginStatus{State: "pending"}
	e.mu.Unlock()
	urlCh := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, _, err := oidc.SignIn(ctx, func(u string) error {
			e.mu.Lock()
			e.login.AuthorizeURL = u
			e.mu.Unlock()
			urlCh <- u
			if openBrowser {
				return e.opt.Browser(u)
			}
			return nil
		}, func(ctx context.Context, account string, tokens remote.Tokens) error {
			return e.finishLogin(ctx, site, account, tokens)
		})
		e.mu.Lock()
		var inc *SyncIncompleteError
		if errors.As(err, &inc) {
			e.login = LoginStatus{State: "done", Warning: err.Error()}
		} else if err != nil {
			e.login = LoginStatus{State: "failed", Error: err.Error()}
		} else {
			e.login = LoginStatus{State: "done"}
		}
		e.mu.Unlock()
		e.Bus.Publish("account", e.Status())
		close(urlCh)
		done <- err
	}()
	if u, ok := <-urlCh; ok {
		return u, done, nil
	}
	err = <-done
	return "", nil, err
}

// loginCommitTimeout bounds the durable part of a sign-in once it started.
const loginCommitTimeout = 2 * time.Minute

func (e *Engine) finishLogin(ctx context.Context, site *remote.Site, account string, tokens remote.Tokens) error {
	id, err := site.Me(ctx, tokens.AccessToken)
	if err != nil {
		return err
	}
	if id.ID != account {
		return errors.New("Megamind account identity mismatch")
	}
	e.op.Lock()
	defer e.op.Unlock()
	// Fence: the sign-in deadline and the start of the commit are one
	// decision. Once BeginCommit succeeds, SignIn waits for this commit and
	// reports its result, so it continues under its own bound.
	if !remote.BeginCommit(ctx) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loginCommitTimeout)
	defer cancel()
	if err := e.opt.Vault.Set(refreshKey(account), tokens.RefreshToken); err != nil {
		return err
	}
	e.mu.Lock()
	previous := e.st.Active
	e.mu.Unlock()
	if previous == "" {
		e.closeBoundSessions(ctx, func(*localSessionState) bool { return true })
	} else if previous != account {
		e.deactivate(ctx, false, account)
	}
	e.mu.Lock()
	e.access[account] = tokens
	e.st.Site = site.Issuer
	a := e.st.Accounts[account]
	if a == nil {
		a = &Account{Devices: map[string]*Device{}, Prefs: map[string]*Prefs{}, Companies: []remote.Company{}}
		e.st.Accounts[account] = a
	}
	a.Identity, a.SignedIn = id, true
	e.st.Active = account
	e.saveLocked()
	e.mu.Unlock()
	// The account is committed: a sync failure now (network, a hub down) is
	// retried by the sync loop. A per-company failure is returned as
	// *SyncIncompleteError, which StartLogin reports as a signed-in warning.
	if err := e.syncCompanies(ctx, true, true); err != nil {
		var inc *SyncIncompleteError
		if errors.Is(err, ErrSignedOut) || errors.As(err, &inc) {
			return err
		}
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
// active.json set to signed_out. The refresh token is forgotten.
func (e *Engine) Logout(ctx context.Context) error {
	e.op.Lock()
	defer e.op.Unlock()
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
	if _, err := e.accessToken(ctx, account); err != nil {
		if errors.Is(err, ErrSignedOut) {
			e.mu.Lock()
			a.SignedIn = false
			a.epoch++
			e.saveLocked()
			e.mu.Unlock()
			return ErrSignInRequired
		}
		return err
	}
	e.deactivate(ctx, false, account)
	err := e.syncCompanies(ctx, false, true)
	e.Bus.Publish("account", e.Status())
	return err
}

// siteSignedOut records that the site ended this account's session (refresh
// rejected, or 401 with a fresh token). It never self-revokes devices or
// removes Agent files: only an explicit mm logout or mm switch does that
// (alignment §13). Device bearers stay valid on the hubs, so open panes keep
// working; mm only needs mm login again to talk to the site. Until then mm
// itself grants no hub proxy lease or MCP hub call for the account and runs
// no inbox runner for it.
func (e *Engine) siteSignedOut(account string, cause error) {
	e.mu.Lock()
	if a := e.st.Accounts[account]; a != nil {
		a.SignedIn = false
		a.epoch++
	}
	delete(e.access, account)
	e.saveLocked()
	e.mu.Unlock()
	e.endBindings(account, "")
	e.logf("mm: site session ended (%v): run mm login; devices kept", cause)
	e.Bus.Publish("account", e.Status())
}

// deactivate is the App's deactivate(): op must be held.
func (e *Engine) deactivate(ctx context.Context, forget bool, switchingTo string) {
	e.mu.Lock()
	account := e.st.Active
	a := e.st.Accounts[account]
	if a != nil {
		a.leaving = true
		a.epoch++
	}
	e.mu.Unlock()
	e.endBindings(account, "")
	e.closeBoundSessions(ctx, func(*localSessionState) bool { return true })
	if a != nil {
		e.mu.Lock()
		slugs := make([]string, 0, len(a.Devices))
		for slug := range a.Devices {
			slugs = append(slugs, slug)
		}
		e.mu.Unlock()
		for _, slug := range slugs {
			e.dropDevice(account, slug, true)
		}
		e.mu.Lock()
		if forget {
			a.Companies = []remote.Company{}
		}
		a.SignedIn = !forget && a.SignedIn
		delete(e.access, account)
		e.saveLocked()
		e.mu.Unlock()
		if forget {
			if err := e.opt.Vault.Delete(refreshKey(account)); err != nil {
				e.logf("mm: could not delete refresh token: %v", err)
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
	delete(e.retries[account], slug)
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
	var dev *Device
	if a != nil {
		dev = a.Devices[slug]
	}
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
	kept := e.st.Pending[:0]
	for _, p := range e.st.Pending {
		if p.Key != key {
			kept = append(kept, p)
		}
	}
	e.st.Pending = kept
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
	account := e.st.Active
	a := e.st.Accounts[account]
	e.mu.Unlock()
	if account == "" || a == nil {
		return nil
	}
	e.mu.Lock()
	signedIn := a.SignedIn
	e.mu.Unlock()
	if !signedIn && !afterLogin {
		return ErrSignedOut // keep devices and files; wait for mm login
	}
	_, site, err := e.issuer()
	if err != nil {
		return err
	}
	access, err := e.accessToken(ctx, account)
	if errors.Is(err, ErrSignedOut) {
		e.siteSignedOut(account, err)
		return err
	}
	if err != nil {
		return err
	}
	companies, err := site.Companies(ctx, access)
	if remote.HTTPStatus(err) == http.StatusUnauthorized {
		// The cached access token may be stale (clock jump, server restart):
		// refresh once before believing the site. Only a refresh the site
		// rejects, or a second 401 with a fresh token, ends the session.
		access, err = e.freshAccessToken(ctx, account, access)
		if errors.Is(err, ErrSignedOut) {
			e.siteSignedOut(account, err)
			return err
		}
		if err != nil {
			return err
		}
		companies, err = site.Companies(ctx, access)
		if remote.HTTPStatus(err) == http.StatusUnauthorized {
			e.siteSignedOut(account, err)
			return ErrSignedOut
		}
	}
	if err != nil {
		return err
	}
	e.mu.Lock()
	announce := afterLogin
	for _, c := range companies {
		if a.Devices[c.Slug] == nil {
			announce = true
		}
	}
	a.Companies = companies
	stale := []string{}
	for slug, dev := range a.Devices {
		// A retired device is one whose removal a restart interrupted:
		// finish it here and enroll a new device below.
		c, ok := a.company(slug)
		if !ok || dev.Retired || c.MCPURL != dev.Company.MCPURL || c.APIPrefix != dev.Company.APIPrefix {
			stale = append(stale, slug)
		}
	}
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
	var failed []string
	causes := map[string]string{}
	for _, c := range companies {
		e.mu.Lock()
		dev := a.Devices[c.Slug]
		enrolled := dev != nil && !dev.Retired
		now := e.opt.Now()
		if !enrolled && skipEnrollment(c, force) {
			// The site says the hub does not know this account yet
			// (pending, link_required, failed delivery): its directory
			// state is the cause, shown in directory_state. Enrolling
			// now would only be refused, so do not try.
			delete(e.retries[account], c.Slug)
			e.mu.Unlock()
			continue
		}
		if e.deferCompanyLocked(account, c, force, now) {
			if prev := e.syncErrors[account][c.Slug]; prev != "" {
				causes[c.Slug] = prev
			}
			e.mu.Unlock()
			continue
		}
		e.mu.Unlock()
		err := e.ensureDevice(ctx, site, access, account, c)
		e.mu.Lock()
		if err != nil {
			e.noteCompanyFailureLocked(account, c, err, e.opt.Now())
		} else {
			delete(e.retries[account], c.Slug)
		}
		e.mu.Unlock()
		if err != nil {
			e.logf("mm: %s: %v", c.Slug, err)
			failed = append(failed, c.Slug+": "+err.Error())
			causes[c.Slug] = err.Error()
		}
	}
	e.mu.Lock()
	if e.syncErrors == nil {
		e.syncErrors = map[string]map[string]string{}
	}
	e.syncErrors[account] = causes
	e.pruneRetriesLocked(account, companies)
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
		if plan, err := e.onboardPlanLocked(planCtx, ""); err == nil {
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
func (e *Engine) ensureDevice(ctx context.Context, site *remote.Site, access, account string, c remote.Company) error {
	e.mu.Lock()
	a := e.st.Accounts[account]
	dev := a.Devices[c.Slug]
	e.mu.Unlock()
	if dev == nil {
		var err error
		if dev, err = e.enroll(ctx, site, access, account, c); err != nil {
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
	if err := e.files.Write(account, agentfiles.Company{Slug: c.Slug, Name: c.DisplayName(), MCPURL: c.MCPURL, EventsURL: c.EventsURL}, bearer); err != nil {
		return err
	}
	return e.pushPrefs(ctx, account, c.Slug)
}

// enroll is §5: the bearer is saved for revocation before the exchange, so
// even a crash after an accepted request leaves it revocable.
func (e *Engine) enroll(ctx context.Context, site *remote.Site, access, account string, c remote.Company) (*Device, error) {
	bearer, hash := remote.NewBearer()
	assertion, err := site.ExchangeAssertion(ctx, access, c.Slug, hash)
	if err != nil {
		return nil, fmt.Errorf("exchange assertion: %w", err)
	}
	pending := e.queueRevoke(c, bearer)
	if pending == "" {
		return nil, errors.New("could not store the new device bearer")
	}
	label := deviceLabel(runtime.GOOS, e.opt.Hostname)
	info, err := e.hub.Exchange(ctx, c, assertion, hash, label)
	if retryable(err) {
		info, err = e.hub.Exchange(ctx, c, assertion, hash, label)
	}
	if err != nil {
		return nil, fmt.Errorf("device exchange: %w", err)
	}
	if err := e.opt.Vault.Set(deviceKey(account, c.Slug), bearer); err != nil {
		return nil, err
	}
	e.mu.Lock()
	a := e.st.Accounts[account]
	dev := &Device{Company: c, DeviceID: info.DeviceID, User: info.User, Role: info.Role, Session: uuid4(), Created: e.opt.Now()}
	a.Devices[c.Slug] = dev
	a.prefs(c.Slug).Dirty = true
	a.prefs(c.Slug).SyncedLabel = ""
	e.saveLocked()
	e.mu.Unlock()
	// The device is now owned by state; drop the revocation entry but keep
	// the vault copy under the device key.
	e.mu.Lock()
	kept := e.st.Pending[:0]
	for _, p := range e.st.Pending {
		if p.Key != pending {
			kept = append(kept, p)
		}
	}
	e.st.Pending = kept
	e.saveLocked()
	e.mu.Unlock()
	_ = e.opt.Vault.Delete(pending)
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
	var status *remote.StatusError
	if errors.As(err, &status) && status.Status == http.StatusBadRequest && status.Code == "invalid_request" {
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
	e.bg.Add(1)
	go func() {
		defer e.bg.Done()
		e.op.Lock()
		current, err := e.opt.Vault.Get(deviceKey(account, slug))
		if err == nil && current == bearer {
			e.logf("mm: %s refused the device; removing its Agent files", slug)
			e.dropDevice(account, slug, true)
		}
		e.op.Unlock()
		e.Kick()
	}()
}

// Rotate replaces a company's device bearer (POST /devices/rotate).
func (e *Engine) Rotate(ctx context.Context, slug string) error {
	e.op.Lock()
	defer e.op.Unlock()
	e.mu.Lock()
	account := e.st.Active
	var dev *Device
	if a := e.st.Accounts[account]; a != nil {
		dev = a.Devices[slug]
	}
	retired := dev != nil && dev.Retired
	e.mu.Unlock()
	if dev == nil || retired {
		return fmt.Errorf("company %q is not enrolled", slug)
	}
	old, err := e.opt.Vault.Get(deviceKey(account, slug))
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
	if err := e.opt.Vault.Set(deviceKey(account, slug), fresh); err != nil {
		// The hub replaced the bearer but the new one could not be stored, so
		// the stored one is stale: retire the device and save that before
		// any network call, revoke the new bearer (or queue it), drop the
		// device and enroll again on the next sync. If the mark could not be
		// saved, delete the stale bearer so a restart cannot use it.
		if _, _, serr := e.retireDevice(account, slug); serr != nil {
			if derr := e.opt.Vault.Delete(deviceKey(account, slug)); derr != nil {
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
	c := dev.Company
	err = e.files.Write(account, agentfiles.Company{Slug: c.Slug, Name: c.DisplayName(), MCPURL: c.MCPURL, EventsURL: c.EventsURL}, fresh)
	e.runners.reconcile()
	return err
}

// rotateDue rotates devices whose bearer is older than maxAge.
func (e *Engine) rotateDue(ctx context.Context, maxAge time.Duration) {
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
	e.runners.enable()
	e.restoreOutbox()
	sweepDone := make(chan struct{})
	go func() { defer close(sweepDone); e.runSessionSweep(ctx) }()
	defer func() { <-sweepDone }()
	personalDone := make(chan struct{})
	go func() { defer close(personalDone); e.runPersonal(ctx) }()
	defer func() { <-personalDone }()
	defer e.bg.Wait()
	defer e.stopOutboxTimers()
	defer e.runners.stopAll()
	delay := time.Duration(0)
	failures := 0
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-e.kick:
			timer.Stop()
		case <-timer.C:
		}
		if err := e.Sync(ctx); err != nil && ctx.Err() == nil {
			e.logf("mm: sync: %v", err)
			failures++
		} else {
			failures = 0
		}
		delay = loopDelay(failures, e.nextRetry())
		e.rotateDue(ctx, 30*24*time.Hour)
		e.runners.reconcile()
	}
}
