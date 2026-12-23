package account

import (
	"database/sql"
	"log"
	"net/http"
	"regexp"
	"strings"

	"github.com/henrygd/beszel/internal/megamind"
)

type company struct {
	Slug   string      `json:"slug"`
	Name   string      `json:"name"`
	MCP    string      `json:"mcp_url"`
	Events string      `json:"events_url"`
	Prefix string      `json:"api_prefix"`
	Role   string      `json:"role"`
	State  string      `json:"state"`
	GitHub *githubView `json:"github"`
}
type member struct {
	Account string `json:"account"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	Role    string `json:"role"`
	Joined  string `json:"joined"`
}
type invite struct {
	ID      string  `json:"id"`
	Email   string  `json:"email"`
	Role    string  `json:"role"`
	Expires string  `json:"expires_at"`
	Used    *string `json:"used_at"`
}
type newInvite struct {
	Role     string `json:"-"`
	Slug     string `json:"-"`
	Delivery string `json:"-"`
	ID       string `json:"id"`
	Code     string `json:"code"`
	URL      string `json:"url"`
	Expires  string `json:"expires_at"`
}

var slugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)

func slugOK(v string) bool {
	return slugPattern.MatchString(v) && !strings.Contains(reservedSlugs, " "+v+" ")
}
func roleOK(r string) bool { return r == "owner" || r == "creator" }
func role(q queryer, slug, id string) (role string) {
	scan(q.QueryRow(`SELECT role FROM memberships WHERE company=? AND account=? AND state='active'`, slug, id), &role)
	return
}
func active(q queryer, slug string) bool {
	return count(q, `SELECT count(*) FROM companies WHERE slug=? AND state='active'`, slug) == 1
}
func requireMember(q queryer, slug, id string, owner bool) string {
	r := role(q, slug, id)
	if r == "" || (owner && r != "owner") || !active(q, slug) {
		forbidden()
	}
	return r
}

func (s *Server) companyRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, s.bearer(r).account) })
	m.HandleFunc("GET /api/me/companies", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, s.companies(s.bearer(r).ID)) })
	m.HandleFunc("POST /api/me/companies/{slug}/devices", s.addDevice)
	m.HandleFunc("GET /api/companies/{slug}/members", func(w http.ResponseWriter, r *http.Request) {
		list, _ := s.members(r.PathValue("slug"), s.bearer(r).ID)
		respond(w, 200, list)
	})
	m.HandleFunc("PATCH /api/companies/{slug}/members/{account}", func(w http.ResponseWriter, r *http.Request) {
		p := s.bearer(r)
		var input struct{ Role string }
		decode(r, &input)
		if !roleOK(input.Role) {
			fail(400, "invalid_role", "Use owner or creator")
		}
		s.changeMember(r.PathValue("slug"), p.ID, r.PathValue("account"), input.Role)
		w.WriteHeader(204)
	})
	m.HandleFunc("DELETE /api/companies/{slug}/members/{account}", func(w http.ResponseWriter, r *http.Request) {
		s.changeMember(r.PathValue("slug"), s.bearer(r).ID, r.PathValue("account"), "")
		w.WriteHeader(204)
	})
	m.HandleFunc("POST /api/companies/{slug}/invites", func(w http.ResponseWriter, r *http.Request) {
		p := s.bearer(r)
		var input struct{ Email, Role string }
		decode(r, &input)
		respond(w, 201, s.makeInvite(r.PathValue("slug"), p.ID, input.Email, input.Role))
	})
	m.HandleFunc("GET /api/companies/{slug}/invites", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, s.invites(r.PathValue("slug"), s.bearer(r).ID))
	})
	m.HandleFunc("DELETE /api/companies/{slug}/invites/{id}", func(w http.ResponseWriter, r *http.Request) {
		p, slug := s.bearer(r), r.PathValue("slug")
		s.write(func(tx *sql.Tx) {
			requireMember(tx, slug, p.ID, true)
			if exec(tx, `UPDATE invites SET revoked=1 WHERE company=? AND id=?`, slug, r.PathValue("id")) == 0 {
				notFound()
			}
		})
		w.WriteHeader(204)
	})
	m.HandleFunc("POST /api/invites/{code}/accept", func(w http.ResponseWriter, r *http.Request) {
		s.acceptInvite(s.bearer(r).account, r.PathValue("code"))
		w.WriteHeader(204)
	})
	m.HandleFunc("DELETE /api/companies/{slug}", func(w http.ResponseWriter, r *http.Request) {
		p, slug := s.bearer(r), r.PathValue("slug")
		var input struct{ Confirm string }
		decode(r, &input)
		if input.Confirm != slug {
			fail(400, "confirm_required", "Confirm with the company slug")
		}
		s.closeCompany(slug, p.ID)
		w.WriteHeader(204)
	})
}

func (s *Server) companies(id string) []company {
	out := []company{}
	rows(s.readDB, func(r *sql.Rows) {
		c := company{State: "active"}
		var org sql.NullString
		var connected sql.NullInt64
		scan(r, &c.Slug, &c.Name, &c.Role, &org, &connected)
		c.GitHub = viewGitHub(org, connected)
		c.Prefix = "/api/" + c.Slug
		address := s.companyAddress(c.Slug)
		c.MCP, c.Events = address+c.Prefix+"/mcp", address+c.Prefix+"/events"
		out = append(out, c)
	}, `SELECT c.slug,c.name,m.role,g.org,g.connected_at FROM companies c JOIN memberships m ON c.slug=m.company LEFT JOIN company_github g ON c.slug=g.company WHERE m.account=? AND m.state='active' AND c.state='active' ORDER BY c.slug`, id)
	return out
}

func (s *Server) members(slug, id string) ([]member, bool) {
	list := []member{}
	owner := false
	s.read(func(tx *sql.Tx) {
		owner = requireMember(tx, slug, id, false) == "owner"
		rows(tx, func(r *sql.Rows) {
			var m member
			var joined int64
			scan(r, &m.Account, &m.Email, &m.Name, &m.Role, &joined)
			m.Joined = date(joined)
			list = append(list, m)
		}, `SELECT a.id,a.email,a.name,m.role,m.joined FROM memberships m JOIN accounts a ON a.id=m.account WHERE m.company=? AND m.state='active' ORDER BY a.email`, slug)
	})
	return list, owner
}

// AddCompany creates a company with its first owner, who may be new. Only the
// operator does this (megamind company add).
func (s *Server) AddCompany(slug, name, owner string) (err error) {
	defer caught(&err)
	if !slugOK(slug) {
		fail(400, "invalid_slug", "Use 2 to 31 characters: a-z, 0-9 and -, starting with a letter; some names are reserved")
	}
	if name = strings.TrimSpace(name); name == "" || !plainField(name, 120) {
		fail(400, "invalid_name", "Invalid company name")
	}
	if owner = normalize(owner); owner == "" {
		fail(400, "invalid_email", "Invalid owner email address")
	}
	s.write(func(tx *sql.Tx) {
		if count(tx, `SELECT count(*) FROM companies WHERE slug=?`, slug) > 0 {
			fail(409, "slug_taken", "This company already exists")
		}
		id := ensureAccount(tx, owner)
		exec(tx, `INSERT INTO companies(slug,name,state) VALUES(?,?,'active')`, slug, name)
		exec(tx, `INSERT INTO memberships(company,account,role,joined,state) VALUES(?,?,'owner',?,'active')`, slug, id, s.unix())
	})
	return nil
}

// closeCompany ends a company: nobody reaches it any more. Its files stay for
// the operator to archive or delete, and its slug stays taken.
func (s *Server) closeCompany(slug, actor string) {
	s.write(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		exec(tx, `UPDATE companies SET state='closed' WHERE slug=?`, slug)
		exec(tx, `UPDATE invites SET revoked=1 WHERE company=?`, slug)
		exec(tx, `DELETE FROM company_github WHERE company=?`, slug)
	})
	s.running.end(companyKey(slug)) // commands on its machines
	s.companiesMu.Lock()
	c := s.open[slug]
	delete(s.open, slug)
	s.companiesMu.Unlock()
	if c != nil {
		if err := c.Close(); err != nil {
			log.Printf("company %s: close: %v", slug, err)
		}
	}
}

func (s *Server) changeMember(slug, actor, target, next string) {
	c := s.company(slug)
	if next == "" { // after the commit
		defer s.memberLeft(slug, target)
	}
	s.write(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, next != "" || actor != target)
		previous := role(tx, slug, target)
		if previous == "" {
			notFound()
		}
		if previous == next {
			return
		}
		if previous == "owner" && count(tx, `SELECT count(*) FROM memberships WHERE company=? AND state='active' AND role='owner'`, slug) == 1 {
			fail(409, "last_owner", "Company must keep an owner")
		}
		if next == "" {
			exec(tx, `UPDATE memberships SET state='removed' WHERE company=? AND account=?`, slug, target)
			if s.Machines.OwnersSync[slug] != "" {
				exec(tx, `INSERT INTO owners_sync VALUES(?,1) ON CONFLICT(company) DO UPDATE SET rev=rev+1`, slug)
			}
		} else {
			exec(tx, `UPDATE memberships SET role=? WHERE company=? AND account=?`, next, slug, target)
		}
		s.tell(tx, c, slug, target)
	})
}

// addDevice registers a computer in a company. The check of the token, the
// membership and the new credential happen under one writer, so a removal or
// a sign-out everywhere comes wholly before or wholly after.
func (s *Server) addDevice(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	var in struct {
		Hash  string `json:"credential_hash"`
		Label string `json:"label"`
	}
	decode(r, &in)
	p := s.bearer(r)
	if !active(s.readDB, slug) || role(s.readDB, slug, p.ID) == "" {
		fail(403, "not_a_member", "An active membership is required")
	}
	c := s.company(slug)
	var device megamind.Device
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		p := s.bearerFrom(tx, r)
		var err error
		device, err = c.AddDevice(p.ID, in.Hash, in.Label)
		companyFailure(err)
	})
	respond(w, 200, device)
}

func (s *Server) makeInvite(slug, actor, email, r string) newInvite {
	if email != "" {
		email = normalize(email)
		if email == "" {
			fail(400, "invalid_email", "Enter a valid email address")
		}
	}
	if !roleOK(r) {
		fail(400, "invalid_role", "Use owner or creator")
	}
	var result newInvite
	s.write(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		requireInviteRole(tx, slug, email, r, s.unix())
		result = s.insertInvite(tx, slug, actor, email, r)
	})
	s.kick()
	return result
}

// insertInvite creates one invitation inside the caller's transaction. The
// caller has already checked that actor is an active owner of slug.
func (s *Server) insertInvite(tx *sql.Tx, slug, actor, email, r string) newInvite {
	id := secret(16)
	code := s.inviteCode(id, email)
	expires := s.unix() + 7*86400
	exec(tx, `INSERT INTO invites(id,code_hash,company,inviter,email,role,expires_at) VALUES(?,?,?,?,?,?,?)`, id, hash(code), slug, actor, email, r, expires)
	if email != "" {
		exec(tx, `INSERT INTO mail_receipts VALUES(?, '', 'queued', ?)`, "invite:"+id, expires)
	}
	s.queueEvent(tx, slug, id, "invite.created")
	result := newInvite{Role: r, ID: id, Code: code, URL: s.URL + "/invites/" + code, Expires: date(expires), Slug: slug, Delivery: "Convite por link. Nenhum e-mail solicitado."}
	if email != "" {
		result.Delivery = mailLabel("queued", 0)
	}
	return result
}
func (s *Server) invites(slug, actor string) []invite {
	out := []invite{}
	s.read(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		rows(tx, func(r *sql.Rows) {
			var i invite
			var expires int64
			var used sql.NullInt64
			scan(r, &i.ID, &i.Email, &i.Role, &expires, &used)
			i.Expires = date(expires)
			if used.Valid {
				d := date(used.Int64)
				i.Used = &d
			}
			out = append(out, i)
		}, `SELECT id,email,role,expires_at,used_at FROM invites WHERE company=? AND revoked=0 ORDER BY expires_at,id`, slug)
	})
	return out
}
func (s *Server) acceptInvite(a account, code string) string {
	return s.admitInvite(a, `code_hash=?`, hash(code))
}

// acceptInviteID accepts an invitation addressed to the verified email of the
// signed-in account without the link. Link-only invitations (empty email) are
// never selectable here: they still require their code.
func (s *Server) acceptInviteID(a account, id string) string {
	if a.Email == "" {
		fail(400, "invite_invalid", "Invite is invalid or expired")
	}
	return s.admitInvite(a, `id=? AND email<>'' AND email=?`, id, a.Email)
}

// admitInvite revalidates state, expiration, recipient, company and inviter in
// the same write transaction that consumes the invitation.
func (s *Server) admitInvite(a account, where string, args ...any) string {
	var slug string
	scan(s.readDB.QueryRow(`SELECT company FROM invites WHERE `+where, args...), &slug)
	if slug == "" {
		fail(400, "invite_invalid", "Invite is invalid or expired")
	}
	if !active(s.readDB, slug) {
		fail(409, "company_inactive", "Company is not active")
	}
	c := s.company(slug)
	s.write(func(tx *sql.Tx) {
		var id, inviter, email, r string
		now := s.unix()
		if !scan(tx.QueryRow(`SELECT id,company,inviter,email,role FROM invites WHERE `+where+` AND used_at IS NULL AND revoked=0 AND expires_at>?`, append(args, now)...), &id, &slug, &inviter, &email, &r) {
			fail(400, "invite_invalid", "Invite is invalid or expired")
		}
		if !active(tx, slug) {
			fail(409, "company_inactive", "Company is not active")
		}
		if email != "" && email != a.Email {
			fail(403, "email_mismatch", "Sign in with the invited email address")
		}
		requireInviteRole(tx, slug, email, r, now)
		exec(tx, `UPDATE invites SET used_at=? WHERE id=?`, now, id)
		// Sibling links must not allow re-entry after a subsequent removal.
		if email != "" {
			exec(tx, `UPDATE invites SET revoked=1 WHERE company=? AND email=? AND used_at IS NULL AND revoked=0`, slug, email)
		}
		if role(tx, slug, inviter) != "owner" {
			fail(400, "invite_invalid", "Invite is invalid or expired")
		}
		if exec(tx, `INSERT INTO memberships(company,account,role,joined,state) VALUES(?,?,?,?,'active') ON CONFLICT(company,account) DO UPDATE SET role=excluded.role,joined=excluded.joined,state='active' WHERE memberships.state='removed'`, slug, a.ID, r, now) > 0 {
			s.tell(tx, c, slug, a.ID)
		}
		s.queueEvent(tx, slug, id, "invite.accepted")
	})
	s.kick()
	return slug
}
