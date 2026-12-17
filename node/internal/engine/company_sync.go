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

// companyRetry is the retry schedule of one company of one account. It is
// not persisted: a restart retries once at once.
type companyRetry struct {
	attempts int
	last     time.Time
	next     time.Time
	// directory is the directory state seen at the failure. A change (for
	// example link_required → ready after an owner's review) retries at once.
	directory string
}

// SyncNow is an explicit sync request (POST /v1/sync, mm sync): companies
// waiting on a retry schedule are tried again, at most every
// forcedRetryGap, and a company whose directory delivery failed is tried
// once more.
func (e *Engine) SyncNow(ctx context.Context) error {
	e.op.Lock()
	defer e.op.Unlock()
	return e.syncCompanies(ctx, false, true)
}

// skipEnrollment reports a company the hub cannot know yet according to the
// site: enrolling now would only be refused. A company whose delivery
// failed is tried again only on an explicit sync.
func skipEnrollment(c remote.Company, force bool) bool {
	switch c.DirectoryState() {
	case remote.SyncPending, remote.SyncLinkRequired:
		return true
	case remote.SyncFailed:
		return !force
	}
	return false
}

// deferCompany reports whether the company is still waiting for its retry.
// e.mu must be held.
func (e *Engine) deferCompanyLocked(account string, c remote.Company, force bool, now time.Time) bool {
	r := e.retries[account][c.Slug]
	if r == nil {
		return false
	}
	if r.directory != c.DirectoryState() {
		delete(e.retries[account], c.Slug)
		return false
	}
	if force {
		return now.Sub(r.last) < forcedRetryGap
	}
	return now.Before(r.next)
}

// noteCompanyFailure schedules the next try. e.mu must be held.
func (e *Engine) noteCompanyFailureLocked(account string, c remote.Company, err error, now time.Time) {
	if e.retries == nil {
		e.retries = map[string]map[string]*companyRetry{}
	}
	if e.retries[account] == nil {
		e.retries[account] = map[string]*companyRetry{}
	}
	r := e.retries[account][c.Slug]
	if r == nil || r.directory != c.DirectoryState() {
		r = &companyRetry{directory: c.DirectoryState()}
		e.retries[account][c.Slug] = r
	}
	r.attempts++
	first, most := refusedRetryFirst, refusedRetryMax
	if status := remote.HTTPStatus(err); status == 0 || status >= 500 || status == http.StatusTooManyRequests {
		first, most = transientRetryFirst, transientRetryMax
	}
	wait := first << min(r.attempts-1, 10)
	r.last, r.next = now, now.Add(min(wait, most))
}

// pruneRetriesLocked keeps schedules only for the listed companies.
// e.mu must be held.
func (e *Engine) pruneRetriesLocked(account string, companies []remote.Company) {
	m := e.retries[account]
	if m == nil {
		return
	}
	listed := map[string]bool{}
	for _, c := range companies {
		listed[c.Slug] = true
	}
	for slug := range m {
		if !listed[slug] {
			delete(m, slug)
		}
	}
}

// nextRetry is how long until the earliest scheduled company retry of the
// active account, or 0 when none is scheduled.
func (e *Engine) nextRetry() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.opt.Now()
	var best time.Duration
	for _, r := range e.retries[e.st.Active] {
		d := max(r.next.Sub(now), 0)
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
