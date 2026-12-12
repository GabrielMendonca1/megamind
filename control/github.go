package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const githubStateAge = 600

type githubConfig struct {
	Rev            int64  `json:"rev"`
	Org            string `json:"org"`
	OrgID          int64  `json:"org_id"`
	InstallationID int64  `json:"installation_id"`
}

type githubView struct {
	Org         string `json:"org"`
	ConnectedAt string `json:"connected_at"`
}

func viewGitHub(org sql.NullString, connected sql.NullInt64) *githubView {
	if !org.Valid || !connected.Valid {
		return nil
	}
	return &githubView{Org: org.String, ConnectedAt: date(connected.Int64)}
}

type githubState struct {
	session, company, attempt string
	generation, rev, expires  int64
}

func (s *site) checkGitHubState(tx *sql.Tx, st githubState, actor string) {
	if st.expires <= s.unix() || count(tx, `SELECT count(*) FROM browser_sessions WHERE hash=? AND account=? AND expires_at>?`, st.session, actor, s.unix()) == 0 {
		invalidGitHubState()
	}
	requireMember(tx, st.company, actor, true)
	if count(tx, `SELECT count(*) FROM companies WHERE slug=? AND generation=?`, st.company, st.generation) == 0 || githubRevision(tx, st.company) != st.rev {
		invalidGitHubState()
	}
	if st.attempt == "" || count(tx, `SELECT count(*) FROM github_attempts WHERE session=? AND company=? AND attempt=?`, st.session, st.company, st.attempt) == 0 {
		// A newer Connect started in this browser session: this step is stale.
		invalidGitHubState()
	}
}

func githubRevision(q queryer, company string) (rev int64) {
	scan(q.QueryRow(`SELECT rev FROM github_revisions WHERE company=?`, company), &rev)
	return
}

func invalidGitHubState() {
	fail(400, "github_invalid_state", "Sessão do GitHub inválida ou expirada. Comece novamente.")
}
func githubUnavailable() {
	fail(502, "github_unavailable", "Não foi possível consultar o GitHub. Tente novamente.")
}
func requireGitHubDisconnected(q queryer, company string) {
	if count(q, `SELECT count(*) FROM company_github WHERE company=?`, company) != 0 {
		fail(409, "github_already_connected", "Desconecte a organização atual antes de conectar outra.")
	}
}
func requireGitHubOrgUnbound(q queryer, company string, orgID, installationID int64) {
	var existing string
	if scan(q.QueryRow(`SELECT company FROM company_github WHERE company<>? AND (org_id=? OR installation_id=?) LIMIT 1`, company, orgID, installationID), &existing) {
		fail(409, "github_org_already_bound", "Esta organização GitHub já está conectada à empresa "+existing+".")
	}
}

func (s *site) issueGitHubState(tx *sql.Tx, st githubState, stage string, data any) string {
	v := secret(32)
	exec(tx, `DELETE FROM github_states WHERE session=? AND company=?`, st.session, st.company)
	exec(tx, `INSERT INTO github_states VALUES(?,?,?,?,?,?,?,?)`, hash(v), st.session, st.company, st.generation, st.rev, stage, st.expires,
		jsonText(map[string]any{"attempt": st.attempt, "data": data}))
	return v
}

type githubStateData struct {
	Attempt string          `json:"attempt"`
	Data    json.RawMessage `json:"data"`
}

func (s *site) takeGitHubState(r *http.Request, actor, v, stage, slug string, data any) (st githubState) {
	if v == "" {
		invalidGitHubState()
	}
	st.session = hash(cookieValue(r, sessionCookie))
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		var body string
		if !scan(tx.QueryRow(`DELETE FROM github_states WHERE hash=? AND session=? AND stage=? AND expires_at>? AND (?='' OR company=?) RETURNING company,generation,rev,expires_at,data`,
			hash(v), st.session, stage, s.unix(), slug, slug), &st.company, &st.generation, &st.rev, &st.expires, &body) {
			return
		}
		var wrapped githubStateData
		must(json.Unmarshal([]byte(body), &wrapped))
		st.attempt = wrapped.Attempt
		if data != nil && len(wrapped.Data) > 0 && string(wrapped.Data) != "null" {
			must(json.Unmarshal(wrapped.Data, data))
		}
	})
	if st.company == "" {
		invalidGitHubState()
	}
	s.writeRequest(r.Context(), func(tx *sql.Tx) { s.checkGitHubState(tx, st, actor) })
	return
}

func (s *site) githubRoutes(m *http.ServeMux) {
	route := func(pattern string, f func(http.ResponseWriter, *http.Request, account)) {
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			defer githubErrors(w)
			a := s.browser(r)
			if a.ID == "" {
				fail(401, "login_required", "Entre novamente para conectar o GitHub.")
			}
			if r.Method == http.MethodPost {
				webForm(r)
			}
			f(w, r, a)
		})
	}
	route("POST /companies/{slug}/github/connect", s.githubConnect)
	route("GET /github/oauth/callback", s.githubOAuthCallback)
	route("POST /companies/{slug}/github/select", s.githubSelect)
	route("GET /github/setup", s.githubSetup)
	route("POST /companies/{slug}/github/disconnect", s.githubDisconnect)
	m.HandleFunc("POST /github/webhook", func(w http.ResponseWriter, r *http.Request) { defer githubErrors(w); s.githubWebhook(w, r) })
}

// The GitHub feature uses the additive error envelope without changing existing site APIs.
func githubErrors(w http.ResponseWriter) {
	if p := recover(); p != nil {
		if f, ok := p.(fault); ok {
			if f.code == "forbidden" {
				f.message = "Esta operação exige permissão de proprietário."
			}
			respond(w, f.status, map[string]any{"error": map[string]string{"code": f.code, "message": f.message}})
			return
		}
		panic(p)
	}
}

func (s *site) githubConnect(w http.ResponseWriter, r *http.Request, a account) {
	st := githubState{company: r.PathValue("slug"), session: hash(cookieValue(r, sessionCookie)), expires: s.unix() + githubStateAge}
	var v string
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		requireMember(tx, st.company, a.ID, true)
		requireGitHubDisconnected(tx, st.company)
		scan(tx.QueryRow(`SELECT generation FROM companies WHERE slug=?`, st.company), &st.generation)
		st.rev = githubRevision(tx, st.company)
		st.attempt = secret(16)
		exec(tx, `DELETE FROM github_attempts WHERE expires_at<=?`, s.unix())
		exec(tx, `INSERT INTO github_attempts VALUES(?,?,?,?) ON CONFLICT(session,company) DO UPDATE SET attempt=excluded.attempt, expires_at=excluded.expires_at`, st.session, st.company, st.attempt, st.expires)
		s.checkGitHubState(tx, st, a.ID)
		v = s.issueGitHubState(tx, st, "oauth", nil)
	})
	query := url.Values{"client_id": {s.github.clientID}, "redirect_uri": {s.issuer + "/github/oauth/callback"}, "state": {v}}
	http.Redirect(w, r, s.github.webBase+"/login/oauth/authorize?"+query.Encode(), 303)
}

func (s *site) githubOAuthCallback(w http.ResponseWriter, r *http.Request, a account) {
	v := r.URL.Query().Get("state")
	var stage string
	scan(s.readDB.QueryRow(`SELECT stage FROM github_states WHERE hash=?`, hash(v)), &stage)
	if stage != "verify" {
		stage = "oauth"
	}
	var target githubOrg
	st := s.takeGitHubState(r, a.ID, v, stage, "", &target)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	token, err := s.github.exchange(ctx, r.URL.Query().Get("code"), s.issuer+"/github/oauth/callback")
	if err != nil {
		githubUnavailable()
	}
	if stage == "verify" {
		// After a fresh install: the installation was resolved with the App
		// JWT at setup; now the user's own token must reach that installation
		// and administer its org, so a third party's installation_id fails.
		s.requireGitHubAdmin(ctx, token, target)
		s.connectGitHub(r.Context(), st, a.ID, target, target.Installation)
		http.Redirect(w, r, "/companies/"+st.company, 303)
		return
	}
	orgs, missingMembers, err := s.github.organizations(ctx, token)
	if err != nil {
		githubUnavailable()
	}
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		s.checkGitHubState(tx, st, a.ID)
		requireGitHubDisconnected(tx, st.company)
		v = s.issueGitHubState(tx, st, "select", orgs)
	})
	bound := map[int64]string{}
	rows(s.readDB, func(r *sql.Rows) {
		var orgID int64
		var comp string
		scan(r, &orgID, &comp)
		bound[orgID] = comp
	}, `SELECT org_id,company FROM company_github WHERE company<>?`, st.company)
	type orgOption struct {
		githubOrg
		BoundTo string
	}
	options := make([]orgOption, 0, len(orgs))
	for _, o := range orgs {
		options = append(options, orgOption{githubOrg: o, BoundTo: bound[o.ID]})
	}
	render(w, "githubSelect", struct {
		Slug, State    string
		Orgs           []orgOption
		MissingMembers bool
	}{st.company, v, options, missingMembers})
}

func githubMembersPermission() {
	fail(403, "github_members_permission", "O App megamind-app precisa da permissão Organization → Members: Read-only para confirmar que você administra a organização.")
}

func (s *site) requireGitHubAdmin(ctx context.Context, token string, org githubOrg) {
	notAdmin := func() {
		fail(403, "github_not_admin", "Você precisa administrar a organização escolhida no GitHub.")
	}
	installs, err := s.github.userInstallations(ctx, token)
	if err != nil {
		githubUnavailable()
	}
	reachable := false
	for _, i := range installs {
		if i.ID == org.Installation && i.Account.ID == org.ID {
			reachable = true
		}
	}
	admin, _, err := s.github.orgAdmin(ctx, token, org.Login)
	if errors.Is(err, errGitHubForbidden) {
		githubMembersPermission()
	}
	if err != nil {
		githubUnavailable()
	}
	if !reachable || !admin {
		notAdmin()
	}
}

func (s *site) githubSelect(w http.ResponseWriter, r *http.Request, a account) {
	var orgs []githubOrg
	st := s.takeGitHubState(r, a.ID, r.PostForm.Get("state"), "select", r.PathValue("slug"), &orgs)
	if r.PostForm.Get("org_id") == "new" {
		var v string
		s.writeRequest(r.Context(), func(tx *sql.Tx) {
			s.checkGitHubState(tx, st, a.ID)
			requireGitHubDisconnected(tx, st.company)
			v = s.issueGitHubState(tx, st, "install", nil)
		})
		link := s.github.webBase + "/apps/" + s.github.slug + "/installations/new?" + url.Values{"state": {v}}.Encode()
		render(w, "githubInstall", struct{ Slug, Org, URL string }{st.company, "", link})
		return
	}
	id, _ := strconv.ParseInt(r.PostForm.Get("org_id"), 10, 64)
	for _, o := range orgs {
		if o.ID != id {
			continue
		}
		if o.Installation > 0 {
			s.connectGitHub(r.Context(), st, a.ID, o, o.Installation)
			http.Redirect(w, r, "/companies/"+st.company, 303)
			return
		}
		var v string
		s.writeRequest(r.Context(), func(tx *sql.Tx) {
			s.checkGitHubState(tx, st, a.ID)
			requireGitHubDisconnected(tx, st.company)
			requireGitHubOrgUnbound(tx, st.company, o.ID, o.Installation)
			v = s.issueGitHubState(tx, st, "install", o)
		})
		link := s.github.webBase + "/apps/" + s.github.slug + "/installations/new?" + url.Values{"state": {v}}.Encode()
		render(w, "githubInstall", struct{ Slug, Org, URL string }{st.company, o.Login, link})
		return
	}
	fail(403, "github_not_admin", "Você precisa administrar a organização escolhida no GitHub.")
}

// githubSetup is GitHub's redirect after an install. installation_id comes
// from the browser, so it is only a claim: resolve it with the App JWT, then
// send the user through authorization again (stage verify) to prove they
// reach that installation and administer its org.
func (s *site) githubSetup(w http.ResponseWriter, r *http.Request, a account) {
	st := s.takeGitHubState(r, a.ID, r.URL.Query().Get("state"), "install", "", nil)
	id, _ := strconv.ParseInt(r.URL.Query().Get("installation_id"), 10, 64)
	if id <= 0 {
		fail(403, "github_org_mismatch", "A instalação não corresponde à organização escolhida.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	actual, err := s.github.installation(ctx, s.unix(), id)
	if err != nil {
		githubUnavailable()
	}
	if actual.Account.Type != "Organization" || actual.Account.ID <= 0 || actual.Account.Login == "" {
		fail(403, "github_personal_account", "Instale o App numa organização do GitHub, não numa conta pessoal.")
	}
	org := githubOrg{Login: actual.Account.Login, ID: actual.Account.ID, Installation: actual.ID}
	var v string
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		s.checkGitHubState(tx, st, a.ID)
		requireGitHubDisconnected(tx, st.company)
		requireGitHubOrgUnbound(tx, st.company, org.ID, org.Installation)
		v = s.issueGitHubState(tx, st, "verify", org)
	})
	query := url.Values{"client_id": {s.github.clientID}, "redirect_uri": {s.issuer + "/github/oauth/callback"}, "state": {v}}
	http.Redirect(w, r, s.github.webBase+"/login/oauth/authorize?"+query.Encode(), 303)
}

func (s *site) connectGitHub(ctx context.Context, st githubState, actor string, org githubOrg, installation int64) {
	mismatch := func() {
		fail(403, "github_org_mismatch", "A instalação não corresponde à organização escolhida.")
	}
	if installation <= 0 {
		mismatch()
	}
	actual, err := s.github.installation(ctx, s.unix(), installation)
	if err != nil {
		githubUnavailable()
	}
	// The organization is from the server-side, session-bound admin list, never form data.
	if actual.ID != installation || actual.Account.ID != org.ID || !strings.EqualFold(actual.Account.Login, org.Login) {
		mismatch()
	}
	s.writeRequest(ctx, func(tx *sql.Tx) {
		s.checkGitHubState(tx, st, actor)
		requireGitHubDisconnected(tx, st.company)
		requireGitHubOrgUnbound(tx, st.company, org.ID, installation)
		rev := bumpGitHubRevision(tx, st.company)
		now := s.unix()
		c := githubConfig{Rev: rev, Org: actual.Account.Login, OrgID: org.ID, InstallationID: installation}
		exec(tx, `INSERT INTO company_github VALUES(?,?,?,?,?,?,?)`, st.company, c.Org, c.OrgID, c.InstallationID, actor, now, rev)
		exec(tx, `DELETE FROM github_attempts WHERE session=? AND company=?`, st.session, st.company)
		exec(tx, `INSERT INTO github_refresh VALUES(?,?)`, st.company, now+githubRefreshInterval)
		s.queueGitHubConfig(tx, st.company, c)
	})
	s.kick()
}

func (s *site) githubDisconnect(w http.ResponseWriter, r *http.Request, a account) {
	slug := r.PathValue("slug")
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		requireMember(tx, slug, a.ID, true)
		if !s.disconnectGitHub(tx, slug) {
			fail(404, "github_not_connected", "Nenhuma organização GitHub conectada.")
		}
	})
	s.kick()
	http.Redirect(w, r, "/companies/"+slug, 303)
}

func (s *site) githubWebhook(w http.ResponseWriter, r *http.Request) {
	defer admit(s.webhookSlots)()
	invalidSignature := func() { fail(401, "github_invalid_signature", "Assinatura do GitHub inválida.") }
	raw, ok := strings.CutPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")
	sig, err := hex.DecodeString(raw)
	if !ok || err != nil || len(sig) != sha256.Size {
		invalidSignature()
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(400, "github_invalid_webhook", "Evento do GitHub inválido.")
	}
	mac := hmac.New(sha256.New, []byte(s.github.webhookSecret))
	mac.Write(body)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		invalidSignature()
	}
	event := r.Header.Get("X-GitHub-Event")
	switch event {
	case "installation", "installation_repositories", "repository":
	default:
		w.WriteHeader(204)
		return
	}
	var payload struct {
		Action       string
		Installation struct{ ID int64 }
	}
	if json.Unmarshal(body, &payload) != nil {
		fail(400, "github_invalid_webhook", "Evento do GitHub inválido.")
	}
	if payload.Installation.ID <= 0 {
		w.WriteHeader(204)
		return
	}
	fingerprint := hash(event + "\n" + string(body))
	delivery := r.Header.Get("X-GitHub-Delivery")
	const matchingDelivery = `(hash=? OR delivery=NULLIF(?,''))`
	if count(s.readDB, `SELECT count(*) FROM github_webhook_deliveries WHERE `+matchingDelivery+` AND expires_at>?`, fingerprint, delivery, s.unix()) != 0 {
		w.WriteHeader(204)
		return
	}
	deleted := event == "installation" && payload.Action == "deleted"
	confirmed := false
	if deleted {
		// GitHub signs the body, not X-GitHub-Event. Confirm before disconnecting.
		_, err := s.github.installation(r.Context(), s.unix(), payload.Installation.ID)
		switch err {
		case errGitHubNotFound:
			confirmed = true
		case nil:
		default:
			githubUnavailable()
		}
	}
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		// Record and enqueue together. A concurrent duplicate cannot enqueue twice,
		// and a failed upstream check or database transaction remains retryable.
		now := s.unix()
		exec(tx, `DELETE FROM github_webhook_deliveries WHERE `+matchingDelivery+` AND expires_at<=?`, fingerprint, delivery, now)
		if exec(tx, `INSERT INTO github_webhook_deliveries VALUES(?,NULLIF(?,''),?) ON CONFLICT DO NOTHING`, fingerprint, delivery, now+7*24*60*60) == 0 {
			return
		}
		type connection struct {
			slug string
			rev  int64
		}
		var companies []connection
		rows(tx, func(r *sql.Rows) { var c connection; scan(r, &c.slug, &c.rev); companies = append(companies, c) }, `SELECT g.company,g.rev FROM company_github g JOIN companies c ON c.slug=g.company WHERE g.installation_id=? AND c.state IN ('active','pending')`, payload.Installation.ID)
		for _, c := range companies {
			if confirmed {
				s.disconnectGitHub(tx, c.slug)
			} else if !deleted {
				s.queueGitHubRefresh(tx, c.slug, c.rev, true)
			}
		}
	})
	s.kick()
	w.WriteHeader(204)
}
