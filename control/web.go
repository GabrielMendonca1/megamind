package main

import (
	"database/sql"
	"embed"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Public pages derive absolute links from the configured issuer, never Host.
type PublicPage struct {
	Issuer, Path, Title, Description string
}

type loginData struct {
	Email, Next, Issuer, Message, Delivery string
	Invite                                 bool
	Sent                                   bool
}

//go:embed web/*.html web/assets/*.png web/assets/*.css web/assets/*.svg web/setup/*
var webFiles embed.FS

var pages = template.Must(template.ParseFS(webFiles, "web/*.html"))

// Set before WriteHeader on error pages too. Only HTML can load the local
// stylesheet and artwork; scripts, inline styles and external assets stay blocked.
func htmlHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; frame-ancestors 'none'; base-uri 'none'")
}

func render(w http.ResponseWriter, page string, data any) {
	htmlHeaders(w)
	if err := pages.ExecuteTemplate(w, page, data); err != nil {
		panic(err)
	}
}
func localNext(v string) string {
	u, e := url.Parse(v)
	if e == nil && !u.IsAbs() && u.Host == "" && u.Fragment == "" && strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//") && !strings.ContainsAny(u.Path, "\\\r\n") && len(v) < 8192 {
		if u.Path == "/" || u.Path == "/app" || u.Path == "/authorize" || strings.HasPrefix(u.Path, "/invites/") || strings.HasPrefix(u.Path, "/companies/") {
			return u.RequestURI()
		}
	}
	return "/"
}
func (s *site) loginPage(w http.ResponseWriter, d loginData) {
	if d.Issuer == "" {
		d.Issuer = s.issuer
	}
	d.Invite = strings.HasPrefix(d.Next, "/invites/")
	render(w, "login", d)
}
func (s *site) signedIn(w http.ResponseWriter, r *http.Request) (account, bool) {
	a := s.browser(r)
	if a.ID == "" {
		if r.Method == http.MethodGet {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), 303)
		} else {
			fail(401, "login_required", "Sign in again")
		}
		return a, false
	}
	return a, true
}
func webForm(r *http.Request) {
	// Same-origin forms may send Origin: null under our no-referrer policy.
	// Older browsers that do not send Fetch Metadata must prove their origin.
	if r.Header.Get("Sec-Fetch-Site") == "same-origin" {
		form(r)
		return
	}
	v := r.Header.Get("Origin")
	if v == "" {
		v = r.Referer()
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, r.Host) {
		forbidden()
	}
	form(r)
}
func (s *site) loginStep(r *http.Request, next string) loginData {
	d := loginData{Next: next}
	if token := cookieValue(r, loginCookie); token != "" {
		var digest string
		d.Sent = scan(s.readDB.QueryRow(`SELECT email,code_hash FROM login_codes WHERE txn=? AND code_hash<>'' AND expires_at>?`, hash(token), s.unix()), &d.Email, &digest)
		if d.Sent {
			d.Delivery = s.deliveryLabel("otp:" + hash(digest))
		}
	}
	return d
}

// Keep machine-facing JSON errors unchanged. Browsers can resume the same
// challenge and invitation without re-sending or seeing raw API errors.
func (s *site) webError(w http.ResponseWriter, r *http.Request, f fault) bool {
	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		return false
	}
	if r.URL.Path == "/login/send" || r.URL.Path == "/login/verify" {
		d := s.loginStep(r, localNext(r.PostForm.Get("next")))
		switch f.code {
		case "login_busy":
			d.Message = "Aguarde o envio em andamento. Depois, atualize a página para continuar."
		case "invalid_email":
			d.Message = "Confira o endereço de e-mail."
			d.Sent = false
		case "invalid_code":
			d.Message = "Código inválido ou expirado. Confira o último e-mail ou solicite outro código."
		case "mail_unavailable":
			d.Message = "Não foi possível enviar. Tente novamente em instantes."
		case "rate_limited":
			d.Message = "Limite de tentativas atingido. Aguarde antes de tentar novamente."
		default:
			return false
		}
		htmlHeaders(w)
		w.WriteHeader(f.status)
		s.loginPage(w, d)
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/invites/") || strings.HasPrefix(r.URL.Path, "/app/invites/") || strings.HasPrefix(r.URL.Path, "/companies/") {
		msg := map[string]string{
			"owner_email_required": "Para convidar um administrador, informe o e-mail dele. Convites apenas por link são para membros.",
			"invite_role_conflict": "Há convites com permissões diferentes para este endereço. Peça ao administrador para revisar e revogar os convites incorretos antes de continuar.",
		}[f.code]
		if msg != "" {
			htmlHeaders(w)
			w.WriteHeader(f.status)
			render(w, "notice", msg)
			return true
		}
	}
	if strings.HasPrefix(r.URL.Path, "/invites/") && (f.code == "invite_invalid" || f.code == "email_mismatch" || f.code == "company_inactive") {
		htmlHeaders(w)
		w.WriteHeader(f.status)
		render(w, "notice", "Não foi possível aceitar. Verifique a conta ou solicite outro convite.")
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/app/invites/") && (f.code == "invite_invalid" || f.code == "company_inactive") {
		htmlHeaders(w)
		w.WriteHeader(f.status)
		render(w, "notice", "Este convite não está mais disponível. Atualize seus convites ou peça outro ao administrador.")
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/companies/") && strings.Contains(r.URL.Path, "/invites/") {
		message := map[string]string{
			"invite_used":     "Este convite já foi aceito. Nada foi alterado.",
			"invite_replaced": "Este link já foi revogado ou substituído. Para outro link, crie um novo convite.",
			"already_member":  "Esta pessoa já participa da organização. Nada foi alterado.",
		}[f.code]
		if message == "" {
			return false
		}
		htmlHeaders(w)
		w.WriteHeader(f.status)
		render(w, "notice", message)
		return true
	}
	return false
}

func (s *site) webRoutes(m *http.ServeMux) {
	// Serve only public artwork and CSS, never templates or setup scripts.
	assets, err := webFiles.ReadDir("web/assets")
	if err != nil {
		panic(err)
	}
	for _, asset := range assets {
		path := "/assets/" + asset.Name()
		m.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "public, max-age=300")
			http.ServeFileFS(w, r, webFiles, "web"+path)
		})
	}
	m.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		// Give the form a challenge before a double click can send two
		// independent cookie-less requests. Never rotate a live challenge.
		if cookieValue(r, loginCookie) == "" {
			setCookie(w, loginCookie, secret(32), 3600)
		}
		d := loginData{Next: localNext(r.URL.Query().Get("next"))}
		if r.URL.Query().Get("step") == "code" {
			d = s.loginStep(r, d.Next)
			if !d.Sent {
				d.Message = "Este código expirou ou já foi usado. Solicite outro para continuar."
			}
		}
		s.loginPage(w, d)
	})
	m.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) {
		render(w, "docs", PublicPage{s.issuer, "/docs", "Primeiros passos", "Aprenda a entrar em uma equipe, conectar um agente, trocar de computador e hospedar o Megamind."})
	})
	m.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "User-agent: *\nAllow: /\nSitemap: "+s.issuer+"/sitemap.xml\n")
	})
	m.HandleFunc("GET /sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		io.WriteString(w, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
		for _, path := range []string{"/", "/docs", "/baixar"} {
			io.WriteString(w, "<url><loc>"+template.HTMLEscapeString(s.issuer+path)+"</loc></url>")
		}
		io.WriteString(w, "</urlset>")
	})
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		a := s.browser(r)
		if a.ID == "" {
			render(w, "home", PublicPage{s.issuer, "/", "Desenvolvimento multiplayer", "Trabalhe com pessoas e agentes de IA no mesmo projeto. Instale o Megamind, conecte seu agente ou entre na sua equipe."})
			return
		}
		s.accountPage(w, a)
	})
	m.HandleFunc("GET /app", func(w http.ResponseWriter, r *http.Request) {
		if a, ok := s.signedIn(w, r); ok {
			s.accountPage(w, a)
		}
	})
	m.HandleFunc("GET /companies/{slug}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		slug := r.PathValue("slug")
		p, owner := s.members(slug, a.ID)
		var name string
		var health sql.NullInt64
		var org sql.NullString
		var connected sql.NullInt64
		scan(s.readDB.QueryRow(`SELECT c.name,c.last_health,g.org,g.connected_at FROM companies c LEFT JOIN company_github g ON g.company=c.slug WHERE c.slug=?`, slug), &name, &health, &org, &connected)
		if slug == "lumen" {
			name = "Personal"
		}
		last := "desconhecida"
		if health.Valid {
			last = date(health.Int64)
		}
		var recent []inviteRow
		var hooks []hookProgress
		if owner {
			recent = s.inviteHistory(slug, a.ID)
			hooks = s.recentHooks(slug, a.ID)
		}
		sync := s.ownSyncView(slug, a.ID, r.URL.Query())
		render(w, "people", struct {
			Events                    []hookProgress
			Recent                    []inviteRow
			Joined                    bool
			Slug, Actor, Name, Health string
			People                    []member
			Owner, GitHubEnabled      bool
			GitHub                    *githubView
			Sync                      syncView
			CanReview                 bool
		}{hooks, recent, sync.Joined, slug, a.ID, name, last, p, owner, s.github != nil, viewGitHub(org, connected), sync, owner && s.legacyReviewAvailable(slug, a.ID)})
	})
	m.HandleFunc("POST /companies/{slug}/invites", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		webForm(r)
		render(w, "newInvite", s.makeInvite(r.PathValue("slug"), a.ID, r.PostForm.Get("email"), r.PostForm.Get("role")))
	})
	m.HandleFunc("POST /companies/{slug}/members/{account}/{action}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		webForm(r)
		next := ""
		switch r.PathValue("action") {
		case "remove":
		case "role":
			next = r.PostForm.Get("role")
			if !roleOK(next) {
				fail(400, "invalid_role", "Use owner or creator")
			}
		default:
			notFound()
		}
		slug, target := r.PathValue("slug"), r.PathValue("account")
		s.changeMember(slug, a.ID, target, next)
		dst := "/companies/" + slug
		if next == "" && a.ID == target {
			dst = "/"
		}
		http.Redirect(w, r, dst, 303)
	})
	m.HandleFunc("GET /invites/{code}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		l, found := s.inviteByCode(a, r.PathValue("code"))
		if found && l.Member {
			// Returning to a used (or any) link of a company the account already
			// belongs to: open it, never consume or re-offer the invitation.
			render(w, "inviteMember", struct {
				Name, Slug, SyncState string
				Valid                 bool
			}{l.Name, l.Slug, memberSync(s.readDB, l.Slug, a.ID), l.Valid})
			return
		}
		if !found || !l.Valid {
			htmlHeaders(w)
			w.WriteHeader(http.StatusGone)
			render(w, "inviteGone", struct {
				Email, Next string
				Pending     int
			}{a.Email, r.URL.Path, len(s.pendingInvites(a))})
			return
		}
		mismatch := l.Email != "" && l.Email != a.Email
		if mismatch {
			l.Name, l.Role, l.Expires = "outra conta", "", ""
		}
		render(w, "accept", struct {
			Name, Email, Role, Next, Expires string
			Mismatch                         bool
			Pending                          int
		}{l.Name, a.Email, l.Role, r.URL.Path, l.Expires, mismatch, len(s.pendingInvites(a))})
	})
	m.HandleFunc("POST /invites/{code}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.browserPost(w, r, r.URL.Path)
		if !ok {
			return
		}
		webForm(r)
		if l, found := s.inviteByCode(a, r.PathValue("code")); found && l.Member {
			// Repeated submit or back button after acceptance: same destination,
			// no second consumption. Other accounts still go through acceptInvite.
			http.Redirect(w, r, "/companies/"+l.Slug, 303)
			return
		}
		slug := s.acceptInvite(a, r.PathValue("code"))
		http.Redirect(w, r, "/companies/"+slug+"?joined=1", 303)
	})
	// Explicit acceptance from the private list in /app. The ID alone is not a
	// capability: the invitation must be addressed to the session's email.
	m.HandleFunc("POST /app/invites/{id}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.browserPost(w, r, "/app")
		if !ok {
			return
		}
		webForm(r)
		slug := s.acceptInviteID(a, r.PathValue("id"))
		http.Redirect(w, r, "/companies/"+slug+"?joined=1", 303)
	})
	m.HandleFunc("POST /companies/{slug}/invites/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		webForm(r)
		slug, id := r.PathValue("slug"), r.PathValue("id")
		switch r.PathValue("action") {
		case "revoke":
			s.revokeInvite(slug, a.ID, id)
			http.Redirect(w, r, "/companies/"+slug+"#convites", 303)
		case "reissue":
			result, _ := s.reissueInvite(slug, a.ID, id)
			render(w, "newInvite", result)
		default:
			notFound()
		}
	})
	// Ends only this browser session. Switching accounts (/login) also replaces
	// only this browser's session; other devices and clients are kept.
	m.HandleFunc("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		webForm(r)
		if v := cookieValue(r, sessionCookie); v != "" {
			s.write(func(tx *sql.Tx) { exec(tx, `DELETE FROM browser_sessions WHERE hash=?`, hash(v)) })
		}
		setCookie(w, sessionCookie, "", -1)
		http.Redirect(w, r, "/login?next=/app", 303)
	})
	m.HandleFunc("POST /logout-all", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		webForm(r)
		s.logoutAll(a)
		setCookie(w, sessionCookie, "", -1)
		http.Redirect(w, r, "/login", 303)
	})
}

// The Compose frontend is the only process (besides control) with access to
// the Unix socket. Never honor the forwarded address on a TCP listener.
func withFrontendIP(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ip := net.ParseIP(r.Header.Get("X-Control-Client-IP")); ip != nil {
			r.RemoteAddr = net.JoinHostPort(ip.String(), "0")
		}
		h.ServeHTTP(w, r)
	})
}

// browserPost resumes a browser form after the session expired: back to the
// login with the same destination, without performing the action.
func (s *site) browserPost(w http.ResponseWriter, r *http.Request, next string) (account, bool) {
	a := s.browser(r)
	if a.ID == "" && strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(localNext(next)), 303)
		return a, false
	}
	return s.signedIn(w, r)
}

func (s *site) accountPage(w http.ResponseWriter, a account) {
	pending := []string{}
	rows(s.readDB, func(r *sql.Rows) { var slug string; scan(r, &slug); pending = append(pending, slug) }, `SELECT DISTINCT company FROM deliveries WHERE account=? AND kind='logout' ORDER BY company`, a.ID)
	authorized := count(s.readDB, `SELECT EXISTS(SELECT 1 FROM families f JOIN refresh_tokens t ON t.family=f.id WHERE f.account=? AND f.client=? AND f.revoked=0 AND t.spent=0 AND t.expires_at>?)`, a.ID, appClient, s.unix()) == 1
	_, personal := s.personalSnapshot(s.readDB, a.ID)
	duet := count(s.readDB, `SELECT EXISTS(SELECT 1 FROM families f JOIN refresh_tokens t ON t.family=f.id WHERE f.account=? AND f.client=? AND f.revoked=0 AND t.spent=0 AND t.expires_at>?)`, a.ID, brokerClient, s.unix()) == 1
	render(w, "companies", struct {
		Email, Issuer string
		Companies     []company
		Pending       []string
		Invites       []pendingInvite
		Authorized    bool
		Personal      []personalSession
		Duet          bool
	}{a.Email, s.issuer, s.companies(a.ID), pending, s.pendingInvites(a), authorized, personal, duet})
}
