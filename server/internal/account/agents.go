package account

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"golang.org/x/net/publicsuffix"
)

// Personal agents: a person's own assistants (Claude's Duet, Muse, Dots or any
// program that speaks MCP with OAuth) reach everything that person has on this
// server through one address. Each one is a connection of its own: the person
// approves it, sees it in a list and ends it without touching the others. What
// it sends is its owner speaking, and it controls the owner's own sessions and
// Spaces, never anybody else's.
//
//	agents.go          connections: who they are, what they reach, the list
//	agents_oauth.go    how one is made: registration, consent, tokens
//	agents_mcp.go      the MCP endpoint
//	agents_tools.go    company tools; agents_personal.go: personal sessions
//	agents_skills.go   the companies' skills
//	agents_events.go   MCP Events; agents_webhook.go: their webhooks
//	agents_machines.go the optional tools: VMs, Mac, WhatsApp

// connector is an address agents connect to. There are two, with separate
// clients, consent and tokens: the one of the personal agents, and the one of
// the owner's Mac and WhatsApp, only when the operator set those up.
type connector struct {
	name   string // agent_clients.connector
	issuer string // of its OAuth; its endpoints are under it
	path   string // of those endpoints on this server
	mcp    string // the address, and the audience of its tokens
}

func (c connector) personal() bool { return c.name == "personal" }

func (s *Server) connectors() []connector {
	list := []connector{{"agents", s.URL, "", s.MCPURL}}
	if s.Machines.Personal() {
		list = append(list, connector{"personal", s.URL + "/pessoal", "/pessoal", s.PersonalMCPURL})
	}
	return list
}

// metadata is where the address describes itself (RFC 9728).
func (c connector) metadata() string {
	path := mcpPath(c.mcp)
	return strings.TrimSuffix(c.mcp, path) + "/.well-known/oauth-protected-resource" + path
}

func (s *Server) agentRoutes(m *http.ServeMux) {
	for _, c := range s.connectors() {
		resource := func(w http.ResponseWriter, r *http.Request) {
			respond(w, 200, map[string]any{"resource": c.mcp, "authorization_servers": []string{c.issuer},
				"bearer_methods_supported": []string{"header"}, "scopes_supported": []string{agentScope}})
		}
		m.HandleFunc("GET /.well-known/oauth-protected-resource"+mcpPath(c.mcp), resource)
		m.HandleFunc(mcpPath(c.mcp), s.mcp(c))
		m.HandleFunc("POST "+c.path+"/register", s.registerAgent(c))
		m.HandleFunc("GET /.well-known/oauth-authorization-server"+c.path, s.discovery(c))
		m.HandleFunc("GET /.well-known/openid-configuration"+c.path, s.discovery(c))
		m.HandleFunc("GET "+c.path+"/authorize", s.authorize(c))
		m.HandleFunc("POST "+c.path+"/authorize", s.authorizeConfirm(c))
		m.HandleFunc("POST "+c.path+"/token", s.token(c))
	}
	m.HandleFunc("GET /api/me/agents", func(w http.ResponseWriter, r *http.Request) {
		p := s.bearer(r)
		respond(w, 200, map[string]any{"address": s.MCPURL, "agents": s.agents(p.ID)})
	})
	m.HandleFunc("POST /api/me/skills", s.mySkills)
	m.HandleFunc("PUT "+skillWritePath+"{company}/{skill}", s.publishSkill)
	m.HandleFunc("DELETE "+skillWritePath+"{company}/{skill}", s.removeSkill)
	m.HandleFunc("DELETE /api/me/agents/{agent}", func(w http.ResponseWriter, r *http.Request) {
		s.disconnectAgent(s.bearer(r).ID, r.PathValue("agent"))
		w.WriteHeader(204)
	})
	m.HandleFunc("POST /app/agents/{agent}/disconnect", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.browserPost(w, r, "/app")
		if !ok {
			return
		}
		webForm(r)
		s.disconnectAgent(a.ID, r.PathValue("agent"))
		http.Redirect(w, r, "/app#agentes", 303)
	})
}

// agentPath reports the addresses of the agents: calls there may wait, so they
// take no request slot and have limits of their own.
func (s *Server) agentPath(path string) bool {
	return slices.ContainsFunc(s.connectors(), func(c connector) bool { return path == mcpPath(c.mcp) })
}

// --- where an agent receives its access ---

var plainHost = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?$`)

// redirectShape accepts what an agent may register: an https address of
// another host, or a program on the person's computer (RFC 8252). The host is
// plain ASCII, so what the person reads on the consent page is what it is.
func (s *Server) redirectShape(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.User != nil || u.Opaque != "" || strings.ContainsAny(raw, "#\\\"'<> ") ||
		strings.ContainsFunc(raw, func(r rune) bool { return r <= 0x20 || r >= 0x7f }) || !strings.HasPrefix(raw, u.Scheme+"://") {
		return nil, false
	}
	// Never the names of the answer itself.
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || q.Has("code") || q.Has("state") || q.Has("error") || q.Has("iss") {
		return nil, false
	}
	host := u.Hostname()
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, false
		}
	}
	if loopbackHost(host) && u.Scheme == "http" {
		return u, u.Port() != ""
	}
	if u.Scheme != "https" || !plainHost.MatchString(host) && net.ParseIP(host) == nil {
		return nil, false
	}
	// A code sent to one of our own pages would reach nobody the person chose.
	for _, own := range []string{s.URL, s.MCPURL, s.PersonalMCPURL} {
		if o, _ := url.Parse(own); strings.EqualFold(strings.TrimSuffix(host, "."), o.Hostname()) {
			return nil, false
		}
	}
	return u, true
}

func loopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// redirectAllowed: anywhere of the right shape, or only the operator's list
// when there is one.
func (s *Server) redirectAllowed(raw string) bool {
	u, ok := s.redirectShape(raw)
	if !ok || len(s.AgentRedirects) == 0 {
		return ok
	}
	return slices.Contains(s.AgentRedirects, raw) || u.Scheme == "http" && slices.Contains(s.AgentRedirects, "http://"+strings.TrimSuffix(u.Host, ":"+u.Port())+":*")
}

// parseRedirects reads MEGAMIND_OAUTH_REDIRECT_ALLOWLIST, which the companies'
// own connectors use too: exact addresses, or http://localhost:*.
func parseRedirects(list string) (out []string, err error) {
	for _, raw := range strings.Split(list, ",") {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		plain := strings.TrimSuffix(raw, ":*")
		u, err := url.Parse(plain)
		if err != nil || u.Hostname() == "" || u.Fragment != "" || u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())) || plain != raw && u.Scheme != "http" {
			return nil, fmt.Errorf("MEGAMIND_OAUTH_REDIRECT_ALLOWLIST: invalid address %q", raw)
		}
		out = append(out, raw)
	}
	return out, nil
}

// domainOf is what tells a person who receives the access: the registered
// domain, without the subdomains anybody can choose. "" is this computer.
func domainOf(redirect string) string {
	u, err := url.Parse(redirect)
	if err != nil || u.Scheme == "http" {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if domain, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil && net.ParseIP(host) == nil {
		return domain
	}
	return host
}

// --- a connection ---

// agent is a live connection.
type agent struct {
	account
	ID              string
	Name            string // as the program calls itself
	connector       string
	companies       string // JSON list of slugs
	later, personal bool
	machines        bool
	connected, used int64
	expires         int64
	redirect        string
}

const agentColumns = `a.id,a.email,a.name,c.family,c.name,c.connector,c.companies,c.later,c.personal,c.machines,c.connected_at,c.used_at,c.expires_at,c.redirect
 FROM agent_connections c JOIN families f ON f.id=c.family JOIN accounts a ON a.id=f.account`

func scanAgent(row interface{ Scan(...any) error }) (g agent, ok bool) {
	ok = scan(row, &g.account.ID, &g.Email, &g.account.Name, &g.ID, &g.Name, &g.connector, &g.companies, &g.later, &g.personal, &g.machines, &g.connected, &g.used, &g.expires, &g.redirect)
	return
}

// bearerAgent is the connection behind a request to c. A token of the other
// connector, of mm or of a company is not one.
func (s *Server) bearerAgent(r *http.Request, c connector) (agent, bool) {
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) != 2 || len(r.Header.Values("Authorization")) != 1 || !strings.EqualFold(parts[0], "Bearer") || !tokenChars.MatchString(parts[1]) {
		return agent{}, false
	}
	now := s.unix()
	g, ok := scanAgent(s.readDB.QueryRow(`SELECT `+agentColumns+` JOIN access_tokens t ON t.family=f.id WHERE t.hash=? AND t.expires_at>? AND f.revoked=0 AND c.expires_at>? AND c.connector=?`, hash(parts[1]), now, now, c.name))
	if ok && now-g.used >= 60 {
		s.write(func(tx *sql.Tx) { exec(tx, `UPDATE agent_connections SET used_at=? WHERE family=?`, now, g.ID) })
	}
	return g, ok
}

// liveAgent reads a connection again; false when it ended.
func (s *Server) liveAgent(id string) (agent, bool) {
	return scanAgent(s.readDB.QueryRow(`SELECT `+agentColumns+` WHERE c.family=? AND f.revoked=0 AND c.expires_at>?`, id, s.unix()))
}

type agentCompany struct{ ID, Label string }

// reach is the companies of g now: the ones it was given, of those the person
// is still in.
func (s *Server) reach(g agent) []agentCompany {
	out := []agentCompany{}
	rows(s.readDB, func(r *sql.Rows) {
		var c agentCompany
		scan(r, &c.ID, &c.Label)
		out = append(out, c)
	}, `SELECT c.slug,c.name FROM memberships m JOIN companies c ON c.slug=m.company WHERE m.account=? AND m.state='active' AND c.state='active'
 AND (m.company IN (SELECT value FROM json_each(?)) OR ? AND m.joined>?) ORDER BY c.slug`, g.account.ID, g.companies, g.later, g.connected)
	return out
}

func (g agent) in() megamind.Connection {
	return megamind.Connection{ID: g.ID, Account: g.account.ID, Client: g.Name}
}

// errAgentGone: the connection, or its place in one company, ended.
var errAgentGone = errors.New("Reconecte este agente ao Megamind para usar esta empresa novamente.")
var errAgentUpstream = errors.New("A empresa não respondeu. Tente novamente.")

// inCompany runs fn on the open company. fn's failure and a company that does
// not open are errors, never a panic.
func (s *Server) inCompany(slug string, fn func(*megamind.Company) error) (err error) {
	defer caught(&err)
	return fn(s.company(slug))
}

// companyError is a company's refusal as an agent reads it.
func companyError(err error) error {
	var f *megamind.Failure
	switch {
	case err == nil:
		return nil
	case errors.As(err, &f) && (f.Code == "unauthenticated" || f.Code == "not_a_member"):
		return errAgentGone
	case errors.As(err, &f) && f.Code == "rate_limited":
		return errors.New("A empresa limitou as chamadas deste agente. Aguarde um minuto e tente de novo.")
	}
	return errAgentUpstream
}

// --- what runs for a connection right now ---

// running ends the waits, streams and commands of a connection, an account or
// a member the moment they lose access. A caller registers first and checks
// the access after, so nothing slips between the two.
type running struct {
	mu   sync.Mutex
	next int
	ends map[string]map[int]context.CancelFunc
}

func (r *running) start(ctx context.Context, keys ...string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ends == nil {
		r.ends = map[string]map[int]context.CancelFunc{}
	}
	r.next++
	id := r.next
	for _, k := range keys {
		if r.ends[k] == nil {
			r.ends[k] = map[int]context.CancelFunc{}
		}
		r.ends[k][id] = cancel
	}
	return ctx, func() {
		cancel()
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, k := range keys {
			if delete(r.ends[k], id); len(r.ends[k]) == 0 {
				delete(r.ends, k)
			}
		}
	}
}

func (r *running) end(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cancel := range r.ends[key] {
		cancel()
	}
}

func companyKey(slug string) string         { return "company\x00" + slug }
func memberKey(slug, account string) string { return slug + "\x00" + account }

// --- the person's list ---

// agentView is a connection as its owner sees it. One an agent made at a
// company's own address is there too, as <company>.<id>.
type agentView struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Domain    string   `json:"domain"` // "" when it is a program on a computer
	Connected string   `json:"connected_at"`
	Used      string   `json:"last_used_at,omitempty"`
	Companies []string `json:"companies"`
	Personal  bool     `json:"personal"` // the personal sessions
	Machines  []string `json:"machines"` // optional tools it may use: vms, mac, whatsapp
	Alias     string   `json:"alias,omitempty"`
}

// Day is for the page.
func (v agentView) Day(when string) string {
	t, err := time.Parse(timestamp, when)
	if err != nil {
		return "nunca"
	}
	return t.In(brt).Format("02/01/2006 15:04")
}

var brt = time.FixedZone("BRT", -3*60*60)

func (s *Server) agents(account string) []agentView {
	out := []agentView{}
	var live []agent
	rows(s.readDB, func(r *sql.Rows) { g, _ := scanAgent(r); live = append(live, g) },
		`SELECT `+agentColumns+` WHERE f.account=? AND f.revoked=0 AND c.expires_at>? AND NOT EXISTS (SELECT 1 FROM auth_codes WHERE hash=c.code) ORDER BY c.connected_at DESC,c.rowid DESC`, account, s.unix())
	for _, g := range live {
		v := agentView{ID: g.ID, Name: g.Name, Domain: domainOf(g.redirect), Connected: date(g.connected), Companies: []string{}, Personal: g.personal, Machines: []string{}}
		if g.used > 0 {
			v.Used = date(g.used)
		}
		for _, c := range s.reach(g) {
			var ended bool
			if err := s.inCompany(c.ID, func(in *megamind.Company) (err error) { ended, err = in.Ended(g.in()); return }); err == nil && !ended {
				v.Companies = append(v.Companies, c.Label)
			}
		}
		if g.machines {
			v.Machines = append(v.Machines, "vms")
		}
		if g.connector == "personal" {
			for name, owns := range map[string]bool{"mac": s.Machines.MacOwner(g.Email), "whatsapp": s.Machines.WhatsAppOwner(g.Email)} {
				if owns {
					v.Machines = append(v.Machines, name)
				}
			}
			slices.Sort(v.Machines)
		}
		out = append(out, v)
	}
	defer func() {
		for i := range out {
			out[i].Alias = aliasOf(out[i].Domain)
		}
	}()
	for _, c := range s.companies(account) {
		_ = s.inCompany(c.Slug, func(in *megamind.Company) error {
			list, err := in.Connectors(account)
			for _, k := range list {
				v := agentView{ID: c.Slug + "." + k.ID, Name: k.Name, Domain: domainOf(k.Redirect), Connected: k.Connected.UTC().Format(timestamp), Companies: []string{c.Name}, Machines: []string{}}
				if !k.Used.IsZero() {
					v.Used = k.Used.UTC().Format(timestamp)
				}
				out = append(out, v)
			}
			return err
		})
	}
	return out
}

// aliasOf: `mm integrations disconnect duet`, and an mm from before there was a
// list, name one agent: Claude's. It is the one that receives its access at
// Claude's own domains. Its name proves nothing. (The one place that knows a
// particular agent.)
func aliasOf(domain string) string {
	if domain == "claude.ai" || domain == "claude.com" {
		return "duet"
	}
	return ""
}

func isDuet(v agentView) bool { return v.Alias == "duet" }

// disconnectAgent ends one connection of the account by its ID ("duet": all of
// Claude's). The others stay.
func (s *Server) disconnectAgent(account, id string) {
	if id == "duet" {
		for _, v := range s.agents(account) {
			if isDuet(v) {
				s.disconnectAgent(account, v.ID)
			}
		}
		return
	}
	if slug, connector, ok := strings.Cut(id, "."); ok {
		if role(s.readDB, slug, account) == "" {
			notFound()
		}
		companyFailure(s.inCompany(slug, func(c *megamind.Company) error { return c.EndConnector(account, connector) }))
		return
	}
	g, ok := s.liveAgent(id)
	if !ok || g.account.ID != account {
		notFound()
	}
	s.write(func(tx *sql.Tx) { exec(tx, `UPDATE families SET revoked=1 WHERE id=? AND account=?`, id, account) })
	log.Printf("agent disconnected: account=%s connection=%s", account, id)
	s.agentEnded(g)
}

// agentEnded stops what a connection is doing and closes its place in each
// company. The connection is already refused everywhere.
func (s *Server) agentEnded(g agent) {
	s.running.end(g.ID)
	for _, c := range s.companies(g.account.ID) {
		if err := s.inCompany(c.Slug, func(in *megamind.Company) error { return in.Disconnect(g.in()) }); err != nil {
			log.Printf("agent %s in company %s: %v", g.ID, c.Slug, err)
		}
	}
}

// forgetAgents deletes connections that ended (disconnected, signed out, not
// used for 90 days, a refresh token used twice) and registrations nobody used.
func (s *Server) forgetAgents() {
	now := s.unix()
	var ended []agent
	rows(s.readDB, func(r *sql.Rows) { g, _ := scanAgent(r); ended = append(ended, g) }, `SELECT `+agentColumns+` WHERE f.revoked=1 OR c.expires_at<=?`, now)
	for _, g := range ended {
		s.agentEnded(g)
	}
	s.write(func(tx *sql.Tx) {
		for _, g := range ended {
			for _, table := range []string{"access_tokens", "refresh_tokens", "agent_connections"} {
				exec(tx, `DELETE FROM `+table+` WHERE family=?`, g.ID)
			}
			exec(tx, `DELETE FROM families WHERE id=?`, g.ID)
		}
		exec(tx, forgetClients, now-clientAge)
	})
}

func jsonList(list []string) string {
	if list == nil {
		list = []string{}
	}
	raw, _ := json.Marshal(list)
	return string(raw)
}
