package account

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	_ "github.com/henrygd/beszel/internal/migrations" // a company is created with them
)

// The open companies and the direct calls into them. Lock order: a write
// transaction of server.db first, then the company.

// Names under /api/ that are the server's own.
// The last ones start an address in the tools of an agent.
const reservedSlugs = " www api app id personal none custom me health companies invites hubs pessoal session direct request chat actor device dm "

// companyPath is the company a request is for, or "". Its API and MCP are
// under /api/<slug>/, its page at /companies/<slug>/devices, and the OAuth
// documents of that path after /.well-known/….
func companyPath(path string) string {
	path = strings.TrimPrefix(path, "/.well-known/oauth-protected-resource")
	path = strings.TrimPrefix(path, "/.well-known/oauth-authorization-server")
	if rest, ok := strings.CutPrefix(path, "/companies/"); ok {
		slug, page, _ := strings.Cut(rest, "/")
		if page == "devices" && slugOK(slug) {
			return slug
		}
		return ""
	}
	rest, ok := strings.CutPrefix(path, "/api/")
	slug, _, _ := strings.Cut(rest, "/")
	if !ok || !slugOK(slug) {
		return ""
	}
	return slug
}

func (s *Server) serveCompany(w http.ResponseWriter, r *http.Request, slug string) {
	c := s.company(slug)
	if token := cookieValue(r, sessionCookie); token != "" {
		if a := s.browser(r); a.ID != "" {
			r = r.WithContext(megamind.WithBrowser(r.Context(), megamind.Browser{Account: a.ID, Valid: func() bool {
				return count(s.readDB, `SELECT count(*) FROM browser_sessions WHERE hash=? AND account=? AND expires_at>?`, hash(token), a.ID, s.unix()) == 1
			}}))
		}
	}
	c.ServeHTTP(w, r)
}

// company returns the open company, opening it if this is its first use since
// the start (or since `megamind company add`).
func (s *Server) company(slug string) *megamind.Company {
	s.companiesMu.Lock()
	defer s.companiesMu.Unlock()
	if c := s.open[slug]; c != nil {
		return c
	}
	var name, state string
	if !scan(s.readDB.QueryRow(`SELECT name,state FROM companies WHERE slug=?`, slug), &name, &state) {
		notFound()
	}
	if state != "active" {
		fail(410, "company_closed", "This company was closed")
	}
	address := s.companyAddress(slug)
	err := checkAddress(address)
	var c *megamind.Company
	if err == nil {
		c, err = megamind.Open(s.companyDir(slug), megamind.Settings{Slug: slug, Name: name, URL: s.URL, Address: address, GitHub: s.companyGitHub(slug), Machines: s.companyMachines(slug)})
	}
	if err != nil {
		log.Printf("company %s does not open: %v", slug, err)
		fail(503, "company_unavailable", "This company is not available right now")
	}
	// A stop between the two writes of a change leaves the company behind.
	for _, m := range s.memberships(s.readDB, slug, "") {
		if err := c.SetMember(m); err != nil {
			log.Printf("company %s, account %s: %v", slug, m.Account, err)
		}
	}
	s.open[slug] = c
	return c
}

// companyAddress is where clients reach a company: <COMPANY>_PUBLIC_URL, for
// one that had an address of its own before it moved here, else the server's.
// A computer and a connector belong to the address they registered at.
func (s *Server) companyAddress(slug string) string {
	return env(strings.ToUpper(strings.ReplaceAll(slug, "-", "_"))+"_PUBLIC_URL", s.URL)
}

func (s *Server) companyDir(slug string) string { return filepath.Join(s.Data, "companies", slug) }

// OpenCompanies opens every company, so migrations run at the start. One that
// fails is reported and does not stop the others.
func (s *Server) OpenCompanies() {
	var slugs []string
	rows(s.readDB, func(r *sql.Rows) { var slug string; scan(r, &slug); slugs = append(slugs, slug) }, `SELECT slug FROM companies WHERE state='active' ORDER BY slug`)
	for _, slug := range slugs {
		workerSafe(func() { s.company(slug) })
	}
}

func (s *Server) memberships(q queryer, slug, account string) (out []megamind.Member) {
	rows(q, func(r *sql.Rows) {
		var m megamind.Member
		var state string
		var signedOut int64
		scan(r, &m.Account, &m.Email, &m.Name, &m.Role, &state, &signedOut)
		m.Active = state == "active"
		if signedOut > 0 {
			m.SignedOut = time.UnixMilli(signedOut)
		}
		out = append(out, m)
	}, `SELECT a.id,a.email,a.name,m.role,m.state,a.signed_out_at FROM memberships m JOIN accounts a ON a.id=m.account WHERE m.company=? AND (?='' OR m.account=?)`, slug, account, account)
	return
}

// tell gives c the membership just written in tx. A failure undoes tx.
func (s *Server) tell(tx *sql.Tx, c *megamind.Company, slug, account string) {
	for _, m := range s.memberships(tx, slug, account) {
		companyFailure(c.SetMember(m))
	}
}

func companyFailure(err error) {
	var f *megamind.Failure
	switch {
	case err == nil:
	case errors.Is(err, megamind.ErrUserExists):
		fail(409, "user_exists", "The company has another user with this email")
	case errors.As(err, &f):
		fail(f.Status(), f.Code, f.Message)
	default:
		log.Printf("company call failed: %v", err)
		fail(503, "company_unavailable", "This company is not available right now")
	}
}

// githubLink is the GitHub side of one company: its connection in server.db
// and an installation token, fetched when the company asks.
type githubLink struct {
	s       *Server
	slug    string
	mu      sync.Mutex
	rev     int64
	token   string
	expires time.Time
}

func (s *Server) companyGitHub(slug string) megamind.GitHub {
	if s.GitHub == nil {
		return nil
	}
	return &githubLink{s: s, slug: slug}
}

func (g *githubLink) Connection() (c megamind.GitHubConnection, ok bool) {
	// Called from the company's background work too: an unreadable answer is no
	// connection for now, never a panic.
	err := g.s.readDB.QueryRow(`SELECT org,org_id,installation_id,rev FROM company_github WHERE company=?`, g.slug).Scan(&c.Org, &c.OrgID, &c.Installation, &c.Rev)
	return c, err == nil
}

func (g *githubLink) Token(ctx context.Context) (string, time.Time, error) {
	at, ok := g.Connection()
	if !ok {
		return "", time.Time{}, errGitHub
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.s.now()
	if g.rev != at.Rev || g.expires.Sub(now) < 5*time.Minute {
		token, err := g.s.GitHub.mint(ctx, now.Unix(), at.Installation)
		if err != nil {
			return "", time.Time{}, err
		}
		g.rev, g.token, g.expires = at.Rev, token.Token, token.ExpiresAt
	}
	return g.token, g.expires, nil
}
