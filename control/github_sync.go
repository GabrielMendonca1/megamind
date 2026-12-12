package main

import (
	"context"
	"database/sql"
	"net/http"
)

const githubRefreshInterval = 30 * 60

func bumpGitHubRevision(tx *sql.Tx, slug string) (rev int64) {
	must(tx.QueryRow(`INSERT INTO github_revisions VALUES(?,1) ON CONFLICT(company) DO UPDATE SET rev=rev+1 RETURNING rev`, slug).Scan(&rev))
	return
}

func readGitHubConfig(q queryer, slug string) (c githubConfig, ok bool) {
	ok = scan(q.QueryRow(`SELECT rev,org,org_id,installation_id FROM company_github WHERE company=?`, slug), &c.Rev, &c.Org, &c.OrgID, &c.InstallationID)
	return
}

func (s *site) queueGitHub(tx *sql.Tx, slug, kind string, rev int64, body string) {
	exec(tx, `INSERT INTO deliveries(id,company,account,kind,rev,body,due) VALUES(?,?,'',?,?,?,?)`, secret(16), slug, kind, rev, body, s.unix())
}

func (s *site) queueGitHubConfig(tx *sql.Tx, slug string, c githubConfig) {
	exec(tx, `DELETE FROM deliveries WHERE company=? AND kind IN ('github-config','github-token','github-sync')`, slug)
	s.queueGitHub(tx, slug, "github-config", c.Rev, jsonText(c))
	s.queueGitHubRefresh(tx, slug, c.Rev, true)
}

func (s *site) queueGitHubRefresh(tx *sql.Tx, slug string, rev int64, sync bool) {
	// Keep only durable minting intents in the outbox. No GitHub credential is persisted.
	if sync {
		// If a mint started before this event, its ack cannot consume the new intent.
		// Keep any retry delay so that webhook bursts do not accelerate retries.
		exec(tx, `UPDATE deliveries SET id=? WHERE company=? AND kind='github-token' AND rev=?`, secret(16), slug, rev)
	}
	if count(tx, `SELECT count(*) FROM deliveries WHERE company=? AND kind='github-token' AND rev=?`, slug, rev) == 0 {
		s.queueGitHub(tx, slug, "github-token", rev, "")
	}
	if sync {
		// A sync may already be in flight. Its acknowledgement must not remove this new intent.
		exec(tx, `DELETE FROM deliveries WHERE company=? AND kind='github-sync'`, slug)
		s.queueGitHub(tx, slug, "github-sync", rev, "{}")
	}
}

func (s *site) disconnectGitHub(tx *sql.Tx, slug string) bool {
	if exec(tx, `DELETE FROM company_github WHERE company=?`, slug) == 0 {
		return false
	}
	rev := bumpGitHubRevision(tx, slug)
	exec(tx, `DELETE FROM deliveries WHERE company=? AND kind LIKE 'github-%'`, slug)
	s.queueGitHub(tx, slug, "github-delete", rev, jsonText(map[string]int64{"rev": rev}))
	return true
}

const githubDue = ` FROM github_refresh r JOIN company_github g ON g.company=r.company JOIN companies c ON c.slug=r.company
 WHERE c.state='active' AND r.due<=?`

// Called by the directory worker. Advancing the due time and queuing the mint
// are atomic, so restarts and repeated ticks do not enqueue duplicate refreshes.
func (s *site) scheduleGitHub() {
	now := s.unix()
	if count(s.readDB, `SELECT count(*)`+githubDue, now) == 0 {
		return
	}
	s.write(func(tx *sql.Tx) {
		type refresh struct {
			company string
			rev     int64
		}
		var due []refresh
		rows(tx, func(r *sql.Rows) { var v refresh; scan(r, &v.company, &v.rev); due = append(due, v) }, `SELECT r.company,g.rev`+githubDue, now)
		for _, v := range due {
			s.queueGitHubRefresh(tx, v.company, v.rev, false)
			exec(tx, `UPDATE github_refresh SET due=? WHERE company=?`, now+githubRefreshInterval, v.company)
		}
	})
}

func githubDeliveryRoute(kind string) (method, path string) {
	const githubPath = "/directory/github"
	switch kind {
	case "github-config":
		return http.MethodPut, githubPath
	case "github-delete":
		return http.MethodDelete, githubPath
	case "github-token":
		return http.MethodPut, githubPath + "/token"
	case "github-sync":
		return http.MethodPost, githubPath + "/sync"
	}
	panic("unknown GitHub delivery kind")
}

func (s *site) sendGitHubDelivery(ctx context.Context, d delivery, method, path string, ts int64) (hubResult, error) {
	if d.kind == "github-token" {
		c, ok := readGitHubConfig(s.readDB, d.slug)
		if !ok || c.Rev != d.rev {
			return hubResult{}, errGitHub
		}
		token, err := s.github.mint(ctx, s.unix(), c.InstallationID, c.Rev)
		if err != nil {
			return hubResult{}, err
		}
		// The connection may have been removed while the token was being minted.
		if count(s.readDB, `SELECT count(*) FROM companies c JOIN company_github g ON c.slug=g.company WHERE c.slug=? AND c.state='active' AND c.generation=? AND g.rev=?`, d.slug, d.generation, d.rev) == 0 {
			return hubResult{}, errGitHub
		}
		d.body = jsonText(token)
	}
	return s.callHub(ctx, d.destination, method, path, d.body, ts, true)
}
