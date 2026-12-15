package main

import (
	"database/sql"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
)

// Membership sync state (additive; `state` keeps its meaning).
//
// `state` says whether the central membership/company is active. `sync_state`
// says whether the company hub has acknowledged the CURRENT membership
// revision. It is derived only from the outstanding `member` deliveries of that
// (company, account): a delivery is deleted when the hub acknowledges it, so
//
//   - ready:         no outstanding member delivery up to the current rev;
//   - link_required: an outstanding delivery is blocked by 409 link_required
//     (identity review needed; retrying alone does not fix it);
//   - failed:        an outstanding delivery failed syncFailedAfter times in a
//     row; the worker keeps retrying with backoff (recoverable);
//   - pending:       otherwise (queued or retrying).
//
// An acknowledgement of an older revision does not make it ready, because the
// current revision stays queued. Hub health (`last_health`) is never used:
// a healthy hub may still reject this member, and a member already confirmed
// stays ready while the hub is briefly unreachable. Not a presence signal.
const (
	syncReady        = "ready"
	syncPending      = "pending"
	syncLinkRequired = "link_required"
	syncFailed       = "failed"
)

// With the 1,2,4,8,16 s backoff, six consecutive failures is about one minute.
const (
	syncFailedAfter    = 6
	syncFailedAfterSQL = "6"
)

// memberSyncSQL is a scalar expression over a `memberships m` row.
const memberSyncSQL = `(SELECT CASE
  WHEN count(*)=0 THEN 'ready'
  WHEN max(d.link_required)=1 THEN 'link_required'
  WHEN max(d.attempts)>=` + syncFailedAfterSQL + ` THEN 'failed'
  ELSE 'pending' END
 FROM deliveries d WHERE d.company=m.company AND d.account=m.account AND d.kind='member' AND d.rev<=m.rev)`

func memberSync(q queryer, slug, account string) (state string) {
	if !scan(q.QueryRow(`SELECT `+memberSyncSQL+` FROM memberships m WHERE m.company=? AND m.account=? AND m.state='active'`, slug, account), &state) {
		return ""
	}
	return state
}

// Bounded automatic re-checks of the company page while the own access is
// being confirmed; after that the person re-checks or retries explicitly.
const (
	syncChecksPending = 12 // every 5 s, about one minute
	syncChecksFailed  = 6  // every 20 s, about two minutes
	// Minimum interval between hub attempts started by a person.
	syncManualInterval = 30
)

type syncView struct {
	State      string
	Joined     bool
	Checking   bool // the page is being re-checked (transition visible)
	Exhausted  bool // automatic re-checks are over
	Retry      string
	Refresh    template.HTML
	RecheckURL string
}

func companyPageURL(slug string, joined bool, check int) string {
	v := url.Values{}
	if joined {
		v.Set("joined", "1")
	}
	if check > 0 {
		v.Set("check", strconv.Itoa(check))
	}
	u := "/companies/" + url.PathEscape(slug)
	if len(v) > 0 {
		u += "?" + v.Encode()
	}
	return u
}

func (s *site) ownSyncView(slug, id string, q url.Values) syncView {
	v := syncView{State: memberSync(s.readDB, slug, id), Joined: q.Get("joined") == "1"}
	check, _ := strconv.Atoi(q.Get("check"))
	check = max(0, min(check, 100))
	v.Checking = check > 0
	switch q.Get("retry") {
	case "queued", "wait":
		v.Retry = q.Get("retry")
	}
	v.RecheckURL = companyPageURL(slug, v.Joined, 1)
	limit, every := 0, 0
	switch v.State {
	case syncPending:
		limit, every = syncChecksPending, 5
	case syncFailed:
		limit, every = syncChecksFailed, 20
	}
	if limit > 0 {
		if check < limit {
			next := companyPageURL(slug, v.Joined, check+1)
			v.Refresh = template.HTML(`<meta http-equiv="refresh" content="` + strconv.Itoa(every) + `;url=` + html.EscapeString(next) + `">`)
		} else {
			v.Exhausted = true
		}
	}
	return v
}

func (s *site) syncRoutes(m *http.ServeMux) {
	// Ask the worker to retry now. Allowed to the member and to owners; never
	// for link_required (needs review) and at most once per syncManualInterval.
	m.HandleFunc("POST /companies/{slug}/members/{account}/sync", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		webForm(r)
		slug, target := r.PathValue("slug"), r.PathValue("account")
		result := ""
		s.write(func(tx *sql.Tx) {
			requireMember(tx, slug, a.ID, target != a.ID)
			if role(tx, slug, target) == "" {
				notFound()
			}
			switch memberSync(tx, slug, target) {
			case syncPending, syncFailed:
			default:
				return
			}
			var id string
			var due sql.NullInt64
			var last, offset int64
			if !scan(tx.QueryRow(`SELECT d.id,d.due,d.last_ts,d.clock_offset FROM deliveries d JOIN memberships m ON m.company=d.company AND m.account=d.account
 WHERE d.company=? AND d.account=? AND d.kind='member' AND d.rev<=m.rev AND d.link_required=0 ORDER BY d.rev LIMIT 1`, slug, target), &id, &due, &last, &offset) {
				return
			}
			now := s.unix()
			if !due.Valid || due.Int64 <= now {
				result = "queued" // already due; the worker picks it up
				return
			}
			if last > 0 && now+offset-last < syncManualInterval {
				result = "wait"
				return
			}
			// Keep attempts: the automatic backoff continues after this try.
			exec(tx, `UPDATE deliveries SET due=? WHERE id=?`, now, id)
			result = "queued"
		})
		if result == "queued" {
			s.kick()
		}
		dst := companyPageURL(slug, r.PostForm.Get("joined") == "1", 1)
		if result != "" {
			dst += "&retry=" + result // dst always carries check=1
		}
		http.Redirect(w, r, dst, 303)
	})
}
