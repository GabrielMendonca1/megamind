package main

import (
	"context"

	"crypto/subtle"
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
	failed                                                            string // label of the last link that failed, for the page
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
		b.browserError(w, r, 400, "invalid_request", "authorize:bad_query")
		return
	}
	if q.Get("response_type") != "code" {
		b.browserError(w, r, 400, "invalid_request", "authorize:bad_response_type")
		return
	}
	if q.Get("code_challenge_method") != "S256" {
		b.browserError(w, r, 400, "invalid_request", "authorize:bad_pkce_method")
		return
	}
	if !validChallenge(q.Get("code_challenge")) {
		b.browserError(w, r, 400, "invalid_request", "authorize:bad_pkce_challenge")
		return
	}
	if len(q.Get("state")) > 4096 {
		b.browserError(w, r, 400, "invalid_request", "authorize:state_too_long")
		return
	}
	if !secretPattern.MatchString(q.Get("client_id")) {
		b.browserError(w, r, 400, "invalid_request", "authorize:bad_client_id")
		return
	}
	if !b.redirectAllowed(q.Get("redirect_uri")) {
		b.browserError(w, r, 400, "invalid_request", "authorize:redirect_not_allowed")
		return
	}
	if q.Has("resource") && q.Get("resource") != conn.resource() {
		b.browserError(w, r, 400, "invalid_target", "authorize:resource_mismatch")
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
		b.browserError(w, r, 400, "invalid_client", "authorize:client_not_found_or_expired")
		return
	}
	var uris []string
	if err := decodeJSONFromString(registeredURIs, &uris); err != nil || !slices.Contains(uris, q.Get("redirect_uri")) {
		b.browserError(w, r, 400, "invalid_request", "authorize:redirect_not_registered")
		return
	}
	if _, ok := b.readBrowser(r); !ok {
		b.browserError(w, r, 400, "invalid_request", "authorize:invalid_browser_cookie")
		return
	}
	if conn.personal && !b.personalAuthorizeAllowed(conn, b.clientIP(r), client) {
		w.Header().Set("Retry-After", "60")
		b.browserError(w, r, 429, "temporarily_unavailable", "authorize:personal_rate_limit")
		return
	}
	browser := randomSecret()
	now := time.Now()
	f := &flow{audience: conn.resource(), busy: conn.personal, id: randomSecret(), browser: browser, csrf: randomSecret(), client: client, clientName: name, redirect: q.Get("redirect_uri"), state: q.Get("state"), challenge: q.Get("code_challenge"), expires: now.Add(flowTTL), ip: b.clientIP(r), links: map[string]hubLink{}}
	if !b.addFlow(f) {
		b.browserError(w, r, 429, "temporarily_unavailable", "authorize:flow_limit")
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

type pageCompany struct {
	ID, Label, Initials, Identity string
	Linked, Account               bool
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
		b.browserError(w, r, 400, "invalid_request", "companies_get:"+reason)
		return
	}
	target, _ := url.Parse(f.redirect)
	data := companiesView{pageFrame: b.frame("Vincular empresas", "Vincular empresas"), ID: f.id, CSRF: f.csrf, Client: f.clientName, Redirect: target.Host, Action: b.publicPath + companiesRoute, Failed: failed, Ready: (len(f.links) > 0 || f.account != nil) && !f.busy, Until: f.expires.In(brt).Format("15:04")}
	if failed {
		data.FailedLabel = f.failed
	}
	for _, c := range b.companies {
		link, ok := f.links[c.ID]
		data.Companies = append(data.Companies, pageCompany{ID: c.ID, Label: c.Label, Initials: companyInitials(c.Label), Identity: link.Identity.Handle, Linked: ok})
	}
	if b.accountEnabled() && !b.connector(r.Context()).personal {
		email := ""
		if f.account != nil {
			email = f.account.Email
		}
		data.Email = email
		data.Companies = append(data.Companies, pageCompany{ID: accountLinkID, Label: accountLabel, Initials: "MM", Identity: email, Linked: f.account != nil, Account: true})
	}
	b.flowMu.Unlock()
	renderPage(w, http.StatusOK, "brokerCompanies", data.Nonce, data)
}

const accountLabel = "Conta Megamind (sessões pessoais)"

type companiesView struct {
	pageFrame
	ID, CSRF, Client, Redirect, Action, Until, Email, FailedLabel string
	Failed, Ready                                                 bool
	Companies                                                     []pageCompany
}

func (b *broker) companiesAction(w http.ResponseWriter, r *http.Request) {
	q, ok := readForm(r)
	if !ok {
		b.browserError(w, r, 400, "invalid_request", "companies_post:bad_form")
		return
	}
	reqOrigin := r.Header.Get("Origin")
	if reqOrigin != "" && reqOrigin != "null" && reqOrigin != b.publicOrigin {
		b.browserError(w, r, 400, "invalid_request", "companies_post:origin_mismatch")
		return
	}
	b.flowMu.Lock()
	f, reason := b.browserFlow(r, q.Get("flow"))
	if f == nil {
		b.flowMu.Unlock()
		b.browserError(w, r, 400, "invalid_request", "companies_post:"+reason)
		return
	}
	if subtle.ConstantTimeCompare([]byte(f.csrf), []byte(q.Get("csrf"))) != 1 {
		b.flowMu.Unlock()
		b.browserError(w, r, 400, "invalid_request", "companies_post:csrf_mismatch")
		return
	}
	if f.busy {
		b.flowMu.Unlock()
		b.browserError(w, r, 400, "invalid_request", "companies_post:flow_busy")
		return
	}
	switch q.Get("action") {
	case "cancel", "confirm":
		if q.Get("action") == "confirm" && len(f.links) == 0 && f.account == nil {
			b.flowMu.Unlock()
			b.browserError(w, r, 400, "invalid_request", "companies_post:confirm_without_links")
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
				b.browserError(w, r, 500, "server_error", "companies_post:save_flow")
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
			b.browserError(w, r, 400, "invalid_request", "companies_post:invalid_or_linked_company")
			return
		}
		delete(b.states, f.pending)
		f.pending = ""
		f.busy = true
		b.flowMu.Unlock()
		b.startHub(w, r, f, idx, false)
	default:
		b.flowMu.Unlock()
		b.browserError(w, r, 400, "invalid_request", "companies_post:unknown_action")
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
		b.browserError(w, r, 400, "invalid_request", "start_hub:"+reason)
		return
	}
	if err != nil {
		log.Printf("oauth hub start failed (%s): %v", hub.ID, err)
		if conn.personal {
			b.finishOAuthFlow(w, r, f, "temporarily_unavailable")
			return
		}
		b.flowMu.Lock()
		f.failed = hub.Label
		b.flowMu.Unlock()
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
		b.browserError(w, r, 400, "invalid_request", "hub_callback:bad_query_or_state")
		return
	}
	b.flowMu.Lock()
	state, exists := b.states[q.Get("state")]
	f, reason := b.browserFlow(r, state.flowID)
	if !exists || state.account {
		b.flowMu.Unlock()
		b.browserError(w, r, 400, "invalid_request", "hub_callback:state_not_found")
		return
	}
	if !time.Now().Before(state.expires) {
		b.flowMu.Unlock()
		b.browserError(w, r, 400, "invalid_request", "hub_callback:state_expired")
		return
	}
	if f == nil {
		b.flowMu.Unlock()
		b.browserError(w, r, 400, "invalid_request", "hub_callback:"+reason)
		return
	}
	if f.busy || f.pending != q.Get("state") {
		b.flowMu.Unlock()
		b.browserError(w, r, 400, "invalid_request", "hub_callback:flow_busy_or_state_mismatch")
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
	} else {
		f.failed = hub.Label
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
		b.browserError(w, r, 400, "invalid_request", "finish:missing_flow")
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
