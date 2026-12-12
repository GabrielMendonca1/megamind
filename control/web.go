package main

import (
	"database/sql"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strings"
)

type loginData struct {
	Email, Next, Issuer string
	Sent                bool
}

var pages = template.Must(template.New("pages").Parse(`
{{define "head"}}<!doctype html><html lang="pt-BR"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Megamind</title>{{end}}
{{define "login"}}{{template "head"}}<h1>Entrar no Megamind</h1>
<details><summary>Instalar mm</summary><p>macOS:</p><pre>f=$(mktemp) &amp;&amp; c=$(curl -qfsS --proto '=https' --tlsv1.2 -o &quot;$f&quot; -w '%{http_code}' {{.Issuer}}/install.sh) &amp;&amp; [ &quot;$c&quot; = 200 ] &amp;&amp; sh &quot;$f&quot;; s=$?; rm -f &quot;$f&quot;; (exit $s)</pre><p>Windows:</p><pre>&amp; { $r = Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -ErrorAction Stop {{.Issuer}}/install.ps1; if ([int]$r.StatusCode -ne 200) { throw 'MM bootstrap requires HTTP 200' }; iex $r.Content }</pre>{{if ne .Issuer "https://megamind.ogtecnologia.com.br"}}<p>Conectar neste site:</p><pre>mm login --site {{.Issuer}}</pre>{{end}}</details>
<form method="post" action="/login/send"><input type="hidden" name="next" value="{{.Next}}"><label>E-mail <input name="email" type="email" required value="{{.Email}}" autocomplete="email"></label><button>{{if .Sent}}Reenviar{{else}}Enviar código{{end}}</button></form>
{{if .Sent}}<form method="post" action="/login/verify"><input type="hidden" name="next" value="{{.Next}}"><input type="hidden" name="email" value="{{.Email}}"><label>Código <input name="code" required inputmode="numeric" pattern="[0-9]{6}" autocomplete="one-time-code"></label><button>Entrar</button></form>{{end}}
<hr><section><p><strong>Megamind Open-Core (Apache 2.0)</strong> · <a href="/baixar">Baixar App Desktop</a> · <a href="https://github.com/GabrielMendonca1/megamind" rel="noopener">Código aberto &amp; Self-Host (GitHub)</a></p><p>Quer hospedagem gerenciada, implantação e atualizações prioritárias para sua empresa, escola ou universidade (incluindo módulos comerciais como RSI)? Fale com a equipe Megamind.</p></section>{{end}}
{{define "companies"}}{{template "head"}}<h1>Minhas empresas</h1><p>{{.Email}}</p><ul>{{range .Companies}}<li><a href="/companies/{{.Slug}}">{{.Name}}</a> ({{.Role}})</li>{{else}}<li>Nenhuma empresa</li>{{end}}</ul>
{{range .Pending}}<p>{{.}}: saída pendente</p>{{end}}<form action="/logout-all" method="post"><button>Sair de todos os lugares</button></form>{{end}}
{{define "people"}}{{template "head"}}<a href="/">Minhas empresas</a><h1>{{.Name}} — Pessoas</h1><p>Última resposta do hub: {{.Health}}</p>
{{if .GitHubEnabled}}<section><h2>GitHub</h2>
{{if .GitHub}}<p>Organização conectada: {{.GitHub.Org}} (<time datetime="{{.GitHub.ConnectedAt}}">{{.GitHub.ConnectedAt}}</time>)</p>
{{if .Owner}}<form method="post" action="/companies/{{.Slug}}/github/disconnect"><button>Desconectar</button></form>{{end}}
{{else}}{{if .Owner}}<form method="post" action="/companies/{{.Slug}}/github/connect"><button>Conectar GitHub</button></form>{{end}}{{end}}</section>{{end}}
<ul>{{range .People}}<li>{{.Email}} ({{.Role}}) {{if .LinkRequired}}— precisa vincular{{end}} {{if .LogoutPending}}— saída pendente{{end}}
{{if $.Owner}}<form method="post" action="/companies/{{$.Slug}}/members/{{.Account}}/role"><select name="role"><option {{if eq .Role "creator"}}selected{{end}}>creator</option><option {{if eq .Role "owner"}}selected{{end}}>owner</option></select><button>Mudar função</button></form>{{end}}
{{if or $.Owner (eq .Account $.Actor)}}<form method="post" action="/companies/{{$.Slug}}/members/{{.Account}}/remove"><button>{{if eq .Account $.Actor}}Sair da empresa{{else}}Remover{{end}}</button></form>{{end}}</li>{{end}}</ul>
{{if .Owner}}<form method="post" action="/companies/{{.Slug}}/invites"><label>E-mail opcional <input type="email" name="email"></label><select name="role"><option>creator</option><option>owner</option></select><button>Convidar</button></form>{{end}}{{end}}
{{define "githubSelect"}}{{template "head"}}<h1>Escolher organização do GitHub</h1>
{{if .MissingMembers}}<p>Algumas organizações não puderam ser verificadas: o App megamind-app precisa da permissão Organization → Members: Read-only (aprovada em cada organização).</p>{{end}}<ul>
{{range .Orgs}}<li>{{if .BoundTo}}<span>{{.Login}} — já conectada à empresa {{.BoundTo}}</span>{{else}}<form method="post" action="/companies/{{$.Slug}}/github/select">
<input type="hidden" name="state" value="{{$.State}}"><input type="hidden" name="org_id" value="{{.ID}}">
<button>{{.Login}}</button> — App instalado</form>{{end}}</li>
{{else}}<li>O App ainda não está instalado em nenhuma organização que você administra.</li>{{end}}</ul>
<form method="post" action="/companies/{{.Slug}}/github/select"><input type="hidden" name="state" value="{{.State}}"><input type="hidden" name="org_id" value="new"><button>Instalar em nova organização</button></form>
<a href="/companies/{{.Slug}}">Voltar à empresa</a>{{end}}
{{define "githubInstall"}}{{template "head"}}<h1>Instalar o App do GitHub</h1><p>{{if .Org}}Selecione a organização {{.Org}} no GitHub.{{else}}No GitHub, escolha a organização (você precisa ser Owner) e conclua a instalação. Depois o GitHub confirma sua conta e você volta para cá.{{end}}</p>
<a href="{{.URL}}">Instalar App</a> · <a href="/companies/{{.Slug}}">Voltar à empresa</a>{{end}}
{{define "authorizeConfirm"}}{{template "head"}}<h1>Autorizar acesso ao Megamind</h1><p>Conta: {{.Email}}</p><p>Aplicativo: {{.Client}}</p><p>Destino: <code>{{.Redirect}}</code></p><form method="post" action="/authorize"><input type="hidden" name="consent" value="{{.Consent}}"><button>Autorizar</button></form>{{end}}
{{define "newInvite"}}{{template "head"}}<h1>Convite criado</h1><p>Copie o link: <a href="{{.URL}}">{{.URL}}</a></p><p>Válido até {{.Expires}}</p><a href="/">Minhas empresas</a>{{end}}
{{define "accept"}}{{template "head"}}<h1>Convite Megamind</h1><p>{{.Email}}</p><form method="post"><button>Aceitar convite</button></form>{{end}}
`))

func render(w http.ResponseWriter, page string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pages.ExecuteTemplate(w, page, data); err != nil {
		panic(err)
	}
}
func localNext(v string) string {
	u, e := url.Parse(v)
	if e == nil && !u.IsAbs() && u.Host == "" && u.Fragment == "" && strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//") && !strings.ContainsAny(u.Path, "\\\r\n") && len(v) < 8192 {
		if u.Path == "/" || u.Path == "/authorize" || strings.HasPrefix(u.Path, "/invites/") || strings.HasPrefix(u.Path, "/companies/") {
			return u.RequestURI()
		}
	}
	return "/"
}
func (s *site) loginPage(w http.ResponseWriter, d loginData) {
	if d.Issuer == "" {
		d.Issuer = s.issuer
	}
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
func (s *site) webRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		s.loginPage(w, loginData{Next: localNext(r.URL.Query().Get("next"))})
	})
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		pending := []string{}
		rows(s.readDB, func(r *sql.Rows) { var slug string; scan(r, &slug); pending = append(pending, slug) }, `SELECT DISTINCT company FROM deliveries WHERE account=? AND kind='logout' ORDER BY company`, a.ID)
		render(w, "companies", struct {
			Email     string
			Companies []company
			Pending   []string
		}{a.Email, s.companies(a.ID), pending})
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
		render(w, "people", struct {
			Slug, Actor, Name, Health string
			People                    []member
			Owner, GitHubEnabled      bool
			GitHub                    *githubView
		}{slug, a.ID, name, last, p, owner, s.github != nil, viewGitHub(org, connected)})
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
			render(w, "accept", a)
		}
	})
	m.HandleFunc("POST /invites/{code}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.signedIn(w, r)
		if !ok {
			return
		}
		webForm(r)
		slug := s.acceptInvite(a, r.PathValue("code"))
		http.Redirect(w, r, "/companies/"+slug, 303)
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
