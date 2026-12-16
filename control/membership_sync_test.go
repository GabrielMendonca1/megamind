package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func pageLacks(t *testing.T, w *httptest.ResponseRecorder, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(w.Body.String(), part) {
			t.Fatalf("unexpected %q in %s", part, w.Body)
		}
	}
}

func companyState(t *testing.T, f *fixture, token, slug string) company {
	t.Helper()
	for _, c := range f.activeCompanies(t, token) {
		if c.Slug == slug {
			return c
		}
	}
	t.Fatalf("company %s not listed", slug)
	return company{}
}

func memberStates(t *testing.T, f *fixture, token, slug string) map[string]string {
	t.Helper()
	r := f.api("GET", "/companies/"+slug+"/members", token, "")
	status(t, r, 200)
	out := map[string]string{}
	for _, m := range parse[[]member](t, r) {
		out[m.Email] = m.SyncState
	}
	return out
}

// Regression of the internal audit rehearsal (convite_test.go, 2026-12-14),
// with generic data: an accepted invite blocked by link_required must not be
// presented as a successful entry, and the state must be visible to the
// member, to owners and to /me/companies, then clear without a new login.
func TestInviteBlockedByLinkIsNotPresentedAsEntry(t *testing.T) {
	const mail = "legacy@example.test"
	const colleagueMail = "colleague@example.test"
	h := &fakeHub{slug: "equipe", collision: mail, requests: make(chan seenSync, 64)}
	server := httptest.NewTLSServer(http.HandlerFunc(h.serve))
	defer server.Close()
	f := newFixture(t, publicHubClient(server))
	b := f.signIn(t, founderEmail)
	owner := access(f.authenticate(t, b, appClient, loopback))
	registerFake(t, f, h, owner)
	f.start(t)
	h.next(t, func(m seenSync) bool { return m.member.Email == founderEmail && m.member.Rev == 1 })

	colleague := f.signIn(t, colleagueMail)
	colleagueToken := access(f.authenticate(t, colleague, appClient, loopback))
	inv := f.createInvite(t, owner, h.slug, colleagueMail, "creator")
	status(t, f.page(colleague, "/invites/"+inv.Code, url.Values{}), 303)
	h.next(t, func(m seenSync) bool { return m.member.Email == colleagueMail })
	eventually(t, func() bool { return companyState(t, f, colleagueToken, h.slug).SyncState == syncReady })

	guest := f.signIn(t, mail)
	token := access(f.authenticate(t, guest, appClient, loopback))
	inv = f.createInvite(t, owner, h.slug, mail, "creator")
	w := f.page(guest, "/invites/"+inv.Code, url.Values{})
	status(t, w, 303)
	h.next(t, func(m seenSync) bool { return m.member.Email == mail })
	eventually(t, func() bool {
		return count(f.s.readDB, `SELECT count(*) FROM deliveries WHERE company=? AND kind='member' AND link_required=1`, h.slug) == 1
	})

	// The invited person: accepted, not entered; no retry loop, no technical code.
	landing := f.page(guest, w.Header().Get("Location"), nil)
	status(t, landing, 200)
	pageContains(t, landing, "Convite aceito, mas o acesso", "ainda não foi liberado", "administrador precisa revisar", "Verificar novamente")
	pageLacks(t, landing, "Você entrou", "Acesso confirmado", "http-equiv", "Tentar agora", "link_required", "409", "Última resposta")

	// Both the private account page and the same link reopened on a different tab
	// must distinguish a local association from access recognized by the hub.
	for _, path := range []string{"/app", "/invites/" + inv.Code} {
		again := f.page(guest, path, nil)
		pageContains(t, again, "precisa vincular perfil anterior")
		pageLacks(t, again, "Você já participa", "acesso confirmado")
	}

	// The owner: invite accepted, access not confirmed, cause visible.
	people := f.page(b, "/companies/"+h.slug, nil)
	status(t, people, 200)
	pageContains(t, people, mail+"</strong> Membro — aceito, precisa vincular perfil anterior", colleagueMail+"</strong> Membro — acesso confirmado", "Última resposta do servidor da equipe")

	// A third member sees neither the cause nor the hub health.
	other := f.page(colleague, "/companies/"+h.slug, nil)
	status(t, other, 200)
	pageLacks(t, other, "precisa vincular", "aguardando", "Última resposta")
	pageContains(t, other, colleagueMail+"</strong> Membro — acesso confirmado")

	// API: the company stays listed and active; sync_state carries the cause.
	c := companyState(t, f, token, h.slug)
	if c.State != "active" || c.SyncState != syncLinkRequired {
		t.Fatalf("company view = %+v", c)
	}
	if got := memberStates(t, f, owner, h.slug); got[mail] != syncLinkRequired || got[founderEmail] != syncReady || got[colleagueMail] != syncReady {
		t.Fatalf("owner member view = %v", got)
	}
	if got := memberStates(t, f, colleagueToken, h.slug); got[mail] != "" || got[founderEmail] != "" || got[colleagueMail] != syncReady {
		t.Fatalf("third party saw another member's sync state: %v", got)
	}
	// Retrying does not fix an identity conflict and is refused silently.
	status(t, f.page(guest, "/companies/"+h.slug+"/members/"+f.profile(t, token).ID+"/sync", url.Values{}), 303)
	if count(f.s.readDB, `SELECT count(*) FROM deliveries WHERE company=? AND kind='member' AND link_required=1 AND due IS NULL`, h.slug) != 1 {
		t.Fatal("manual retry requeued a link_required delivery")
	}

	// After the reviewed link on the hub, the next reconcile clears it and the
	// same browser session and token observe the transition.
	h.linked.Store(true)
	f.s.reconcile(context.Background(), destination{h.slug, hubOrigin, hubPrefix, 1})
	h.next(t, func(m seenSync) bool { return m.member.Email == mail })
	eventually(t, func() bool { return companyState(t, f, token, h.slug).SyncState == syncReady })
	done := f.page(guest, "/companies/"+h.slug+"?joined=1&check=1", nil)
	status(t, done, 200)
	pageContains(t, done, "Acesso confirmado em equipe", "Conectar este computador", "não indica quem está online")
	pageLacks(t, done, "precisa vincular", "http-equiv")
	pageContains(t, f.page(b, "/companies/"+h.slug, nil), mail+"</strong> Membro — acesso confirmado")
}

func seedDelivery(f *fixture, slug, account string, rev int64, attempts int, link bool, due any, lastTS int64) {
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT INTO deliveries(id,company,account,kind,rev,body,due,attempts,link_required,last_ts) VALUES(?,?,?,'member',?,'{}',?,?,?,?)`, secret(16), slug, account, rev, due, attempts, link, lastTS)
	})
}

func TestSyncStateDerivation(t *testing.T) {
	if strconv.Itoa(syncFailedAfter) != syncFailedAfterSQL {
		t.Fatal("syncFailedAfter constants disagree")
	}
	f := newFixture(t, nil)
	ownerBrowser := f.signIn(t, founderEmail)
	memberBrowser := f.signIn(t, "member@example.test")
	seedGitHubCompany(f, "alfa", ownerBrowser, memberBrowser)
	owner := access(f.authenticate(t, ownerBrowser, appClient, loopback))
	m := access(f.authenticate(t, memberBrowser, appClient, loopback))
	id := f.profile(t, m).ID
	get := func() string { return companyState(t, f, m, "alfa").SyncState }
	clear := func() { f.s.write(func(tx *sql.Tx) { exec(tx, `DELETE FROM deliveries`) }) }
	setRev := func(rev int64) {
		f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE memberships SET rev=? WHERE company='alfa' AND account=?`, rev, id) })
	}

	if get() != syncReady {
		t.Fatal("acknowledged membership is not ready")
	}
	// Hub health is not sync: a fresh health stamp does not hide a blocked member,
	// and a never-healthy hub does not demote an acknowledged one.
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE companies SET last_health=NULL WHERE slug='alfa'`) })
	if get() != syncReady {
		t.Fatal("missing hub health changed sync state")
	}
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE companies SET last_health=? WHERE slug='alfa'`, f.s.unix()) })
	seedDelivery(f, "alfa", id, 1, 0, true, nil, 0)
	if get() != syncLinkRequired {
		t.Fatal("healthy hub hid link_required")
	}
	clear()
	seedDelivery(f, "alfa", id, 1, 0, false, f.s.unix(), 0)
	if get() != syncPending {
		t.Fatal("queued delivery is not pending")
	}
	clear()
	seedDelivery(f, "alfa", id, 1, syncFailedAfter-1, false, f.s.unix()+16, 0)
	if get() != syncPending {
		t.Fatal("a few retries already reported as failed")
	}
	clear()
	seedDelivery(f, "alfa", id, 1, syncFailedAfter, false, f.s.unix()+32, 0)
	if get() != syncFailed {
		t.Fatal("repeated failures not reported")
	}
	// Old revision acknowledged (deleted), current one still queued: pending.
	clear()
	setRev(2)
	seedDelivery(f, "alfa", id, 2, 0, false, f.s.unix(), 0)
	if get() != syncPending {
		t.Fatal("ack of an older revision reported as ready")
	}
	// An older revision still blocks the current one (ordered delivery).
	clear()
	seedDelivery(f, "alfa", id, 1, 0, false, f.s.unix(), 0)
	if get() != syncPending {
		t.Fatal("blocked current revision reported as ready")
	}
	clear()
	// Existing semantics unchanged: only active companies and memberships listed.
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE companies SET state='pending' WHERE slug='alfa'`) })
	if len(f.activeCompanies(t, m)) != 0 {
		t.Fatal("inactive company listed")
	}
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE companies SET state='active' WHERE slug='alfa'`) })
	if got := memberStates(t, f, owner, "alfa"); got["member@example.test"] != syncReady || got[founderEmail] != syncReady {
		t.Fatalf("owner view = %v", got)
	}
	// Other API consumers of company do not gain the field.
	if strings.Contains(f.api("GET", "/me", m, "").Body.String(), "sync_state") {
		t.Fatal("sync_state leaked into /me")
	}
}

func TestSyncPageChecksAndRetryAreBounded(t *testing.T) {
	f := newFixture(t, nil) // no worker: deliveries stay where the test puts them
	ownerBrowser := f.signIn(t, founderEmail)
	memberBrowser := f.signIn(t, "member@example.test")
	outsider := f.signIn(t, "outsider@example.test")
	seedGitHubCompany(f, "alfa", ownerBrowser, memberBrowser)
	m := access(f.authenticate(t, memberBrowser, appClient, loopback))
	id := f.profile(t, m).ID
	page := "/companies/alfa"

	seedDelivery(f, "alfa", id, 1, 1, false, f.s.unix()+2, f.s.unix())
	w := f.page(memberBrowser, page+"?joined=1", nil)
	pageContains(t, w, "Convite aceito. Estamos conectando", "http-equiv=\"refresh\" content=\"5;url=/companies/alfa?check=1&amp;joined=1\"")
	pageLacks(t, w, "Acesso confirmado", "Tentar agora")
	w = f.page(memberBrowser, page+"?joined=1&check="+strconv.Itoa(syncChecksPending), nil)
	pageContains(t, w, "demorando mais que o normal", "Verificar novamente", "Tentar agora")
	pageLacks(t, w, "http-equiv")
	w = f.page(memberBrowser, page, nil)
	pageContains(t, w, "Estamos atualizando seu acesso")
	pageLacks(t, w, "Convite aceito")

	// failed: retry offered, no technical detail.
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE deliveries SET attempts=?,due=?,last_ts=? WHERE account=?`, syncFailedAfter+2, f.s.unix()+300, f.s.unix()-5, id)
	})
	w = f.page(memberBrowser, page+"?joined=1", nil)
	pageContains(t, w, "Convite aceito, mas ainda não conseguimos confirmar", "Tentar agora", "content=\"20;url=")
	pageLacks(t, w, "Você entrou", "Acesso confirmado", "503", "erro", "online")
	pageContains(t, f.page(ownerBrowser, page, nil), "member@example.test</strong> Membro — aceito, a equipe ainda não confirmou", "Tentar novamente")
	pageLacks(t, f.page(memberBrowser, page+"?check="+strconv.Itoa(syncChecksFailed), nil), "http-equiv")

	retry := "/companies/alfa/members/" + id + "/sync"
	due := func() (v int64) {
		scan(f.s.readDB.QueryRow(`SELECT due FROM deliveries WHERE account=?`, id), &v)
		return
	}
	attempts := func() int { return count(f.s.readDB, `SELECT attempts FROM deliveries WHERE account=?`, id) }
	before := due()
	// Too soon after the last attempt.
	w = f.page(memberBrowser, retry, url.Values{"joined": {"1"}})
	status(t, w, 303)
	if loc := w.Header().Get("Location"); loc != "/companies/alfa?check=1&joined=1&retry=wait" || due() != before {
		t.Fatalf("early retry: %s due=%d", loc, due())
	}
	pageContains(t, f.page(memberBrowser, w.Header().Get("Location"), nil), "Aguarde alguns segundos")
	// Third parties cannot trigger retries for someone else.
	creatorID := id
	status(t, f.page(outsider, retry, url.Values{}), 403)
	f.clock.Add(syncManualInterval)
	w = f.page(memberBrowser, retry, url.Values{})
	status(t, w, 303)
	if loc := w.Header().Get("Location"); loc != "/companies/alfa?check=1&retry=queued" || due() != f.s.unix() || attempts() != syncFailedAfter+2 {
		t.Fatalf("retry: %s due=%d attempts=%d", loc, due(), attempts())
	}
	pageContains(t, f.page(memberBrowser, w.Header().Get("Location"), nil), "Nova tentativa iniciada")
	// The owner can retry for a member; a member cannot retry for the owner.
	owner := access(f.authenticate(t, ownerBrowser, appClient, loopback))
	ownerID := f.profile(t, owner).ID
	status(t, f.page(memberBrowser, "/companies/alfa/members/"+ownerID+"/sync", url.Values{}), 403)
	status(t, f.page(ownerBrowser, "/companies/alfa/members/"+creatorID+"/sync", url.Values{}), 303)

	// Ready again: a re-check shows the confirmation; plain visits stay quiet.
	f.s.write(func(tx *sql.Tx) { exec(tx, `DELETE FROM deliveries`) })
	pageContains(t, f.page(memberBrowser, page+"?check=3", nil), "Acesso confirmado em alfa")
	pageLacks(t, f.page(memberBrowser, page, nil), "Acesso confirmado em", "Convite aceito", "http-equiv")
}
