package main

// Reviewed legacy links in the product (directory contract §4.3.1).
//
// A membership whose hub PUT returned 409 link_required waits for a person
// to confirm which existing hub user it is. This flow lets a founder who is
// also a synced owner of that company review and confirm the exact
// (account, user) pair, without SSH and without linking by email:
//
//  1. The reviewer opens /companies/<slug>/legacy-links (browser session).
//  2. "Revisar" asks the hub, with the signed directory protocol, which legacy
//     user blocks the pending revision (POST …/directory/members/<account>/link-candidate).
//     The hub checks the reviewer, the tenant and eligibility, and returns the
//     candidate and a fingerprint of the reviewed state.
//  3. The reviewer confirms the pair explicitly. The site rechecks everything
//     in a transaction, then asks the hub to link (POST …/link) with an
//     idempotent review id; the hub rechecks in its own transaction.
//  4. On success the pending delivery is re-queued at once, so the member
//     gets access without logging in again.
//
// Off unless CONTROL_LEGACY_LINK_REVIEW=1 here and MEGAMIND_DIRECTORY_LINK_REVIEW=1
// on the hub. Any error, an old hub or a changed state blocks the link.

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const legacySchema = `
CREATE TABLE IF NOT EXISTS legacy_link_reviews (
 id TEXT PRIMARY KEY, company TEXT NOT NULL REFERENCES companies, generation INTEGER NOT NULL,
 account TEXT NOT NULL REFERENCES accounts, rev INTEGER NOT NULL, member_body TEXT NOT NULL,
 reviewer TEXT NOT NULL REFERENCES accounts, reviewer_rev INTEGER NOT NULL,
 user TEXT NOT NULL, candidate TEXT NOT NULL, fingerprint TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','sending','linked','failed')),
 error TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS legacy_link_reviews_company ON legacy_link_reviews(company,account);
-- Who reviewed which pair and what the hub answered. No email, link or secret.
CREATE TABLE IF NOT EXISTS legacy_link_audit (
 id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, company TEXT NOT NULL,
 account TEXT NOT NULL, reviewer TEXT NOT NULL, review TEXT NOT NULL DEFAULT '',
 user TEXT NOT NULL DEFAULT '', action TEXT NOT NULL, outcome TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS legacy_link_audit_company ON legacy_link_audit(company,at);
`

const legacyReviewTTL = 15 * 60

var legacyHubUser = regexp.MustCompile(`^[A-Za-z0-9]{1,15}$`)
var legacyFingerprint = regexp.MustCompile(`^[0-9a-f]{64}$`)

func legacyReviewEnabled() bool { return os.Getenv("CONTROL_LEGACY_LINK_REVIEW") == "1" }

// legacyReviewer authorizes a reviewer inside q and returns the reviewer's
// membership revision. It fails closed.
func (s *site) legacyReviewer(q queryer, slug, actor string) int64 {
	if !legacyReviewEnabled() {
		notFound()
	}
	var email string
	var rev int64
	if !scan(q.QueryRow(`SELECT email FROM accounts WHERE id=?`, actor), &email) || !s.founders[normalize(email)] {
		forbidden()
	}
	if !active(q, slug) || !scan(q.QueryRow(`SELECT rev FROM memberships WHERE company=? AND account=? AND state='active' AND role='owner'`, slug, actor), &rev) {
		forbidden()
	}
	// The hub must already hold the reviewer's current revision.
	if count(q, `SELECT count(*) FROM deliveries WHERE company=? AND account=? AND kind='member'`, slug, actor) != 0 {
		fail(409, "reviewer_not_synced", "Your own membership is not yet synced to this hub")
	}
	return rev
}

// legacyReviewAvailable reports whether viewerAccount may open the review
// screen for slug. The team page shows "Revisar vínculo" only when this is
// true, the member is LinkRequired and the member is not the viewer.
func (s *site) legacyReviewAvailable(slug, viewerAccount string) (ok bool) {
	if !legacyReviewEnabled() {
		return false
	}
	defer func() {
		if p := recover(); p != nil {
			if _, isFault := p.(fault); !isFault {
				panic(p)
			}
			ok = false
		}
	}()
	s.read(func(tx *sql.Tx) { s.legacyReviewer(tx, slug, viewerAccount) })
	return true
}

type legacyPending struct {
	Account, Email, Name, Role string
	Rev                        int64
	Self                       bool
}

type legacyCandidate struct {
	User       string `json:"user"`
	Email      string `json:"email"`
	Name       string `json:"name"`
	LegacyRole string `json:"legacy_role"`
	Created    string `json:"created"`
}

type legacyReview struct {
	ID, Company, Account, Email, Role, Reviewer, User, MemberBody, Fingerprint, State, Error string
	Rev, ReviewerRev, Generation, Expires                                                    int64
	Candidate                                                                                legacyCandidate
}

func (s *site) legacyAudit(tx queryer, slug, account, reviewer, review, user, action, outcome string) {
	exec(tx, `INSERT INTO legacy_link_audit(at,company,account,reviewer,review,user,action,outcome) VALUES(?,?,?,?,?,?,?,?)`,
		s.unix(), slug, account, reviewer, review, user, action, outcome)
}

// legacyPendingLink returns the pending member body for target at its current
// revision, or fails.
func legacyPendingLink(q queryer, slug, target string) (rev int64, body, email, role string) {
	if !scan(q.QueryRow(`SELECT m.rev,d.body,a.email,m.role FROM memberships m JOIN accounts a ON a.id=m.account
 JOIN deliveries d ON d.company=m.company AND d.account=m.account AND d.kind='member' AND d.removal=0 AND d.link_required=1 AND d.rev=m.rev
 WHERE m.company=? AND m.account=? AND m.state='active'`, slug, target), &rev, &body, &email, &role) {
		fail(409, "link_not_pending", "This membership has no pending link at its current revision")
	}
	return
}

func (s *site) legacyDestination(q queryer, slug string) destination {
	d := destination{slug: slug}
	if !scan(q.QueryRow(`SELECT origin,api_prefix,generation FROM companies WHERE slug=? AND state='active'`, slug), &d.origin, &d.prefix, &d.generation) {
		forbidden()
	}
	return d
}

// legacyCall sends one signed request and retries once after clock skew.
// It never follows redirects (s.hub refuses them).
func (s *site) legacyCall(ctx context.Context, d destination, path, body string) (hubResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ts := s.unix()
	res, err := s.callHub(ctx, d, http.MethodPost, path, body, ts, true)
	if err == nil && res.isError(401, "stale_signature") {
		next := ts + 1
		if !res.date.IsZero() && res.date.Unix() != ts {
			next = res.date.Unix()
		}
		res, err = s.callHub(ctx, d, http.MethodPost, path, body, next, true)
	}
	return res, err
}

// legacyHubCode names a hub answer; anything unexpected is a refusal.
func legacyHubCode(res hubResult, err error) string {
	if err != nil {
		return "hub_unreachable"
	}
	var body struct{ Error json.RawMessage }
	if res.decode(&body) == nil && len(body.Error) > 0 {
		var flat string
		if json.Unmarshal(body.Error, &flat) == nil && flat != "" {
			return flat
		}
		var nested struct{ Code string }
		if json.Unmarshal(body.Error, &nested) == nil && nested.Code != "" {
			return nested.Code
		}
	}
	switch {
	case res.status == 404 || res.status == 405:
		return "hub_outdated"
	case res.status >= 500:
		return "hub_unavailable"
	}
	return "hub_invalid_reply"
}

var legacyMessages = map[string]string{
	"not_found":            "A revisão de vínculo está desligada neste site.",
	"forbidden":            "Somente um fundador autorizado que seja administrador ativo desta empresa pode revisar vínculos.",
	"reviewer_not_synced":  "Seu próprio acesso ainda não foi confirmado por este hub. Aguarde a sincronização e tente de novo.",
	"self_review":          "Ninguém pode aprovar o próprio vínculo. Peça a outro fundador administrador.",
	"link_not_pending":     "Este vínculo não está mais pendente nesta revisão. Atualize a lista.",
	"review_expired":       "A revisão expirou. Revise o vínculo novamente.",
	"review_changed":       "O estado mudou desde a revisão. Revise o vínculo novamente.",
	"confirm_required":     "Marque a confirmação do par exato antes de vincular.",
	"feature_disabled":     "A revisão de vínculo está desligada neste hub.",
	"hub_outdated":         "Este hub não oferece revisão de vínculo. Atualize o hub ou use o procedimento revisado.",
	"hub_unreachable":      "Não foi possível falar com o hub. Nada foi vinculado.",
	"hub_unavailable":      "O hub está indisponível. Nada foi vinculado.",
	"hub_invalid_reply":    "Resposta inesperada do hub. Nada foi vinculado.",
	"no_candidate":         "O hub não encontrou perfil anterior em conflito. A associação foi reenviada.",
	"already_linked":       "Esta conta já está vinculada no hub. A associação foi reenviada.",
	"user_linked":          "O perfil anterior já pertence a outra conta. Resolva o conflito com o responsável pelo hub.",
	"legacy_removed":       "O perfil anterior foi removido e não pode ser vinculado.",
	"unsupported_role":     "O perfil anterior tem uma função que exige decisão do responsável pelo hub.",
	"unverified_user":      "O perfil anterior não tem e-mail verificado no hub. Não é possível comprovar a identidade.",
	"reviewer_not_owner":   "O hub não reconhece você como administrador sincronizado.",
	"stale_review":         "O perfil anterior ou a associação mudou desde a revisão. Revise novamente.",
	"review_conflict":      "Esta revisão já foi usada para outro par.",
	"tenant_mismatch":      "O hub respondeu por outra empresa. Nada foi vinculado.",
	"stale_signature":      "Relógio do hub fora de sincronia. Tente novamente em instantes.",
	"bad_signature":        "O hub recusou a assinatura do diretório. Nada foi vinculado.",
	"hub_deregistered":     "Este hub foi desativado.",
	"invalid_request":      "O hub recusou a solicitação. Nada foi vinculado.",
	"upstream_unavailable": "O hub está indisponível. Nada foi vinculado.",
}

func legacyMessage(code string) string {
	if m, ok := legacyMessages[code]; ok {
		return m
	}
	return "Não foi possível concluir. Nada foi vinculado."
}

type legacyNoticeData struct {
	Slug, Message, Code string
}

// legacyHandler renders faults as a page for browsers. Every refusal stops
// before any link is made.
func (s *site) legacyHandler(fn func(http.ResponseWriter, *http.Request, account)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !legacyReviewEnabled() {
			notFound()
		}
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		if r.Method == http.MethodPost {
			webForm(r)
		}
		defer func() {
			if p := recover(); p != nil {
				f, isFault := p.(fault)
				if !isFault {
					panic(p)
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(f.status)
				render(w, "legacyNotice", legacyNoticeData{r.PathValue("slug"), legacyMessage(f.code), f.code})
			}
		}()
		fn(w, r, a)
	}
}

func (s *site) legacyRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /companies/{slug}/legacy-links", s.legacyHandler(s.legacyList))
	m.HandleFunc("POST /companies/{slug}/legacy-links/{account}/review", s.legacyHandler(s.legacyInspect))
	m.HandleFunc("GET /companies/{slug}/legacy-links/reviews/{id}", s.legacyHandler(s.legacyShow))
	m.HandleFunc("POST /companies/{slug}/legacy-links/reviews/{id}/confirm", s.legacyHandler(s.legacyConfirm))
}

func (s *site) legacyList(w http.ResponseWriter, r *http.Request, a account) {
	slug := r.PathValue("slug")
	var pending []legacyPending
	var name string
	s.read(func(tx *sql.Tx) {
		s.legacyReviewer(tx, slug, a.ID)
		scan(tx.QueryRow(`SELECT name FROM companies WHERE slug=?`, slug), &name)
		rows(tx, func(r *sql.Rows) {
			var p legacyPending
			scan(r, &p.Account, &p.Email, &p.Name, &p.Role, &p.Rev)
			p.Self = p.Account == a.ID
			pending = append(pending, p)
		}, `SELECT a.id,a.email,a.name,m.role,m.rev FROM memberships m JOIN accounts a ON a.id=m.account
 JOIN deliveries d ON d.company=m.company AND d.account=m.account AND d.kind='member' AND d.removal=0 AND d.link_required=1 AND d.rev=m.rev
 WHERE m.company=? AND m.state='active' ORDER BY a.email`, slug)
	})
	render(w, "legacyList", struct {
		Slug, Name string
		Pending    []legacyPending
	}{slug, name, pending})
}

func (s *site) legacyInspect(w http.ResponseWriter, r *http.Request, a account) {
	slug, target := r.PathValue("slug"), r.PathValue("account")
	if target == a.ID {
		fail(403, "self_review", "Cannot review your own link")
	}
	var d destination
	var reviewerRev, rev int64
	var body, email string
	s.read(func(tx *sql.Tx) {
		reviewerRev = s.legacyReviewer(tx, slug, a.ID)
		rev, body, email, _ = legacyPendingLink(tx, slug, target)
		d = s.legacyDestination(tx, slug)
	})
	req := jsonText(map[string]any{"tenant": slug, "reviewer": a.ID, "reviewer_rev": reviewerRev, "member": body})
	res, err := s.legacyCall(r.Context(), d, "/directory/members/"+target+"/link-candidate", req)
	var reply struct {
		Candidate   legacyCandidate `json:"candidate"`
		Fingerprint string          `json:"fingerprint"`
	}
	code := ""
	if err != nil || res.status != 200 || res.decode(&reply) != nil {
		code = legacyHubCode(res, err)
	} else if !legacyHubUser.MatchString(reply.Candidate.User) || !legacyFingerprint.MatchString(reply.Fingerprint) || !strings.EqualFold(reply.Candidate.Email, email) {
		// The hub must nominate the user that conflicts with this account's email.
		code = "hub_invalid_reply"
	}
	if code != "" {
		s.write(func(tx *sql.Tx) {
			s.legacyAudit(tx, slug, target, a.ID, "", "", "inspect", code)
			if code == "no_candidate" || code == "already_linked" {
				// Nothing to review: let the ordinary sync decide again.
				exec(tx, `UPDATE deliveries SET due=?,attempts=0 WHERE company=? AND account=? AND kind='member' AND link_required=1 AND rev=?`, s.unix(), slug, target, rev)
			}
		})
		s.kick()
		status := http.StatusConflict
		if code == "feature_disabled" || code == "hub_outdated" {
			status = http.StatusNotImplemented
		} else if strings.HasPrefix(code, "hub_") {
			status = http.StatusBadGateway
		}
		fail(status, code, "Link review refused")
	}
	id := secret(24)
	s.write(func(tx *sql.Tx) {
		if s.legacyReviewer(tx, slug, a.ID) != reviewerRev || s.legacyDestination(tx, slug).generation != d.generation {
			fail(409, "review_changed", "State changed")
		}
		if again, againBody, _, _ := legacyPendingLink(tx, slug, target); again != rev || againBody != body {
			fail(409, "review_changed", "State changed")
		}
		exec(tx, `INSERT INTO legacy_link_reviews(id,company,generation,account,rev,member_body,reviewer,reviewer_rev,user,candidate,fingerprint,state,created_at,expires_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,'pending',?,?)`, id, slug, d.generation, target, rev, body, a.ID, reviewerRev, reply.Candidate.User, jsonText(reply.Candidate), reply.Fingerprint, s.unix(), s.unix()+legacyReviewTTL)
		s.legacyAudit(tx, slug, target, a.ID, id, reply.Candidate.User, "inspect", "candidate")
	})
	http.Redirect(w, r, "/companies/"+slug+"/legacy-links/reviews/"+id, http.StatusSeeOther)
}

func (s *site) loadLegacyReview(q queryer, slug, id, actor string) legacyReview {
	var v legacyReview
	var candidate string
	if !scan(q.QueryRow(`SELECT l.id,l.company,l.account,a.email,m.role,l.reviewer,l.user,l.member_body,l.fingerprint,l.state,l.error,l.rev,l.reviewer_rev,l.generation,l.expires_at,l.candidate
 FROM legacy_link_reviews l JOIN accounts a ON a.id=l.account LEFT JOIN memberships m ON m.company=l.company AND m.account=l.account
 WHERE l.id=? AND l.company=? AND l.reviewer=?`, id, slug, actor),
		&v.ID, &v.Company, &v.Account, &v.Email, &v.Role, &v.Reviewer, &v.User, &v.MemberBody, &v.Fingerprint, &v.State, &v.Error, &v.Rev, &v.ReviewerRev, &v.Generation, &v.Expires, &candidate) {
		notFound()
	}
	_ = json.Unmarshal([]byte(candidate), &v.Candidate)
	var body memberBody
	_ = json.Unmarshal([]byte(v.MemberBody), &body)
	v.Role = body.Role // the reviewed central role, not today's
	return v
}

func (s *site) legacyShow(w http.ResponseWriter, r *http.Request, a account) {
	slug := r.PathValue("slug")
	var v legacyReview
	s.read(func(tx *sql.Tx) {
		s.legacyReviewer(tx, slug, a.ID)
		v = s.loadLegacyReview(tx, slug, r.PathValue("id"), a.ID)
	})
	render(w, "legacyConfirm", struct {
		legacyReview
		Slug, Pair, Message string
		Expired             bool
		ExpiresAt           string
	}{v, slug, v.Account + "/" + v.User, legacyMessage(v.Error), v.Expires <= s.unix(), date(v.Expires)})
}

func (s *site) legacyConfirm(w http.ResponseWriter, r *http.Request, a account) {
	slug, id := r.PathValue("slug"), r.PathValue("id")
	var v legacyReview
	var d destination
	done := false
	s.write(func(tx *sql.Tx) {
		reviewerRev := s.legacyReviewer(tx, slug, a.ID)
		v = s.loadLegacyReview(tx, slug, id, a.ID)
		if v.State == "linked" {
			done = true
			return
		}
		// Explicit confirmation of the exact pair shown on this review.
		if r.PostForm.Get("confirm") != "yes" || r.PostForm.Get("pair") != v.Account+"/"+v.User {
			fail(400, "confirm_required", "Confirm the exact pair")
		}
		if v.Account == a.ID {
			fail(403, "self_review", "Cannot review your own link")
		}
		if v.State == "failed" {
			fail(409, "review_changed", "Review again")
		}
		// A "sending" review may be retried after expiry: its outcome is
		// unknown and the hub answers the same review id idempotently.
		if v.State == "pending" && v.Expires <= s.unix() {
			fail(409, "review_expired", "Review again")
		}
		d = s.legacyDestination(tx, slug)
		rev, body, _, _ := legacyPendingLink(tx, slug, v.Account)
		if reviewerRev != v.ReviewerRev || d.generation != v.Generation || rev != v.Rev || body != v.MemberBody {
			exec(tx, `UPDATE legacy_link_reviews SET state='failed',error='review_changed' WHERE id=?`, id)
			s.legacyAudit(tx, slug, v.Account, a.ID, id, v.User, "confirm", "review_changed")
			done = true
			return
		}
		exec(tx, `UPDATE legacy_link_reviews SET state='sending' WHERE id=?`, id)
		s.legacyAudit(tx, slug, v.Account, a.ID, id, v.User, "confirm", "sent")
	})
	if done {
		http.Redirect(w, r, "/companies/"+slug+"/legacy-links/reviews/"+id, http.StatusSeeOther)
		return
	}
	req := jsonText(map[string]any{"tenant": slug, "review": id, "reviewer": a.ID, "reviewer_rev": v.ReviewerRev,
		"member": v.MemberBody, "user": v.User, "fingerprint": v.Fingerprint})
	res, err := s.legacyCall(r.Context(), d, "/directory/members/"+v.Account+"/link", req)
	var reply struct {
		Linked  bool   `json:"linked"`
		Review  string `json:"review"`
		Account string `json:"account"`
		User    string `json:"user"`
		Rev     int64  `json:"rev"`
	}
	code := ""
	if err != nil || res.status != 200 || res.decode(&reply) != nil {
		code = legacyHubCode(res, err)
	} else if !reply.Linked || reply.Review != id || reply.Account != v.Account || reply.User != v.User || reply.Rev != v.Rev {
		code = "hub_invalid_reply"
	}
	s.write(func(tx *sql.Tx) {
		switch {
		case code == "":
			exec(tx, `UPDATE legacy_link_reviews SET state='linked',error='' WHERE id=?`, id)
			// Re-queue the pending body now; the hub already applied it, so
			// the PUT is an idempotent 200 and the delivery closes. A newer
			// revision queued meanwhile is released too: the link exists.
			exec(tx, `UPDATE deliveries SET link_required=0,due=?,attempts=0 WHERE company=? AND account=? AND kind='member'`, s.unix(), slug, v.Account)
			s.legacyAudit(tx, slug, v.Account, a.ID, id, v.User, "link", "linked")
		case legacyUnconfirmed(code):
			// Unknown outcome: keep "sending" so the same review id can be
			// retried; the hub answers a retry idempotently.
			exec(tx, `UPDATE legacy_link_reviews SET error=? WHERE id=?`, code, id)
			s.legacyAudit(tx, slug, v.Account, a.ID, id, v.User, "link", "unconfirmed:"+code)
		default:
			exec(tx, `UPDATE legacy_link_reviews SET state='failed',error=? WHERE id=?`, code, id)
			s.legacyAudit(tx, slug, v.Account, a.ID, id, v.User, "link", "refused:"+code)
		}
	})
	s.kick()
	http.Redirect(w, r, "/companies/"+slug+"/legacy-links/reviews/"+id, http.StatusSeeOther)
}

func legacyUnconfirmed(code string) bool {
	return code == "hub_unreachable" || code == "hub_unavailable" || code == "upstream_unavailable" || code == "stale_signature" || code == "hub_invalid_reply"
}
