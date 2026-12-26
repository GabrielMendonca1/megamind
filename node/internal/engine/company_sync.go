package engine

import (
	"context"
	"net/http"
	"time"

	"megamind/node/internal/remote"
)

// Per-company retry policy. A company whose sync fails is retried on its own
// schedule so one blocked company never makes the loop hammer the site, its
// hub or the other companies.
const (
	// transientRetryFirst/Max bound retries after a network failure, 429 or 5xx.
	transientRetryFirst = 5 * time.Second
	transientRetryMax   = 5 * time.Minute
	// refusedRetryFirst/Max bound retries after a 4xx refusal (403
	// not_a_member, 409, ...): repeating soon does not change the answer.
	refusedRetryFirst = time.Minute
	refusedRetryMax   = time.Hour
	// forcedRetryGap keeps an explicit sync (POST /v1/sync, sign-in) from
	// retrying the same failing company more often than this.
	forcedRetryGap = 10 * time.Second
)

// companyStatus is what mm saw of one company of one account.
type companyStatus struct {
	// syncError is the last sync failure (route, status, hub code), "" after a
	// good sync.
	syncError string
	retry     companyRetry
	// features is what its hub announced in hello, once greeted.
	features []string
	greeted  bool
}

// companyRetry is the retry schedule of a failing company. A restart retries
// once at once.
type companyRetry struct {
	attempts int
	last     time.Time
	next     time.Time
}

// statusLocked is the status of a company, made now if needed. e.mu must be
// held.
func (e *Engine) statusLocked(account, slug string) *companyStatus {
	key := [2]string{account, slug}
	if e.status[key] == nil {
		e.status[key] = &companyStatus{}
	}
	return e.status[key]
}

// noteFeatures records what a hub announced in the answer to a hello.
func (e *Engine) noteFeatures(account, slug string, payload map[string]any) {
	list, ok := payload["features"].([]any)
	if !ok {
		return
	}
	features := []string{}
	for _, v := range list {
		if s, ok := v.(string); ok && plainSessionField(s, 64) {
			features = append(features, s)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	status := e.statusLocked(account, slug)
	status.features, status.greeted = features, true
}

// SyncNow is an explicit sync request (POST /v1/sync, mm sync): companies
// waiting on a retry schedule are tried again, at most every forcedRetryGap.
func (e *Engine) SyncNow(ctx context.Context) error {
	e.op.Lock()
	defer e.op.Unlock()
	return e.syncCompanies(ctx, false, true)
}

// deferCompany reports whether the company is still waiting for its retry.
// e.mu must be held.
func (e *Engine) deferCompanyLocked(account string, c remote.Company, force bool, now time.Time) bool {
	r := e.statusLocked(account, c.Slug).retry
	if r.attempts == 0 {
		return false
	}
	if force {
		return now.Sub(r.last) < forcedRetryGap
	}
	return now.Before(r.next)
}

// noteCompanyFailure schedules the next try. e.mu must be held.
func (e *Engine) noteCompanyFailureLocked(account string, c remote.Company, err error, now time.Time) {
	r := &e.statusLocked(account, c.Slug).retry
	r.attempts++
	first, most := refusedRetryFirst, refusedRetryMax
	if status := remote.HTTPStatus(err); status == 0 || status >= 500 || status == http.StatusTooManyRequests {
		first, most = transientRetryFirst, transientRetryMax
	}
	wait := first << min(r.attempts-1, 10)
	r.last, r.next = now, now.Add(min(wait, most))
}

// nextRetry is how long until the earliest scheduled company retry of the
// active account, or 0 when none is scheduled.
func (e *Engine) nextRetry() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.opt.Now()
	var best time.Duration
	for key, status := range e.status {
		if key[0] != e.st.Active || status.retry.attempts == 0 {
			continue
		}
		d := max(status.retry.next.Sub(now), 0)
		if best == 0 || d < best {
			best = d
		}
	}
	return best
}

// loopDelay is the wait of the daemon loop after a sync. A failed sync
// (site unreachable, a company failing) backs off from 5 s to 1 min; a
// company retry due sooner than a minute shortens the wait, never below 5 s.
func loopDelay(failures int, retry time.Duration) time.Duration {
	delay := time.Minute
	if failures > 0 {
		delay = min(5*time.Second<<min(failures-1, 4), time.Minute)
	}
	if retry > 0 && retry < delay {
		delay = max(retry, 5*time.Second)
	}
	return delay
}
