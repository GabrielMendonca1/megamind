package account

import (
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/henrygd/beszel/internal/megamind"
)

// How an agent connects: it registers itself (RFC 7591), the person approves it
// on /authorize, and it exchanges the code at /token.
//
// Anybody can register, with any name and any https address or program on a
// computer, so the operator does not have to know every agent. What protects
// the person:
//
//   - the page says the name is only what the program claims, and shows the
//     domain that will receive the access; nothing exists before the click;
//   - the code goes only to an address that client registered, exactly equal,
//     and works once, with the PKCE proof, for the same client, address and
//     connector;
//   - this server never sends a browser anywhere without that click, so a
//     registration is no open redirect;
//   - the answer says which server it came from (RFC 9207), so an agent that
//     talks to several cannot be led to mix them up.

const (
	agentScope    = "megamind"
	agentAccess   = 3600       // seconds of an access token
	agentIdle     = browserAge // seconds a connection lives without use
	consentAge    = 15 * 60
	clientAge     = 3600 // seconds a registration waits for its first use
	registerRate  = 20   // a minute, per address
	consentClient = 20   // open consent pages of one client
	consentPerson = 30   // and of one browser session
	personalRate  = 10   // consent pages of the Mac and WhatsApp a minute, per address and per client
)

// Registrations waiting for a first use, and open consent pages, of each connector.
func (c connector) limits() (clients, consents int) {
	if c.personal() {
		return 20, 124
	}
	return 200, 900
}

const forgetClients = `DELETE FROM agent_clients WHERE created_at<=? AND ` + unusedClient
const unusedClient = `NOT EXISTS (SELECT 1 FROM families WHERE client=agent_clients.id) AND NOT EXISTS (SELECT 1 FROM authorize_consents WHERE client=agent_clients.id)`

// minuteRate counts events per key in the current minute. allow counts one for
// every key, or none when one of them is at its limit. ClientIP trusts only the
// private frontend or the TCP peer.
type minuteRate struct {
	mu     sync.Mutex
	minute int64
	counts map[string]int
}

func (r *minuteRate) allow(minute int64, limits map[string]int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.minute != minute || r.counts == nil {
		r.minute, r.counts = minute, map[string]int{}
	}
	for k, limit := range limits {
		if r.counts[k] >= limit || len(r.counts) >= 10000 && r.counts[k] == 0 {
			return false
		}
	}
	for k := range limits {
		r.counts[k]++
	}
	return true
}

func tooMany(w http.ResponseWriter, message string) {
	w.Header().Set("Retry-After", "60")
	fail(429, "temporarily_unavailable", message)
}

func mediaType(r *http.Request) string {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return media
}

// agentName is what the page and the lists show: one short line, without the
// invisible characters that could make it read as something else, nor quotes
// that would end the ones it is shown in.
func agentName(raw string) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case strings.ContainsRune("\"“”„«»", r): // the page puts the name in quotes
			return '\''
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, raw)
	runes := []rune(strings.Join(strings.Fields(name), " "))
	if len(runes) == 0 {
		return "Agente sem nome"
	}
	return string(runes[:min(len(runes), 60)])
}

func (s *Server) registerAgent(c connector) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.agentRate.allow(s.unix()/60, map[string]int{"register " + c.name + " " + megamind.ClientIP(r): registerRate}) {
			tooMany(w, "Too many registrations")
		}
		var in struct {
			Name      string   `json:"client_name"`
			Redirects []string `json:"redirect_uris"`
			Auth      *string  `json:"token_endpoint_auth_method"`
			Grants    []string `json:"grant_types"`
			Responses []string `json:"response_types"`
		}
		d := json.NewDecoder(r.Body) // the metadata is extensible: unknown fields are ignored
		if mediaType(r) != "application/json" || d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF ||
			in.Auth != nil && *in.Auth != "none" || in.Responses != nil && !slices.Equal(in.Responses, []string{"code"}) || len(in.Redirects) > 8 {
			fail(400, "invalid_client_metadata", "Expected a public client (token_endpoint_auth_method none) with response type code")
		}
		if in.Grants == nil {
			in.Grants = []string{"authorization_code"}
		}
		refresh := slices.Contains(in.Grants, "refresh_token")
		if !slices.Contains(in.Grants, "authorization_code") || len(in.Grants) > 2 || len(in.Grants) == 2 && !refresh {
			fail(400, "invalid_client_metadata", "Supported grants: authorization_code, refresh_token")
		}
		if len(in.Redirects) == 0 || slices.ContainsFunc(in.Redirects, func(v string) bool { return !s.redirectAllowed(v) }) {
			fail(400, "invalid_redirect_uri", "Use an https address, or http on localhost with a port. This server's operator may allow only some addresses")
		}
		id, name, now := secret(32), agentName(in.Name), s.unix()
		limit, _ := c.limits()
		s.write(func(tx *sql.Tx) {
			exec(tx, `DELETE FROM authorize_consents WHERE expires_at<=?`, now)
			exec(tx, forgetClients, now-clientAge)
			if n := count(tx, `SELECT count(*) FROM agent_clients WHERE connector=? AND NOT EXISTS (SELECT 1 FROM families WHERE client=agent_clients.id)`, c.name) - limit + 1; n > 0 &&
				exec(tx, `DELETE FROM agent_clients WHERE id IN (SELECT id FROM agent_clients WHERE connector=? AND `+unusedClient+` ORDER BY created_at,rowid LIMIT ?)`, c.name, n) != int64(n) {
				tooMany(w, "Too many registrations are waiting for approval")
			}
			exec(tx, `INSERT INTO agent_clients VALUES(?,?,?,?,?,?)`, id, c.name, name, jsonText(in.Redirects), refresh, now)
		})
		respond(w, 201, map[string]any{"client_id": id, "client_id_issued_at": now, "client_name": name, "redirect_uris": in.Redirects,
			"token_endpoint_auth_method": "none", "grant_types": in.Grants, "response_types": []string{"code"}})
	}
}

type agentClient struct {
	ID, Name string
	refresh  bool
}

// agentClientFor finds a registered client and checks that redirect is one of
// its own, exactly, and still allowed here.
func (s *Server) agentClientFor(q queryer, c connector, id, redirect string) agentClient {
	k := agentClient{ID: id}
	var list string
	if !tokenChars.MatchString(id) || !scan(q.QueryRow(`SELECT name,redirects,refresh FROM agent_clients WHERE id=? AND connector=? AND (created_at>? OR NOT (`+unusedClient+`))`, id, c.name, s.unix()-clientAge), &k.Name, &list, &k.refresh) {
		fail(400, "invalid_client", "This client is not registered here, or its registration expired")
	}
	var redirects []string
	if json.Unmarshal([]byte(list), &redirects) != nil || !slices.Contains(redirects, redirect) || !s.redirectAllowed(redirect) {
		fail(400, "invalid_request", "The client did not register this redirect_uri")
	}
	return k
}

func pkceOK(challenge string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(challenge)
	return err == nil && len(raw) == 32
}

// Consent is the page a person decides on.
type agentConsent struct {
	Email, Name, Domain, Redirect, Consent, Action, Until string
	Companies                                             []agentCompany
	// Machines are the VMs this person may operate: its own box, not marked.
	Machines []string
	// Remote is what the connector of the Mac and WhatsApp gives.
	Remote []string
}

func (s *Server) agentAuthorize(w http.ResponseWriter, r *http.Request, c connector, q url.Values) {
	client, redirect, state, challenge := q.Get("client_id"), q.Get("redirect_uri"), q.Get("state"), q.Get("code_challenge")
	// Every refusal is a page here, never a redirect: nothing the person did
	// not click sends the browser away.
	k := s.agentClientFor(s.readDB, c, client, redirect)
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !pkceOK(challenge) || len(state) > 4096 {
		fail(400, "invalid_request", "Authorization requires response type code and PKCE S256")
	}
	if q.Has("resource") && q.Get("resource") != c.mcp {
		fail(400, "invalid_target", "This server gives access to "+c.mcp)
	}
	a := s.browser(r)
	if a.ID == "" {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), 303)
		return
	}
	page := agentConsent{Email: a.Email, Name: k.Name, Domain: domainOf(redirect), Redirect: redirect, Consent: secret(32), Action: c.path + "/authorize",
		Until: s.now().Add(consentAge * time.Second).In(brt).Format("15:04")}
	if c.personal() {
		if s.Machines.MacOwner(a.Email) {
			page.Remote = append(page.Remote, "Mac: executar comandos, ler arquivos e abrir apps")
		}
		if s.Machines.WhatsAppOwner(a.Email) {
			page.Remote = append(page.Remote, "WhatsApp: ler conversas e enviar mensagens")
		}
		if len(page.Remote) == 0 {
			fail(403, "access_denied", "This account owns no Mac or WhatsApp set up on this server")
		}
		if !s.agentRate.allow(s.unix()/60, map[string]int{"consent " + megamind.ClientIP(r): personalRate, "consent " + client: personalRate}) {
			tooMany(w, "Too many requests")
		}
	} else {
		for _, m := range s.companies(a.ID) {
			page.Companies = append(page.Companies, agentCompany{m.Slug, m.Name})
		}
		for _, v := range s.operates(a) {
			page.Machines = append(page.Machines, v.Ref())
		}
	}
	session, now := hash(cookieValue(r, sessionCookie)), s.unix()
	_, consents := c.limits()
	s.write(func(tx *sql.Tx) {
		s.stillSignedIn(tx, session, a.ID)
		s.agentClientFor(tx, c, client, redirect)
		exec(tx, `DELETE FROM authorize_consents WHERE expires_at<=?`, now)
		if count(tx, `SELECT count(*) FROM authorize_consents WHERE client=?`, client) >= consentClient || count(tx, `SELECT count(*) FROM authorize_consents WHERE session=?`, session) >= consentPerson ||
			count(tx, `SELECT count(*) FROM authorize_consents WHERE client IN (SELECT id FROM agent_clients WHERE connector=?)`, c.name) >= consents {
			tooMany(w, "Too many open requests")
		}
		exec(tx, `INSERT INTO authorize_consents VALUES(?,?,?,?,?,?,'',?,?)`, hash(page.Consent), session, a.ID, client, redirect, state, challenge, now+consentAge)
	})
	render(w, "agentConsent", page)
}

func (s *Server) stillSignedIn(q queryer, session, account string) {
	if count(q, `SELECT count(*) FROM browser_sessions WHERE hash=? AND account=? AND expires_at>?`, session, account, s.unix()) == 0 {
		fail(401, "login_required", "Sign in again")
	}
}

// agentApprove is the person's click, already inside the transaction that
// spent the consent. It answers what to add to the redirect address.
func (s *Server) agentApprove(tx *sql.Tx, c connector, a account, form url.Values, client, redirect, challenge string) url.Values {
	k := s.agentClientFor(tx, c, client, redirect)
	if form.Get("decision") != "connect" {
		return url.Values{"error": {"access_denied"}}
	}
	companies, now := []string{}, s.unix()
	later, personal, machines := form.Get("later") == "1", form.Get("personal") == "1", form.Get("machines") == "1"
	if c.personal() {
		later, personal, machines = false, false, false
		if !s.Machines.MacOwner(a.Email) && !s.Machines.WhatsAppOwner(a.Email) {
			forbidden()
		}
	} else {
		for _, slug := range form["company"] {
			if role(tx, slug, a.ID) == "" {
				fail(400, "invalid_request", "You are not a member of one of the companies")
			}
			companies = append(companies, slug)
		}
		if len(companies) == 0 && !personal {
			fail(400, "nothing_chosen", "Choose at least one company or the personal sessions")
		}
	}
	family, code := secret(16), secret(32)
	exec(tx, `INSERT INTO families(id,account,client) VALUES(?,?,?)`, family, a.ID, client)
	exec(tx, `INSERT INTO agent_connections(family,connector,name,redirect,code,companies,later,personal,machines,connected_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		family, c.name, k.Name, redirect, hash(code), jsonText(companies), later, personal, machines, now, now+120)
	exec(tx, `INSERT INTO auth_codes VALUES(?,?,?,?,?,'',?)`, hash(code), a.ID, client, redirect, challenge, now+120)
	return url.Values{"code": {code}}
}

// agentToken is /token for an agent. It answers false for anything that is not
// a live grant of this client at this connector.
func (s *Server) agentToken(tx *sql.Tx, w http.ResponseWriter, c connector, form url.Values, access, refresh string) (withRefresh, ok bool) {
	client, now := form.Get("client_id"), s.unix()
	if !scan(tx.QueryRow(`SELECT refresh FROM agent_clients WHERE id=? AND connector=?`, client, c.name), &withRefresh) {
		return false, false
	}
	var family, redirect string
	switch form.Get("grant_type") {
	case "authorization_code":
		var challenge string
		code := hash(form.Get("code"))
		if !scan(tx.QueryRow(`SELECT n.family,a.redirect,a.challenge FROM auth_codes a JOIN agent_connections n ON n.code=a.hash JOIN families f ON f.id=n.family
 WHERE a.hash=? AND a.client=? AND a.expires_at>? AND f.revoked=0 AND n.connector=?`, code, client, now, c.name), &family, &redirect, &challenge) ||
			redirect != form.Get("redirect_uri") || subtle.ConstantTimeCompare([]byte(challenge), []byte(pkceOf(form.Get("code_verifier")))) != 1 {
			return false, false
		}
		exec(tx, `DELETE FROM auth_codes WHERE hash=?`, code)
	case "refresh_token":
		old := hash(form.Get("refresh_token"))
		var spent bool
		if !scan(tx.QueryRow(`SELECT t.family,t.spent,n.redirect FROM refresh_tokens t JOIN families f ON f.id=t.family JOIN agent_connections n ON n.family=f.id
 WHERE t.hash=? AND t.expires_at>? AND f.client=? AND f.revoked=0 AND n.connector=?`, old, now, client, c.name), &family, &spent, &redirect) {
			return false, false
		}
		if spent { // somebody else holds a copy: the connection ends for both
			exec(tx, `UPDATE families SET revoked=1 WHERE id=?`, family)
			s.running.end(family)
			return false, false
		}
		if count(tx, `SELECT count(*) FROM refresh_tokens WHERE family=? AND spent_at>?`, family, now-10) > 0 {
			w.Header().Set("Retry-After", "10")
			fail(429, "temporarily_unavailable", "One renewal every 10 seconds")
		}
		exec(tx, `UPDATE refresh_tokens SET spent=1,spent_at=? WHERE hash=?`, now, old)
	}
	if !s.redirectAllowed(redirect) { // the operator's list changed
		return false, false
	}
	expires := now + agentAccess
	if withRefresh {
		expires = now + agentIdle
		exec(tx, `INSERT INTO refresh_tokens(hash,family,expires_at) VALUES(?,?,?)`, hash(refresh), family, expires)
	}
	exec(tx, `INSERT INTO access_tokens VALUES(?,?,?)`, hash(access), family, now+agentAccess)
	exec(tx, `UPDATE agent_connections SET expires_at=? WHERE family=?`, expires, family)
	return withRefresh, true
}
