package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// Fictitious addresses only.
const (
	guestMail = "guest@example.net"
	otherMail = "someone@example.net"
)

var loginIP atomic.Int32

// signInFrom signs in from a distinct address so tests stay below the
// per-IP login budget.
func (f *fixture) signInFrom(t *testing.T, email string) *browserTest {
	t.Helper()
	b := &browserTest{ip: fmt.Sprintf("198.51.100.%d", loginIP.Add(1)%250+1)}
	status(t, f.send(b, email), 200)
	status(t, f.verify(b, email, f.mail.code(email)), 303)
	return b
}
func (f *fixture) accountOf(b *browserTest) account {
	return f.s.browser(&http.Request{Header: http.Header{"Cookie": {b.session.String()}}})
}
func (f *fixture) inviteState(id string) (used, revoked bool) {
	scan(f.s.readDB.QueryRow(`SELECT used_at IS NOT NULL,revoked<>0 FROM invites WHERE id=?`, id), &used, &revoked)
	return
}
func (f *fixture) isMember(slug, email string) bool {
	return count(f.s.readDB, `SELECT count(*) FROM memberships m JOIN accounts a ON a.id=m.account WHERE m.company=? AND a.email=? AND m.state='active'`, slug, email) == 1
}
func (f *fixture) activeInvites(slug, email string) int {
	return count(f.s.readDB, `SELECT count(*) FROM invites WHERE company=? AND email=? AND used_at IS NULL AND revoked=0 AND expires_at>?`, slug, email, f.s.unix())
}
func notContains(t *testing.T, w *httptest.ResponseRecorder, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if part != "" && strings.Contains(w.Body.String(), part) {
			t.Fatalf("unexpected %q in %s", part, w.Body)
		}
	}
}

// A cross-site browser form: no same-origin proof.
func (f *fixture) crossSite(b *browserTest, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", issuer+path, strings.NewReader(""))
	r.Header.Set("Accept", "text/html")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://attacker.example")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.AddCookie(b.session)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func TestPendingInvitesListAndAcceptWithoutLink(t *testing.T) {
	f := newFixture(t, nil)
	owner := f.signInFrom(t, founderEmail)
	seedGitHubCompany(f, "arca", owner, nil)
	seedGitHubCompany(f, "omni", owner, nil)
	ownerID := f.accountOf(owner).ID

	mine := f.s.makeInvite("arca", ownerID, guestMail, "owner")
	dup := f.s.makeInvite("arca", ownerID, guestMail, "owner") // duplicate for the same company
	link := f.s.makeInvite("arca", ownerID, "", "creator")     // link-only: never listed
	foreign := f.s.makeInvite("omni", ownerID, otherMail, "creator")
	// Old invitation stored only as the hash of a random code (pre-derivation).
	legacyCode := secret(16)
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT INTO invites(id,code_hash,company,inviter,email,role,expires_at) VALUES('legacy-1',?,?,?,?,?,?)`, hash(legacyCode), "omni", ownerID, guestMail, "creator", f.s.unix()+86400)
	})

	guest := f.signInFrom(t, guestMail)
	w := f.page(guest, "/app", nil)
	status(t, w, 200)
	pageContains(t, w, "Convites para "+guestMail, "arca", "omni", "Aceitar convite para arca", "/app/invites/legacy-1", "/app/invites/"+dup.ID)
	notContains(t, w, mine.Code, dup.Code, link.Code, link.ID, foreign.ID, foreign.Code, legacyCode, otherMail, founderEmail, "/invites/"+mine.Code)
	if strings.Count(w.Body.String(), "Aceitar convite para arca") != 1 {
		t.Fatal("duplicate invitations for one company listed twice")
	}

	// Explicit acceptance needs same-origin proof.
	status(t, f.crossSite(guest, "/app/invites/"+dup.ID), 403)
	if f.isMember("arca", guestMail) {
		t.Fatal("cross-site form granted access")
	}
	// Somebody else's invitation ID or a link-only ID is not a capability.
	status(t, f.page(guest, "/app/invites/"+foreign.ID, url.Values{}), 400)
	status(t, f.page(guest, "/app/invites/"+link.ID, url.Values{}), 400)
	if f.isMember("omni", guestMail) || f.isMember("arca", guestMail) {
		t.Fatal("accepted an invitation not addressed to the session")
	}
	if used, _ := f.inviteState(link.ID); used {
		t.Fatal("link-only invitation consumed by ID")
	}

	w = f.page(guest, "/app/invites/"+dup.ID, url.Values{})
	status(t, w, 303)
	if w.Header().Get("Location") != "/companies/arca?joined=1" || !f.isMember("arca", guestMail) {
		t.Fatalf("accept by ID failed: %s", w.Header().Get("Location"))
	}
	if r := role(f.s.readDB, "arca", f.accountOf(guest).ID); r != "owner" {
		t.Fatalf("role = %q, want the accepted invitation's role", r)
	}
	// Repeat: already used, nothing else changes.
	status(t, f.page(guest, "/app/invites/"+dup.ID, url.Values{}), 400)

	// Old hashed invitation works without recreating its code.
	status(t, f.page(guest, "/app/invites/legacy-1", url.Values{}), 303)
	if !f.isMember("omni", guestMail) {
		t.Fatal("legacy invitation not accepted")
	}
	w = f.page(guest, "/app", nil)
	pageContains(t, w, "Nenhum convite pendente")
	notContains(t, w, "/app/invites/")

	// Expired, revoked, inviter demoted and inactive company are revalidated.
	late := f.signInFrom(t, "late@example.net")
	expired := f.s.makeInvite("arca", ownerID, "late@example.net", "creator")
	revoked := f.s.makeInvite("omni", ownerID, "late@example.net", "creator")
	f.s.revokeInvite("omni", ownerID, revoked.ID)
	f.clock.Add(8 * 86400)
	notContains(t, f.page(late, "/app", nil), expired.ID, revoked.ID)
	status(t, f.page(late, "/app/invites/"+expired.ID, url.Values{}), 400)
	status(t, f.page(late, "/app/invites/"+revoked.ID, url.Values{}), 400)

	f.clock.Add(-8 * 86400)
	demoted := f.s.makeInvite("arca", ownerID, "late@example.net", "creator")
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE memberships SET role='creator' WHERE company='arca' AND account=?`, ownerID)
	})
	notContains(t, f.page(late, "/app", nil), demoted.ID)
	status(t, f.page(late, "/app/invites/"+demoted.ID, url.Values{}), 400)
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE memberships SET role='owner' WHERE company='arca' AND account=?`, ownerID)
	})
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE companies SET state='deleting' WHERE slug='arca'`) })
	notContains(t, f.page(late, "/app", nil), demoted.ID)
	status(t, f.page(late, "/app/invites/"+demoted.ID, url.Values{}), 409)
	if f.isMember("arca", "late@example.net") {
		t.Fatal("invalid invitation granted access")
	}
	if used, _ := f.inviteState(demoted.ID); used {
		t.Fatal("failed acceptance consumed the invitation")
	}

	// JSON clients keep the existing error shape.
	errorCode(t, f.request(nil, "POST", "/app/invites/"+demoted.ID, "", "application/x-www-form-urlencoded", ""), 401, "login_required")
}

func TestNoCompanyStateOffersPersonalUseAndInvites(t *testing.T) {
	f := newFixture(t, nil)
	b := f.signInFrom(t, "solo@example.net")
	w := f.page(b, "/app", nil)
	status(t, w, 200)
	pageContains(t, w, "ainda não participa", "Usar sozinho agora", `href="/baixar"`, "não cria uma equipe", `href="#convites"`, "Nenhum convite pendente", "Trocar de conta", "Sair neste navegador")
	notContains(t, w, "Criar organização", "criar uma organização", "Criar equipe")
	pageContains(t, f.page(b, "/docs", nil), `id="pessoal"`)
}

func TestInviteLinkReturnResumeAndAccountSwitch(t *testing.T) {
	f := newFixture(t, nil)
	owner := f.signInFrom(t, founderEmail)
	seedGitHubCompany(f, "arca", owner, nil)
	ownerID := f.accountOf(owner).ID
	inv := f.s.makeInvite("arca", ownerID, guestMail, "creator")
	path := "/invites/" + inv.Code

	// Wrong account, signed in on two browsers.
	other := f.signInFrom(t, otherMail)
	otherAgain := f.signInFrom(t, otherMail)
	w := f.page(other, path, nil)
	status(t, w, 200)
	pageContains(t, w, "outro e-mail", "Trocar de conta", "/login?next=%2finvites%2f"+inv.Code)
	notContains(t, w, guestMail, "arca", "<button>Aceitar")
	status(t, f.page(other, path, url.Values{}), 403)
	if f.isMember("arca", otherMail) {
		t.Fatal("wrong account accepted")
	}

	// Switch account on this browser only, resuming the same link.
	w = f.page(other, "/login/send", url.Values{"email": {guestMail}, "next": {path}})
	status(t, w, 303)
	w = f.page(other, "/login/verify", url.Values{"email": {guestMail}, "code": {f.mail.code(guestMail)}, "next": {path}})
	status(t, w, 303)
	if w.Header().Get("Location") != path {
		t.Fatalf("lost the invitation after switching: %s", w.Header().Get("Location"))
	}
	pageContains(t, f.page(otherAgain, "/app", nil), "Conta: "+otherMail)
	guest := other
	w = f.page(guest, path, nil)
	pageContains(t, w, "Convite para arca", "<button>Aceitar convite", "válido até")

	// Session lost before submitting: resume after login without accepting.
	expired := &browserTest{}
	w = f.page(expired, path, url.Values{})
	status(t, w, 303)
	if w.Header().Get("Location") != "/login?next="+url.QueryEscape(path) {
		t.Fatalf("no resume: %s", w.Header().Get("Location"))
	}
	w = f.page(expired, "/app/invites/"+inv.ID, url.Values{})
	status(t, w, 303)
	if w.Header().Get("Location") != "/login?next=%2Fapp" {
		t.Fatalf("no resume: %s", w.Header().Get("Location"))
	}
	if used, _ := f.inviteState(inv.ID); used {
		t.Fatal("anonymous submit consumed the invitation")
	}

	status(t, f.crossSite(guest, path), 403)
	w = f.page(guest, path, url.Values{})
	status(t, w, 303)
	if w.Header().Get("Location") != "/companies/arca?joined=1" {
		t.Fatal("accept failed")
	}
	var usedAt int64
	scan(f.s.readDB.QueryRow(`SELECT used_at FROM invites WHERE id=?`, inv.ID), &usedAt)

	// Same member returns to the used link (reload, back button, other tab).
	w = f.page(guest, path, nil)
	status(t, w, 200)
	pageContains(t, w, "Sua conta em arca", "aguardando a equipe", `href="/companies/arca"`)
	notContains(t, w, "<button>Aceitar", "continua válido")
	f.clock.Add(60)
	w = f.page(guest, path, url.Values{})
	status(t, w, 303)
	if w.Header().Get("Location") != "/companies/arca" {
		t.Fatal("repeat submit did not return to the company")
	}
	var again int64
	scan(f.s.readDB.QueryRow(`SELECT used_at FROM invites WHERE id=?`, inv.ID), &again)
	if again != usedAt || count(f.s.readDB, `SELECT count(*) FROM onboarding_events WHERE kind='invite.accepted'`) > 1 {
		t.Fatal("repeat submit consumed again")
	}

	// A third party holding the used link learns nothing and gets no access.
	third := f.signInFrom(t, "third@example.net")
	w = f.page(third, path, nil)
	status(t, w, 410)
	pageContains(t, w, "não está mais disponível", "Peça um novo convite")
	notContains(t, w, "arca", guestMail)
	status(t, f.page(third, path, url.Values{}), 400)
	if f.isMember("arca", "third@example.net") {
		t.Fatal("used link granted access to a third party")
	}
	// Nor does a member who left: the used link does not restore access.
	status(t, f.page(guest, "/companies/arca/members/"+f.accountOf(guest).ID+"/remove", url.Values{}), 303)
	status(t, f.page(guest, path, nil), 410)
	status(t, f.page(guest, path, url.Values{}), 400)
	if f.isMember("arca", guestMail) {
		t.Fatal("used link restored a removed membership")
	}
	// An unknown link points to pending invitations of the session, if any.
	f.s.makeInvite("arca", ownerID, guestMail, "creator")
	w = f.page(guest, "/invites/"+secret(16), nil)
	status(t, w, 410)
	pageContains(t, w, "Ver convites pendentes para "+guestMail)

	// Leaving this browser keeps the account's other sessions.
	status(t, f.page(otherAgain, "/logout", url.Values{}), 303)
	status(t, f.page(otherAgain, "/app", nil), 303)
	status(t, f.page(owner, "/app", nil), 200) // other sessions untouched
}

func TestOwnerRevokeAndReissueFromHistory(t *testing.T) {
	f := newFixture(t, nil)
	owner := f.signInFrom(t, founderEmail)
	member := f.signInFrom(t, "member@example.net")
	seedGitHubCompany(f, "arca", owner, member)
	seedGitHubCompany(f, "omni", owner, nil)
	ownerID := f.accountOf(owner).ID
	sent := &countingMail{inner: f.mail}
	f.s.mail = sent

	inv := f.s.makeInvite("arca", ownerID, guestMail, "owner")
	link := f.s.makeInvite("arca", ownerID, "", "creator")
	w := f.page(owner, "/companies/arca", nil)
	pageContains(t, w, `id="convites"`, "/invites/"+inv.ID+"/revoke", "/invites/"+inv.ID+"/reissue", "Reemitir para "+guestMail, "/invites/"+link.ID+"/reissue")
	notContains(t, w, inv.Code, link.Code)
	notContains(t, f.page(member, "/companies/arca", nil), inv.ID, "Reemitir")

	// Only owners of that company, only same-origin forms.
	status(t, f.page(member, "/companies/arca/invites/"+inv.ID+"/reissue", url.Values{}), 403)
	status(t, f.page(member, "/companies/arca/invites/"+inv.ID+"/revoke", url.Values{}), 403)
	status(t, f.crossSite(owner, "/companies/arca/invites/"+inv.ID+"/reissue"), 403)
	status(t, f.page(owner, "/companies/omni/invites/"+inv.ID+"/revoke", url.Values{}), 404)
	status(t, f.page(owner, "/companies/arca/invites/"+inv.ID+"/other", url.Values{}), 404)
	if _, revoked := f.inviteState(inv.ID); revoked {
		t.Fatal("rejected request changed the invitation")
	}

	// Reissue by email: old link dies, exactly one active invitation remains,
	// and repeating (double submit) neither duplicates nor sends again.
	w = f.page(owner, "/companies/arca/invites/"+inv.ID+"/reissue", url.Values{})
	status(t, w, 200)
	pageContains(t, w, "na fila de envio", issuer+"/invites/")
	notContains(t, w, inv.Code)
	if _, revoked := f.inviteState(inv.ID); !revoked || f.activeInvites("arca", guestMail) != 1 {
		t.Fatal("reissue did not replace the invitation")
	}
	var fresh string
	scan(f.s.readDB.QueryRow(`SELECT id FROM invites WHERE company='arca' AND email=? AND revoked=0`, guestMail), &fresh)
	if r := role(f.s.readDB, "arca", ownerID); r != "owner" || count(f.s.readDB, `SELECT count(*) FROM invites WHERE id=? AND role='owner'`, fresh) != 1 {
		t.Fatal("reissue changed the role")
	}
	queued := count(f.s.readDB, `SELECT count(*) FROM mail_receipts WHERE state='queued'`)
	for range 2 {
		w = f.page(owner, "/companies/arca/invites/"+inv.ID+"/reissue", url.Values{})
		status(t, w, 200)
		pageContains(t, w, "Já existe um convite ativo", "/invites/"+f.s.inviteCode(fresh, guestMail))
	}
	if f.activeInvites("arca", guestMail) != 1 || count(f.s.readDB, `SELECT count(*) FROM mail_receipts WHERE state='queued'`) != queued {
		t.Fatal("repeated reissue duplicated an active invitation or email")
	}
	// The revoked invitation's queued email is cancelled, never sent.
	f.s.deliverInvite(inv.ID)
	if sent.n.Load() != 0 || count(f.s.readDB, `SELECT count(*) FROM mail_receipts WHERE ref=? AND state='cancelled'`, "invite:"+inv.ID) != 1 {
		t.Fatal("revoked invitation was mailed")
	}
	guest := f.signInFrom(t, guestMail)
	status(t, f.page(guest, "/invites/"+inv.Code, nil), 410)
	pageContains(t, f.page(guest, "/app", nil), "/app/invites/"+fresh)
	notContains(t, f.page(guest, "/app", nil), "/app/invites/"+inv.ID)

	// Link-only: one replacement, then refused; the old link stops working.
	w = f.page(owner, "/companies/arca/invites/"+link.ID+"/reissue", url.Values{})
	status(t, w, 200)
	pageContains(t, w, "Nenhum e-mail solicitado", issuer+"/invites/")
	w = f.page(owner, "/companies/arca/invites/"+link.ID+"/reissue", url.Values{})
	status(t, w, 409)
	pageContains(t, w, "já foi revogado ou substituído")
	if n := count(f.s.readDB, `SELECT count(*) FROM invites WHERE company='arca' AND email='' AND revoked=0`); n != 1 {
		t.Fatalf("active link-only invitations = %d", n)
	}
	status(t, f.page(guest, "/invites/"+link.Code, nil), 410)

	// Revoke is idempotent and removes the invitation from the recipient list.
	for range 2 {
		w = f.page(owner, "/companies/arca/invites/"+fresh+"/revoke", url.Values{})
		status(t, w, 303)
		if w.Header().Get("Location") != "/companies/arca#convites" {
			t.Fatal("revoke did not return to the history")
		}
	}
	notContains(t, f.page(guest, "/app", nil), "/app/invites/")
	status(t, f.page(guest, "/app/invites/"+fresh, url.Values{}), 400)
	pageContains(t, f.page(owner, "/companies/arca", nil), "Revogado", "/invites/"+fresh+"/reissue")

	// Reissuing a revoked or expired email invitation creates one active again.
	status(t, f.page(owner, "/companies/arca/invites/"+fresh+"/reissue", url.Values{}), 200)
	if f.activeInvites("arca", guestMail) != 1 {
		t.Fatal("reissue after revoke")
	}
	late := f.s.makeInvite("omni", ownerID, "late@example.net", "creator")
	f.clock.Add(8 * 86400)
	pageContains(t, f.page(owner, "/companies/omni", nil), "Expirado", "/invites/"+late.ID+"/reissue")
	status(t, f.page(owner, "/companies/omni/invites/"+late.ID+"/reissue", url.Values{}), 200)
	if f.activeInvites("omni", "late@example.net") != 1 {
		t.Fatal("expired invitation not reissued")
	}
	f.clock.Add(-8 * 86400)

	// Accepted invitations and recipients who already joined are not reissued.
	var current string
	scan(f.s.readDB.QueryRow(`SELECT id FROM invites WHERE company='arca' AND email=? AND revoked=0 AND used_at IS NULL AND expires_at>?`, guestMail, f.s.unix()), &current)
	status(t, f.page(guest, "/app/invites/"+current, url.Values{}), 303)
	w = f.page(owner, "/companies/arca/invites/"+current+"/reissue", url.Values{})
	status(t, w, 409)
	pageContains(t, w, "já foi aceito")
	pending := f.s.makeInvite("arca", ownerID, guestMail, "creator")
	w = f.page(owner, "/companies/arca", nil)
	pageContains(t, w, "Destinatário já participa", "/invites/"+pending.ID+"/revoke")
	notContains(t, w, "/invites/"+pending.ID+"/reissue")
	status(t, f.page(owner, "/companies/arca/invites/"+pending.ID+"/reissue", url.Values{}), 409)
	if f.activeInvites("arca", guestMail) != 1 {
		t.Fatal("reissue for a member created an invitation")
	}
	// The existing API keeps its contract.
	errorCode(t, f.api("DELETE", "/companies/arca/invites/"+pending.ID, "", ""), 401, "invalid_token")
}

type countingMail struct {
	inner *testMail
	n     atomic.Int32
}

func (m *countingMail) Send(to, subject, body string) error {
	if subject == "Megamind invitation" {
		m.n.Add(1)
		return nil
	}
	return m.inner.Send(to, subject, body)
}

func TestInvitationRoleSafety(t *testing.T) {
	for _, r := range []string{"creator", "owner"} {
		t.Run(r, func(t *testing.T) {
			f := newFixture(t, nil)
			o := f.signInFrom(t, founderEmail)
			seedGitHubCompany(f, "arca", o, nil)
			id := f.accountOf(o).ID
			other := "creator"
			if r == other {
				other = "owner"
			}
			guest := f.signInFrom(t, guestMail)
			const path = "/companies/arca/invites"
			status(t, f.page(o, path, url.Values{"role": {"owner"}}), 400)
			inv := f.s.makeInvite("arca", id, guestMail, r)
			status(t, f.page(o, path, url.Values{"email": {strings.ToUpper(guestMail)}, "role": {other}}), 409)
			if f.activeInvites("arca", guestMail) != 1 {
				t.Fatal("created a conflicting invitation")
			}
			// Simulate two invitations written by an older site and an anonymous admin link.
			old, anonymous := secret(16), secret(16)
			f.s.write(func(tx *sql.Tx) {
				exec(tx, `INSERT INTO invites(id,code_hash,company,inviter,email,role,expires_at) VALUES('old',?,'arca',?,?,?,?),('anon',?,'arca',?,'','owner',?)`, hash(old), id, guestMail, other, f.s.unix()+600, hash(anonymous), id, f.s.unix()+600)
			})
			res := f.page(o, path+"/"+inv.ID+"/reissue", url.Values{})
			status(t, res, 409)
			notContains(t, res, inv.Code, old)
			status(t, f.page(guest, "/invites/"+old, url.Values{}), 409)
			status(t, f.page(guest, "/app/invites/"+inv.ID, url.Values{}), 409)
			status(t, f.page(guest, "/invites/"+anonymous, nil), 410)
			status(t, f.page(guest, "/invites/"+anonymous, url.Values{}), 400)
			status(t, f.page(o, path+"/anon/reissue", url.Values{}), 400)
			if f.activeInvites("arca", guestMail) != 2 || f.isMember("arca", guestMail) {
				t.Fatal("changed invitations or membership on conflict")
			}
			f.s.revokeInvite("arca", id, "old")
			sibling := f.s.makeInvite("arca", id, guestMail, r)
			res = f.page(o, path+"/"+inv.ID+"/reissue", url.Values{})
			status(t, res, 200)
			pageContains(t, res, sibling.Code, "Permissão:")
			last := f.s.makeInvite("arca", id, guestMail, r)
			status(t, f.page(guest, "/app/invites/"+sibling.ID, url.Values{}), 303)
			if _, revoked := f.inviteState(last.ID); !revoked || role(f.s.readDB, "arca", f.accountOf(guest).ID) != r {
				t.Fatal("wrong permissions or sibling still active")
			}
		})
	}
}
