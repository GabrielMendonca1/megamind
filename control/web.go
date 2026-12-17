package main

import (
	"database/sql"
	"embed"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strings"
)

type loginData struct {
	Email, Next, Issuer, Message, Delivery string
	Invite                                 bool
	Sent                                   bool
}

//go:embed web/*.html web/setup/*
var webFiles embed.FS

var pages = template.Must(template.ParseFS(webFiles, "web/*.html"))

func render(w http.ResponseWriter, page string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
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
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(f.status)
		s.loginPage(w, d)
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/invites/") && (f.code == "invite_invalid" || f.code == "email_mismatch" || f.code == "company_inactive") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(f.status)
		render(w, "notice", "Não foi possível aceitar. Verifique a conta ou solicite outro convite.")
		return true
	}
	return false
}

func (s *site) webRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		d := loginData{Next: localNext(r.URL.Query().Get("next"))}
		if r.URL.Query().Get("step") == "code" {
			d = s.loginStep(r, d.Next)
			if !d.Sent {
				d.Message = "Este código expirou ou já foi usado. Solicite outro para continuar."
			}
		}
		s.loginPage(w, d)
	})
	m.HandleFunc("GET /docs", func(w http.ResponseWriter, r *http.Request) { render(w, "docs", struct{ Issuer string }{s.issuer}) })
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		a := s.browser(r)
		if a.ID == "" {
			render(w, "home", nil)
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
		var recent []inviteProgress
		var hooks []hookProgress
		if owner {
			recent = s.recentInvites(slug, a.ID)
			hooks = s.recentHooks(slug, a.ID)
		}
		sync := s.ownSyncView(slug, a.ID, r.URL.Query())
		render(w, "people", struct {
			Events                    []hookProgress
			Recent                    []inviteProgress
			Joined                    bool
			Slug, Actor, Name, Health string
			People                    []member
			Owner, GitHubEnabled      bool
			GitHub                    *githubView
			Sync                      syncView
		}{hooks, recent, sync.Joined, slug, a.ID, name, last, p, owner, s.github != nil, viewGitHub(org, connected), sync})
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
		if ok {
			var name, email, role string
			if !scan(s.readDB.QueryRow(`SELECT c.name,i.email,i.role FROM invites i JOIN companies c ON c.slug=i.company JOIN memberships m ON m.company=c.slug AND m.account=i.inviter WHERE i.code_hash=? AND i.used_at IS NULL AND i.revoked=0 AND i.expires_at>? AND c.state='active' AND m.state='active' AND m.role='owner'`, hash(r.PathValue("code")), s.unix()), &name, &email, &role) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusGone)
				render(w, "notice", "Convite já usado, inválido ou expirado. Confira suas organizações ou peça outro link.")
				return
			}
			mismatch := email != "" && email != a.Email
			if mismatch {
				name = "outra conta"
				role = ""
			}
			render(w, "accept", struct {
				Name, Email, Role, Next string
				Mismatch                bool
			}{name, a.Email, role, r.URL.Path, mismatch})
		}
	})
	m.HandleFunc("POST /invites/{code}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		webForm(r)
		slug := s.acceptInvite(a, r.PathValue("code"))
		http.Redirect(w, r, "/companies/"+slug+"?joined=1", 303)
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

func (s *site) accountPage(w http.ResponseWriter, a account) {
	pending := []string{}
	rows(s.readDB, func(r *sql.Rows) { var slug string; scan(r, &slug); pending = append(pending, slug) }, `SELECT DISTINCT company FROM deliveries WHERE account=? AND kind='logout' ORDER BY company`, a.ID)
	authorized := count(s.readDB, `SELECT EXISTS(SELECT 1 FROM families f JOIN refresh_tokens t ON t.family=f.id WHERE f.account=? AND f.client=? AND f.revoked=0 AND t.spent=0 AND t.expires_at>?)`, a.ID, appClient, s.unix()) == 1
	render(w, "companies", struct {
		Email, Issuer string
		Companies     []company
		Pending       []string
		Authorized    bool
	}{a.Email, s.issuer, s.companies(a.ID), pending, authorized})
}
