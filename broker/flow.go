package main

import (
	"context"

	"crypto/subtle"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	flowTTL          = 15 * time.Minute
	stateTTL         = 5 * time.Minute
	companiesRoute   = "/oauth/companies"
	maxMegamindFlows = 900
	maxPersonalFlows = 124
)

type flow struct {
	id, browser, csrf, client, clientName, redirect, state, challenge string
	expires                                                           time.Time
	links                                                             map[string]hubLink
	pending, ip                                                       string
	busy                                                              bool
	audience                                                          string
	account                                                           *accountLink
}

type hubState struct {
	flowID, verifier, client string
	company                  int
	account                  bool   // the account link (site), not a hub
	nonce                    string // account link only
	as                       hubAS
	expires                  time.Time
}

func (b *broker) expireFlows(now time.Time) {
	for id, f := range b.flows {
		if !now.Before(f.expires) {
			delete(b.flows, id)
		}
	}
	for state, s := range b.states {
		if _, found := b.flows[s.flowID]; !found || !now.Before(s.expires) {
			delete(b.states, state)
			if found {
				b.flows[s.flowID].pending = ""
			}
		}
	}
}

func (b *broker) authorize(w http.ResponseWriter, r *http.Request) {
	conn := b.connector(r.Context())
	q, ok := query(r.URL.RawQuery)
	if !ok {
		oauthErrorReason(w, 400, "invalid_request", "authorize:bad_query")
		return
	}
	if q.Get("response_type") != "code" {
		oauthErrorReason(w, 400, "invalid_request", "authorize:bad_response_type")
		return
	}
	if q.Get("code_challenge_method") != "S256" {
		oauthErrorReason(w, 400, "invalid_request", "authorize:bad_pkce_method")
		return
	}
	if !validChallenge(q.Get("code_challenge")) {
		oauthErrorReason(w, 400, "invalid_request", "authorize:bad_pkce_challenge")
		return
	}
	if len(q.Get("state")) > 4096 {
		oauthErrorReason(w, 400, "invalid_request", "authorize:state_too_long")
		return
	}
	if !secretPattern.MatchString(q.Get("client_id")) {
		oauthErrorReason(w, 400, "invalid_request", "authorize:bad_client_id")
		return
	}
	if !b.redirectAllowed(q.Get("redirect_uri")) {
		oauthErrorReason(w, 400, "invalid_request", "authorize:redirect_not_allowed")
		return
	}
	if q.Has("resource") && q.Get("resource") != conn.resource() {
		oauthErrorReason(w, 400, "invalid_target", "authorize:resource_mismatch")
		return
	}
	b.flowMu.Lock()
	locked := true
	defer func() {
		if locked {
			b.flowMu.Unlock()
		}
	}()
	var name, registeredURIs string
	client := q.Get("client_id")
	if err := b.db.QueryRowContext(r.Context(), `SELECT c.name,c.redirects FROM clients c LEFT JOIN client_pending p ON p.client=c.id WHERE c.id=? AND c.audience=? AND (p.created>? OR EXISTS(SELECT 1 FROM grants g WHERE g.client=c.id AND g.expires>?))`, client, conn.resource(), time.Now().Add(-time.Hour).Unix(), time.Now().Unix()).Scan(&name, &registeredURIs); err != nil {
		oauthErrorReason(w, 400, "invalid_client", "authorize:client_not_found_or_expired")
		return
	}
	var uris []string
	if err := decodeJSONFromString(registeredURIs, &uris); err != nil || !slices.Contains(uris, q.Get("redirect_uri")) {
		oauthErrorReason(w, 400, "invalid_request", "authorize:redirect_not_registered")
		return
	}
	if _, ok := b.readBrowser(r); !ok {
		oauthErrorReason(w, 400, "invalid_request", "authorize:invalid_browser_cookie")
		return
	}
	if conn.personal && !b.personalAuthorizeAllowed(conn, b.clientIP(r), client) {
		w.Header().Set("Retry-After", "60")
		oauthErrorReason(w, 429, "temporarily_unavailable", "authorize:personal_rate_limit")
		return
	}
	browser := randomSecret()
	now := time.Now()
	f := &flow{audience: conn.resource(), busy: conn.personal, id: randomSecret(), browser: browser, csrf: randomSecret(), client: client, clientName: name, redirect: q.Get("redirect_uri"), state: q.Get("state"), challenge: q.Get("code_challenge"), expires: now.Add(flowTTL), ip: b.clientIP(r), links: map[string]hubLink{}}
	if !b.addFlow(f) {
		oauthErrorReason(w, 429, "temporarily_unavailable", "authorize:flow_limit")
		return
	}
	b.setBrowser(w, r, browser)
	if conn.personal {
		locked = false
		b.flowMu.Unlock()
		b.startHub(w, r, f, b.personalHub, true)
		return
	}
	b.backToCompanies(w, r, f.id, false)
}

const browserCookie = "__Host-megamind-broker"

func (b *broker) addFlow(f *flow) bool {
	// Caller holds flowMu so registration cannot evict between lookup and insert.
	b.expireFlows(time.Now())
	limit := maxMegamindFlows
	if b.personal.url != "" && f.audience == b.personal.resource() {
		limit = maxPersonalFlows
	}
	byAudience, byClient, byIP := 0, 0, 0
	for _, other := range b.flows {
		if other.audience != f.audience {
			continue
		}
		byAudience++
		if f.client != "" && other.client == f.client {
			byClient++
		}
		if other.ip == f.ip {
			byIP++
		}
	}
	if byAudience >= limit || byClient >= 20 || byIP >= 30 {
		return false
	}

	b.flows[f.id] = f
	return true
}
func (b *broker) setBrowser(w http.ResponseWriter, r *http.Request, value string) {
	http.SetCookie(w, &http.Cookie{Name: b.connector(r.Context()).cookieName(), Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(flowTTL.Seconds())})
}
func (b *broker) readBrowser(r *http.Request) (string, bool) {
	value := ""
	browserCookie := b.connector(r.Context()).cookieName()
	for _, line := range r.Header.Values("Cookie") {
		for _, part := range strings.Split(line, ";") {
			key, raw, _ := strings.Cut(strings.TrimSpace(part), "=")
			if strings.TrimSpace(key) != browserCookie {
				continue
			}
			if key != browserCookie || value != "" || !secretPattern.MatchString(raw) {
				return "", false
			}
			value = raw
		}
	}
	return value, true
}

// The caller holds flowMu. A callback state alone never authenticates a browser.
func (b *broker) browserFlow(r *http.Request, id string) (*flow, string) {
	f := b.flows[id]
	cookie, ok := b.readBrowser(r)
	if !ok {
		return nil, "invalid_cookie"
	}
	if f == nil || f.audience != b.connector(r.Context()).resource() {
		return nil, "missing_flow"
	}
	if !time.Now().Before(f.expires) {
		return nil, "expired_flow"
	}
	if cookie == "" {
		return nil, "missing_cookie"
	}
	if subtle.ConstantTimeCompare([]byte(f.browser), []byte(cookie)) != 1 {
		return nil, "cookie_mismatch"
	}
	return f, ""
}

var page = template.Must(template.New("companies").Parse(`<!doctype html>
<html lang="pt-BR">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Vincular empresas — Megamind</title>
<style nonce="{{.Nonce}}">
:root {
  color-scheme: dark light;
  --bg: #09090b;
  --bg-glow: radial-gradient(600px circle at 50% -10%, rgba(99, 102, 241, 0.16), transparent 70%);
  --card: #111114;
  --card-border: rgba(255, 255, 255, 0.09);
  --row-bg: rgba(255, 255, 255, 0.03);
  --row-border: rgba(255, 255, 255, 0.07);
  --row-linked-bg: rgba(16, 185, 129, 0.07);
  --row-linked-border: rgba(16, 185, 129, 0.25);
  --text: #f4f4f5;
  --muted: #a1a1aa;
  --subtle: #71717a;
  --accent: #6366f1;
  --accent-hover: #4f46e5;
  --primary-bg: #f4f4f5;
  --primary-fg: #09090b;
  --primary-hover: #e4e4e7;
  --btn-secondary-bg: rgba(255, 255, 255, 0.07);
  --btn-secondary-hover: rgba(255, 255, 255, 0.12);
  --btn-secondary-fg: #f4f4f5;
  --pill-bg: rgba(255, 255, 255, 0.06);
  --green: #34d399;
  --green-bg: rgba(16, 185, 129, 0.14);
  --danger-bg: rgba(239, 68, 68, 0.12);
  --danger-border: rgba(239, 68, 68, 0.3);
  --danger-fg: #fca5a5;
  --shadow: 0 24px 60px rgba(0, 0, 0, 0.55);
}
@media (prefers-color-scheme: light) {
  :root {
    --bg: #f4f5f7;
    --bg-glow: radial-gradient(600px circle at 50% -10%, rgba(99, 102, 241, 0.12), transparent 70%);
    --card: #ffffff;
    --card-border: rgba(15, 23, 42, 0.09);
    --row-bg: #f8fafc;
    --row-border: rgba(15, 23, 42, 0.08);
    --row-linked-bg: rgba(16, 185, 129, 0.06);
    --row-linked-border: rgba(16, 185, 129, 0.3);
    --text: #0f172a;
    --muted: #475569;
    --subtle: #64748b;
    --primary-bg: #0f172a;
    --primary-fg: #ffffff;
    --primary-hover: #1e293b;
    --btn-secondary-bg: #eef2f6;
    --btn-secondary-hover: #e2e8f0;
    --btn-secondary-fg: #0f172a;
    --pill-bg: rgba(15, 23, 42, 0.06);
    --green: #059669;
    --green-bg: rgba(16, 185, 129, 0.14);
    --danger-bg: #fef2f2;
    --danger-border: #fecaca;
    --danger-fg: #b91c1c;
    --shadow: 0 20px 45px rgba(15, 23, 42, 0.08);
  }
}
* { box-sizing: border-box; }
html, body {
  margin: 0;
  min-height: 100%;
  background: var(--bg);
  background-image: var(--bg-glow);
  color: var(--text);
  font-family: -apple-system, BlinkMacSystemFont, "SF Pro Text", "Inter", "Segoe UI", Roboto, sans-serif;
  -webkit-font-smoothing: antialiased;
}
body {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px 16px;
}
.card {
  width: 100%;
  max-width: 460px;
  background: var(--card);
  border: 1px solid var(--card-border);
  border-radius: 20px;
  box-shadow: var(--shadow);
  padding: 28px;
}
.brand {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 20px;
}
.brand-left {
  display: flex;
  align-items: center;
  gap: 10px;
  font-weight: 600;
  font-size: 15px;
  letter-spacing: -0.01em;
}
.logo {
  width: 30px;
  height: 30px;
  border-radius: 9px;
  background: linear-gradient(135deg, #6366f1, #8b5cf6);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  color: #fff;
  box-shadow: 0 4px 14px rgba(99, 102, 241, 0.35);
}
.badge {
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.04em;
  text-transform: uppercase;
  color: var(--muted);
  background: var(--pill-bg);
  padding: 4px 9px;
  border-radius: 999px;
}
h1 {
  margin: 0 0 8px;
  font-size: 22px;
  font-weight: 650;
  letter-spacing: -0.025em;
  line-height: 1.25;
}
.subtitle {
  margin: 0 0 22px;
  font-size: 14px;
  line-height: 1.55;
  color: var(--muted);
}
.client-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 2px 8px;
  border-radius: 6px;
  background: var(--pill-bg);
  color: var(--text);
  font-weight: 600;
  font-size: 13px;
}
.client-host {
  color: var(--subtle);
  font-weight: 400;
}
.alert {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 12px 14px;
  margin-bottom: 18px;
  border-radius: 12px;
  background: var(--danger-bg);
  border: 1px solid var(--danger-border);
  color: var(--danger-fg);
  font-size: 13px;
  line-height: 1.45;
}
.companies {
  list-style: none;
  margin: 0 0 18px;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.company-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 14px 16px;
  border-radius: 14px;
  background: var(--row-bg);
  border: 1px solid var(--row-border);
  transition: border-color 0.15s ease, background 0.15s ease;
}
.company-row.linked {
  background: var(--row-linked-bg);
  border-color: var(--row-linked-border);
}
.company-info {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
}
.avatar {
  width: 38px;
  height: 38px;
  border-radius: 11px;
  background: var(--pill-bg);
  border: 1px solid var(--row-border);
  display: flex;
  align-items: center;
  justify-content: center;
  font-weight: 700;
  font-size: 13px;
  letter-spacing: 0.02em;
  color: var(--text);
  flex-shrink: 0;
}
.company-row.linked .avatar {
  background: var(--green-bg);
  border-color: var(--row-linked-border);
  color: var(--green);
}
.company-meta {
  min-width: 0;
}
.company-name {
  font-size: 15px;
  font-weight: 600;
  letter-spacing: -0.01em;
}
.company-status {
  margin-top: 2px;
  font-size: 12.5px;
  color: var(--subtle);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.company-row.linked .company-status {
  color: var(--green);
  font-weight: 500;
}
.linked-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 6px 11px;
  border-radius: 999px;
  background: var(--green-bg);
  color: var(--green);
  font-size: 12.5px;
  font-weight: 600;
  flex-shrink: 0;
}
button {
  font-family: inherit;
  cursor: pointer;
  border: none;
  transition: transform 0.08s ease, background 0.15s ease, opacity 0.15s ease;
}
button:active:not(:disabled) {
  transform: scale(0.98);
}
.btn-link {
  padding: 8px 14px;
  border-radius: 10px;
  background: var(--btn-secondary-bg);
  color: var(--btn-secondary-fg);
  font-size: 13px;
  font-weight: 600;
  flex-shrink: 0;
}
.btn-link:hover {
  background: var(--btn-secondary-hover);
}
.hint {
  margin: 0 0 18px;
  font-size: 12.5px;
  color: var(--subtle);
  text-align: center;
}
.actions {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.btn-primary {
  width: 100%;
  padding: 12px 16px;
  border-radius: 12px;
  background: var(--primary-bg);
  color: var(--primary-fg);
  font-size: 14.5px;
  font-weight: 600;
}
.btn-primary:hover:not(:disabled) {
  background: var(--primary-hover);
}
.btn-primary:disabled {
  opacity: 0.35;
  cursor: not-allowed;
}
.btn-cancel {
  width: 100%;
  padding: 10px 16px;
  border-radius: 12px;
  background: transparent;
  color: var(--muted);
  font-size: 13.5px;
  font-weight: 500;
}
.btn-cancel:hover {
  background: var(--row-bg);
  color: var(--text);
}
</style>
</head>
<body>
<main class="card">
  <div class="brand">
    <div class="brand-left">
      <span class="logo" aria-hidden="true">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 2L2 7l10 5 10-5-10-5z"/><path d="M2 17l10 5 10-5"/><path d="M2 12l10 5 10-5"/></svg>
      </span>
      <span>Megamind</span>
    </div>
    <span class="badge">Conector MCP</span>
  </div>

  <h1>Vincular empresas</h1>
  <p class="subtitle">Escolha as empresas que o conector <span class="client-pill">{{.Client}} <span class="client-host">{{.Redirect}}</span></span> poderá acessar usando a sua conta.</p>

  {{if .Failed}}
  <div class="alert" role="alert">
    <span>Não foi possível vincular a empresa selecionada. Tente novamente.</span>
  </div>
  {{end}}

  <form method="post" action="{{.Action}}">
    <input type="hidden" name="flow" value="{{.ID}}">
    <input type="hidden" name="csrf" value="{{.CSRF}}">

    <ul class="companies">
      {{range .Companies}}
      <li class="company-row{{if .Linked}} linked{{end}}">
        <div class="company-info">
          <div class="avatar" aria-hidden="true">{{.Initials}}</div>
          <div class="company-meta">
            <div class="company-name">{{.Label}}</div>
            <div class="company-status">{{if .Linked}}{{if .Identity}}Conectada como {{.Identity}}{{else}}Conectada{{end}}{{else}}Clique para autorizar{{end}}</div>
          </div>
        </div>
        {{if .Linked}}
        <span class="linked-pill">✓ Vinculada</span>
        {{else}}
        <button class="btn-link" type="submit" name="company" value="{{.ID}}">Vincular</button>
        {{end}}
      </li>
      {{end}}
    </ul>

    <p class="hint">{{if .Ready}}Tudo pronto — confirme para concluir a conexão.{{else}}Vincule ao menos uma empresa para continuar.{{end}}</p>

    <div class="actions">
      <button class="btn-primary" type="submit" name="action" value="confirm" {{if not .Ready}}disabled{{end}}>Confirmar vínculo</button>
      <button class="btn-cancel" type="submit" name="action" value="cancel">Cancelar</button>
    </div>
  </form>
</main>
</body>
</html>`))

type pageCompany struct {
	ID, Label, Initials, Identity string
	Linked                        bool
}

func companyInitials(label string) string {
	r := []rune(strings.TrimSpace(label))
	if len(r) == 0 {
		return "MM"
	}
	if len(r) == 1 {
		return strings.ToUpper(string(r))
	}
	return strings.ToUpper(string(r[:2]))
}

func (b *broker) companiesPage(w http.ResponseWriter, r *http.Request) {
	b.renderCompanies(w, r, r.URL.Query().Get("flow"), r.URL.Query().Get("failed") == "1")
}

func (b *broker) renderCompanies(w http.ResponseWriter, r *http.Request, id string, failed bool) {
	b.flowMu.Lock()
	f, reason := b.browserFlow(r, id)
	if f == nil {
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "companies_get:"+reason)
		return
	}
	target, _ := url.Parse(f.redirect)
	nonce := randomSecret()
	data := struct {
		ID, CSRF, Client, Redirect, Action, Nonce string
		Failed, Ready                             bool
		Companies                                 []pageCompany
	}{ID: f.id, CSRF: f.csrf, Client: f.clientName, Redirect: target.Host, Action: b.publicPath + companiesRoute, Nonce: nonce, Failed: failed, Ready: (len(f.links) > 0 || f.account != nil) && !f.busy}
	for _, c := range b.companies {
		link, ok := f.links[c.ID]
		data.Companies = append(data.Companies, pageCompany{c.ID, c.Label, companyInitials(c.Label), link.Identity.Handle, ok})
	}
	if b.accountEnabled() && !b.connector(r.Context()).personal {
		email := ""
		if f.account != nil {
			email = f.account.Email
		}
		data.Companies = append(data.Companies, pageCompany{accountLinkID, "Conta Megamind (sessões pessoais)", "MM", email, f.account != nil})
	}
	b.flowMu.Unlock()
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'nonce-"+nonce+"'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = page.Execute(w, data)
}

func (b *broker) companiesAction(w http.ResponseWriter, r *http.Request) {
	q, ok := readForm(r)
	if !ok {
		oauthErrorReason(w, 400, "invalid_request", "companies_post:bad_form")
		return
	}
	reqOrigin := r.Header.Get("Origin")
	if reqOrigin != "" && reqOrigin != "null" && reqOrigin != b.publicOrigin {
		oauthErrorReason(w, 400, "invalid_request", "companies_post:origin_mismatch")
		return
	}
	b.flowMu.Lock()
	f, reason := b.browserFlow(r, q.Get("flow"))
	if f == nil {
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "companies_post:"+reason)
		return
	}
	if subtle.ConstantTimeCompare([]byte(f.csrf), []byte(q.Get("csrf"))) != 1 {
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "companies_post:csrf_mismatch")
		return
	}
	if f.busy {
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "companies_post:flow_busy")
		return
	}
	switch q.Get("action") {
	case "cancel", "confirm":
		if q.Get("action") == "confirm" && len(f.links) == 0 && f.account == nil {
			b.flowMu.Unlock()
			oauthErrorReason(w, 400, "invalid_request", "companies_post:confirm_without_links")
			return
		}
		f.busy = true
		delete(b.states, f.pending)
		defer func() { delete(b.flows, f.id); b.flowMu.Unlock() }()
		out := url.Values{}
		if f.state != "" {
			out.Set("state", f.state)
		}
		if q.Get("action") == "cancel" {
			out.Set("error", "access_denied")
		} else {
			code, err := b.saveFlow(r, f)
			if err != nil {
				oauthErrorReason(w, 500, "server_error", "companies_post:save_flow")
				return
			}
			out.Set("code", code)
		}
		redirect(w, r, f.redirect, out)
	case "":
		if q.Get("company") == accountLinkID && b.accountEnabled() && !b.connector(r.Context()).personal && f.account == nil {
			delete(b.states, f.pending)
			f.pending = ""
			f.busy = true
			b.flowMu.Unlock()
			b.startAccount(w, r, f)
			return
		}
		idx := slices.IndexFunc(b.companies, func(c company) bool { return c.ID == q.Get("company") })
		_, linked := f.links[q.Get("company")]
		if idx < 0 || linked {
			b.flowMu.Unlock()
			oauthErrorReason(w, 400, "invalid_request", "companies_post:invalid_or_linked_company")
			return
		}
		delete(b.states, f.pending)
		f.pending = ""
		f.busy = true
		b.flowMu.Unlock()
		b.startHub(w, r, f, idx, false)
	default:
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "companies_post:unknown_action")
	}
}

func (b *broker) saveFlow(r *http.Request, f *flow) (string, error) {
	ctx := r.Context()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	grant, code := randomSecret(), randomSecret()
	row, err := tx.ExecContext(ctx, `INSERT INTO grants(id,client,expires) SELECT ?,id,? FROM clients WHERE id=? AND audience=?`, grant, time.Now().Add(codeTTL).Unix(), f.client, b.connector(ctx).resource())
	if err != nil {
		return "", err
	}
	if n, err := row.RowsAffected(); err != nil || n != 1 {
		return "", invalidGrant
	}
	for _, c := range b.companies {
		link, ok := f.links[c.ID]
		if !ok {
			continue
		}
		sealed, err := b.seal(grant, c, link)
		if err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO links(grant_id,company,sealed) VALUES (?,?,?)`, grant, c.ID, sealed); err != nil {
			return "", err
		}
	}
	if f.account != nil {
		sealed, err := b.sealAccount(grant, *f.account)
		if err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO account_links(grant_id,sealed) VALUES (?,?)`, grant, sealed); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO codes(hash,grant_id,redirect,challenge) VALUES (?,?,?,?)`, digest(code), grant, f.redirect, f.challenge); err != nil {
		return "", err
	}
	return code, tx.Commit()
}

func (b *broker) startHub(w http.ResponseWriter, r *http.Request, f *flow, idx int, initial bool) {
	conn := b.connector(r.Context())
	hub := b.companies[idx]
	ctx, release, err := b.reserveOAuth(r.Context())
	var meta hubAS
	var client string
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		meta, err = b.discoverHub(ctx, hub)
		if err == nil {
			client, err = b.hubClient(ctx, idx, meta, conn.url+callback)
		}
		cancel()
		release()
	}
	b.flowMu.Lock()
	reason := "missing_flow"
	active := false
	if initial {
		active = b.flows[f.id] == f && time.Now().Before(f.expires)
	} else {
		activeFlow, why := b.browserFlow(r, f.id)
		active, reason = activeFlow != nil, why
	}
	f.busy = false
	state, verifier := randomSecret(), randomSecret()
	if active && err == nil {
		f.pending = state
		b.states[state] = hubState{flowID: f.id, verifier: verifier, client: client, company: idx, as: meta, expires: time.Now().Add(stateTTL)}
	}
	b.flowMu.Unlock()
	if !active {
		oauthErrorReason(w, 400, "invalid_request", "start_hub:"+reason)
		return
	}
	if err != nil {
		log.Printf("oauth hub start failed (%s): %v", hub.ID, err)
		if conn.personal {
			b.finishOAuthFlow(w, r, f, "temporarily_unavailable")
			return
		}
		b.backToCompanies(w, r, f.id, true)
		return
	}
	// The Megamind connector asks the hub for owner: approving the link on the
	// hub with the owner's own login is the consent for the Duet to act as the
	// owner there, until the owner disconnects. Nothing to renew.
	hubScope := scope + " owner"
	if conn.personal {
		hubScope = scope
	}
	redirect(w, r, meta.Authorize, url.Values{
		"client_id": {client}, "response_type": {"code"}, "redirect_uri": {conn.url + callback}, "resource": {hub.MCP},
		"scope": {hubScope}, "state": {state}, "code_challenge_method": {"S256"}, "code_challenge": {challenge(verifier)},
	})
}

func (b *broker) hubCallback(w http.ResponseWriter, r *http.Request) {
	conn := b.connector(r.Context())
	q, ok := query(r.URL.RawQuery)
	if !ok || !secretPattern.MatchString(q.Get("state")) {
		oauthErrorReason(w, 400, "invalid_request", "hub_callback:bad_query_or_state")
		return
	}
	b.flowMu.Lock()
	state, exists := b.states[q.Get("state")]
	f, reason := b.browserFlow(r, state.flowID)
	if !exists || state.account {
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "hub_callback:state_not_found")
		return
	}
	if !time.Now().Before(state.expires) {
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "hub_callback:state_expired")
		return
	}
	if f == nil {
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "hub_callback:"+reason)
		return
	}
	if f.busy || f.pending != q.Get("state") {
		b.flowMu.Unlock()
		oauthErrorReason(w, 400, "invalid_request", "hub_callback:flow_busy_or_state_mismatch")
		return
	}
	delete(b.states, q.Get("state")) // consume before exchanging the code
	f.pending = ""
	f.busy = true
	b.flowMu.Unlock()
	hub := b.companies[state.company]
	link, failure := b.completeHubLogin(r.Context(), conn, hub, state, q)
	if conn.personal {
		if failure == "" {
			if b.personalOwner(hub.ID, link.Identity.UserID) {
				f.links[hub.ID] = link
			} else {
				failure = "access_denied"
			}
		}
		b.finishOAuthFlow(w, r, f, failure)
		return
	}
	b.flowMu.Lock()
	f.busy = false
	if link.Access != "" {
		f.links[hub.ID] = link
	}
	b.flowMu.Unlock()
	b.backToCompanies(w, r, f.id, link.Access == "")
}

func (b *broker) completeHubLogin(ctx context.Context, conn connector, hub company, state hubState, q url.Values) (hubLink, string) {
	if q.Has("iss") && q.Get("iss") != state.as.Issuer {
		return hubLink{}, "server_error"
	}
	if q.Get("error") == "access_denied" && !q.Has("code") {
		return hubLink{}, "access_denied"
	}
	code := q.Get("code")
	if q.Has("error") || code == "" || len(code) > 1024 {
		return hubLink{}, "server_error"
	}
	ctx, release, err := b.reserveOAuth(ctx)
	if err != nil {
		return hubLink{}, "temporarily_unavailable"
	}
	defer release()
	link, err := b.exchange(ctx, hub, state.as.Token, state.client, url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {conn.url + callback}, "code": {code}, "code_verifier": {state.verifier}})
	if err != nil {
		log.Printf("oauth hub exchange failed (%s)", hub.ID)
		return hubLink{}, "temporarily_unavailable"
	}
	link.Identity, err = b.identifyHub(ctx, hub, link.Access)
	if err != nil {
		return hubLink{}, "temporarily_unavailable"
	}
	if conn.personal && !hubUserID.MatchString(link.Identity.UserID) {
		return hubLink{}, "server_error"
	}
	return link, ""
}

func (b *broker) backToCompanies(w http.ResponseWriter, r *http.Request, id string, failed bool) {
	q := url.Values{"flow": {id}}
	if failed {
		q.Set("failed", "1")
	}
	redirect(w, r, b.publicURL+companiesRoute, q)
}

func (b *broker) personalOwner(companyID, user string) bool {
	if !hubUserID.MatchString(user) {
		return false
	}
	owner := companyID + ":" + user
	return b.remote.mac != nil && slices.Contains(b.remote.mac.Owners, owner) || b.remote.whatsapp != nil && slices.Contains(b.remote.whatsapp.Owners, owner)
}

func (b *broker) finishOAuthFlow(w http.ResponseWriter, r *http.Request, f *flow, reason string) {
	b.flowMu.Lock()
	defer b.flowMu.Unlock()
	if b.flows[f.id] != f || !time.Now().Before(f.expires) {
		oauthError(w, 400, "invalid_request")
		return
	}
	delete(b.flows, f.id)
	out := url.Values{}
	if f.state != "" {
		out.Set("state", f.state)
	}
	if reason == "" {
		code, err := b.saveFlow(r, f)
		if err != nil {
			reason = "server_error"
		} else {
			out.Set("code", code)
		}
	}
	if reason != "" {
		out.Set("error", reason)
	}
	redirect(w, r, f.redirect, out)
}
