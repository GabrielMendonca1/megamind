package main

import (
	"database/sql"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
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
	// Additive: see membership_sync.go. Set by /me/companies only.
	SyncState string `json:"sync_state,omitempty"`
}
type member struct {
	RegistrationSeen bool   `json:"-"`
	Account          string `json:"account"`
	Email            string `json:"email"`
	Name             string `json:"name"`
	Role             string `json:"role"`
	Joined           string `json:"joined"`
	LinkRequired     bool   `json:"-"`
	LogoutPending    bool   `json:"-"`
	// Additive: visible to owners and to the member only (see membership_sync.go).
	SyncState string `json:"sync_state,omitempty"`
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
type job struct {
	State string `json:"state"`
	Step  string `json:"step"`
	Error string `json:"error,omitempty"`
}

var slugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
var prefixPattern = regexp.MustCompile(`^(/[A-Za-z0-9_~-][A-Za-z0-9_~.-]*)+$`)

func slugOK(v string) bool {
	return slugPattern.MatchString(v) && !strings.Contains(" www api app id personal none custom ", " "+v+" ")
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

func (s *site) directoryRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, s.bearer(r).account) })
	m.HandleFunc("GET /api/me/companies", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, s.companies(s.bearer(r).ID)) })
	m.HandleFunc("POST /api/hubs/{slug}/exchange-assertion", s.exchange)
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
	m.HandleFunc("POST /api/companies/{slug}/external", func(w http.ResponseWriter, r *http.Request) {
		p := s.bearer(r)
		var input struct {
			Origin string
			Prefix string `json:"api_prefix"`
		}
		decode(r, &input)
		slug := r.PathValue("slug")
		respond(w, 202, s.register(p.account, slug, slug, input.Origin, input.Prefix))
	})
	m.HandleFunc("GET /api/companies/{slug}/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		p, slug := s.bearer(r), r.PathValue("slug")
		var j job
		s.write(func(tx *sql.Tx) {
			if role(tx, slug, p.ID) != "owner" {
				forbidden()
			}
			if !scan(tx.QueryRow(`SELECT state,step,error FROM jobs WHERE company=? AND id=?`, slug, r.PathValue("id")), &j.State, &j.Step, &j.Error) {
				notFound()
			}
		})
		respond(w, 200, j)
	})
	m.HandleFunc("DELETE /api/companies/{slug}", func(w http.ResponseWriter, r *http.Request) {
		p, slug := s.bearer(r), r.PathValue("slug")
		var input struct{ Confirm string }
		decode(r, &input)
		if input.Confirm != slug {
			fail(400, "confirm_required", "Confirm with the company slug")
		}
		respond(w, 202, map[string]string{"job": s.deleteCompany(slug, p.ID)})
	})
}

func (s *site) companies(id string) []company {
	out := []company{}
	rows(s.readDB, func(r *sql.Rows) {
		var c company
		var origin string
		var org sql.NullString
		var connected sql.NullInt64
		scan(r, &c.Slug, &c.Name, &origin, &c.Prefix, &c.Role, &c.State, &org, &connected, &c.SyncState)
		if c.Slug == "lumen" {
			c.Name = "Personal"
		}
		c.GitHub = viewGitHub(org, connected)
		c.MCP = origin + c.Prefix + "/mcp"
		c.Events = origin + c.Prefix + "/events"
		out = append(out, c)
	},
		`SELECT c.slug,c.name,c.origin,c.api_prefix,m.role,c.state,g.org,g.connected_at,`+memberSyncSQL+` FROM companies c JOIN memberships m ON c.slug=m.company LEFT JOIN company_github g ON c.slug=g.company WHERE m.account=? AND m.state='active' AND c.state='active' ORDER BY c.slug`, id)
	return out
}
func (s *site) members(slug, id string) ([]member, bool) {
	list := []member{}
	owner := false
	observation, _ := s.registrations.Load(slug)
	seen, _ := observation.(registrationSnapshot)
	age := s.unix() - seen.at
	s.read(func(tx *sql.Tx) {
		owner = requireMember(tx, slug, id, false) == "owner"
		rows(tx, func(r *sql.Rows) {
			var m member
			var joined, rev, generation int64
			scan(r, &rev, &generation, &m.Account, &m.Email, &m.Name, &m.Role, &joined, &m.LinkRequired, &m.LogoutPending, &m.SyncState)
			m.Joined = date(joined)
			m.RegistrationSeen = (owner || m.Account == id) && m.SyncState == syncReady && !m.LogoutPending &&
				generation == seen.generation && age >= 0 && age < 15*60 && rev > 0 && seen.revisions[m.Account] == rev
			if !owner && m.Account != id {
				m.SyncState, m.LinkRequired, m.LogoutPending = "", false, false
			}
			list = append(list, m)
		},
			`SELECT m.rev,(SELECT generation FROM companies WHERE slug=m.company),a.id,a.email,a.name,m.role,m.joined,
    EXISTS(SELECT 1 FROM deliveries d WHERE d.company=m.company AND d.account=m.account AND d.kind='member' AND d.link_required=1),
    EXISTS(SELECT 1 FROM deliveries d WHERE d.company=m.company AND d.account=m.account AND d.kind='logout'),
    `+memberSyncSQL+`
   FROM memberships m JOIN accounts a ON a.id=m.account WHERE m.company=? AND m.state='active' ORDER BY a.email`, slug)
	})
	return list, owner
}
func (s *site) changeMember(slug, actor, target, next string) {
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
			exec(tx, `UPDATE memberships SET rev=rev+1,state='removed' WHERE company=? AND account=?`, slug, target)
		} else {
			exec(tx, `UPDATE memberships SET rev=rev+1,role=? WHERE company=? AND account=?`, next, slug, target)
		}
		s.queueMember(tx, slug, target)
	})
	s.kick()
}
func (s *site) makeInvite(slug, actor, email, r string) newInvite {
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
func (s *site) insertInvite(tx *sql.Tx, slug, actor, email, r string) newInvite {
	id := secret(16)
	code := s.inviteCode(id, email)
	expires := s.unix() + 7*86400
	exec(tx, `INSERT INTO invites(id,code_hash,company,inviter,email,role,expires_at) VALUES(?,?,?,?,?,?,?)`, id, hash(code), slug, actor, email, r, expires)
	s.queueEvent(tx, slug, id, "invite.created")
	if email != "" {
		exec(tx, `INSERT INTO mail_receipts VALUES(?, '', 'queued', ?)`, "invite:"+id, expires)
	}
	result := newInvite{Role: r, ID: id, Code: code, URL: s.issuer + "/invites/" + code, Expires: date(expires), Slug: slug, Delivery: "Convite por link. Nenhum e-mail solicitado."}
	if email != "" {
		result.Delivery = mailLabel("queued", 0)
	}
	return result
}
func (s *site) invites(slug, actor string) []invite {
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
func (s *site) acceptInvite(a account, code string) string {
	return s.admitInvite(a, `code_hash=?`, hash(code))
}

// acceptInviteID accepts an invitation addressed to the verified email of the
// signed-in account without the link. Link-only invitations (empty email) are
// never selectable here: they still require their code.
func (s *site) acceptInviteID(a account, id string) string {
	if a.Email == "" {
		fail(400, "invite_invalid", "Invite is invalid or expired")
	}
	return s.admitInvite(a, `id=? AND email<>'' AND email=?`, id, a.Email)
}

// admitInvite revalidates state, expiration, recipient, company and inviter in
// the same write transaction that consumes the invitation.
func (s *site) admitInvite(a account, where string, args ...any) string {
	var slug string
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
		s.queueEvent(tx, slug, id, "invite.accepted")
		if role(tx, slug, inviter) != "owner" {
			fail(400, "invite_invalid", "Invite is invalid or expired")
		}
		if exec(tx, `INSERT INTO memberships VALUES(?,?,?,?,1,'active') ON CONFLICT(company,account) DO UPDATE SET role=excluded.role,joined=excluded.joined,rev=memberships.rev+1,state='active' WHERE memberships.state='removed'`, slug, a.ID, r, now) > 0 {
			s.queueMember(tx, slug, a.ID)
		}
	})
	s.kick()
	return slug
}
func (s *site) exchange(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	var in struct {
		Hash string `json:"credential_hash"`
	}
	decode(r, &in)
	b, err := hex.DecodeString(in.Hash)
	if err != nil || len(b) != 32 || strings.ToLower(in.Hash) != in.Hash {
		fail(400, "invalid_request", "credential_hash must be lowercase hex SHA-256")
	}
	var assertion string
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		// Revalidate in the transaction: a concurrent logout may already have
		// revoked this bearer, which must not sign with the new generation.
		p := s.bearerFrom(tx, r)
		var revision, generation int64
		if !active(tx, slug) || !scan(tx.QueryRow(`SELECT rev FROM memberships WHERE company=? AND account=? AND state='active'`, slug, p.ID), &revision) {
			fail(403, "not_a_member", "An active membership is required")
		}
		scan(tx.QueryRow(`SELECT generation FROM account_sessions WHERE account=?`, p.ID), &generation)
		now := s.unix()
		assertion = s.jwt("megamind-exchange+jwt", map[string]any{"iss": s.issuer, "sub": p.ID, "aud": "hub:" + slug, "azp": appClient, "purpose": "device_exchange", "membership_rev": revision, "session_generation": generation, "jti": secret(16), "cnf": map[string]string{"credential_hash": in.Hash}, "iat": now, "exp": now + 120})
	})
	respond(w, 200, map[string]string{"assertion": assertion})
}
