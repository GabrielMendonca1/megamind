package main

import (
	"database/sql"
)

// Invitation cycle for people in the browser: the private list of pending
// invitations for the verified email of the session, the state of a link
// for the signed-in account and the owner's revoke/reissue actions.
//
// Privacy rules kept here:
//   - only invitations addressed to the session's verified email are listed;
//     link-only invitations (empty email) are never listed nor accepted by ID;
//   - no code is stored, derived or rendered for the recipient's list;
//   - a company name is only shown for a link to its active members or to the
//     invitation's own recipient while the invitation is valid.

// Existing databases may contain invitations with conflicting permissions.
// Reject the operation before mutating either invitation. Include temporarily
// ineligible inviters: their old links could otherwise revive on reinstatement.
func requireInviteRole(q queryer, slug, email, role string, now int64) {
	if email == "" {
		if role == "owner" {
			fail(400, "owner_email_required", "Administrator invitations require an email address")
		}
		return
	}
	if count(q, `SELECT count(*) FROM invites WHERE company=? AND email=? AND role<>? AND revoked=0 AND used_at IS NULL AND expires_at>?`, slug, email, role, now) > 0 {
		fail(409, "invite_role_conflict", "Resolve conflicting invitation roles first")
	}
}

type pendingInvite struct {
	ID, Slug, Name, Role, Expires string
}

// pendingInvites lists valid invitations for a's verified email, one per
// company (the most recent), skipping companies a already belongs to.
func (s *site) pendingInvites(a account) []pendingInvite {
	out := []pendingInvite{}
	if a.ID == "" || a.Email == "" {
		return out
	}
	seen := map[string]bool{}
	rows(s.readDB, func(r *sql.Rows) {
		var p pendingInvite
		var expires int64
		scan(r, &p.ID, &p.Slug, &p.Name, &p.Role, &expires)
		if seen[p.Slug] {
			return
		}
		seen[p.Slug] = true
		if p.Slug == "lumen" {
			p.Name = "Personal"
		}
		p.Expires = date(expires)
		out = append(out, p)
	}, `SELECT i.id,i.company,c.name,i.role,i.expires_at FROM invites i
 JOIN companies c ON c.slug=i.company AND c.state='active'
 JOIN memberships o ON o.company=i.company AND o.account=i.inviter AND o.state='active' AND o.role='owner'
 WHERE i.email<>'' AND i.email=? AND i.used_at IS NULL AND i.revoked=0 AND i.expires_at>?
 AND NOT EXISTS(SELECT 1 FROM memberships m WHERE m.company=i.company AND m.account=? AND m.state='active')
 ORDER BY c.name,i.company,i.expires_at DESC,i.rowid DESC`, a.Email, s.unix(), a.ID)
	return out
}

type inviteLink struct {
	Slug, Name, Email, Role, Expires string
	Valid, Member                    bool
}

// inviteByCode resolves a link for the signed-in account. Member is true when
// the account already belongs to the (active) company, whatever the state of
// the invitation; callers must not show Name to anybody else unless Valid.
func (s *site) inviteByCode(a account, code string) (l inviteLink, found bool) {
	var expires int64
	found = scan(s.readDB.QueryRow(`SELECT i.company,c.name,i.email,i.role,i.expires_at,
 i.used_at IS NULL AND i.revoked=0 AND i.expires_at>? AND c.state='active'
  AND EXISTS(SELECT 1 FROM memberships o WHERE o.company=i.company AND o.account=i.inviter AND o.state='active' AND o.role='owner'),
 c.state='active' AND EXISTS(SELECT 1 FROM memberships m WHERE m.company=i.company AND m.account=? AND m.state='active')
 FROM invites i JOIN companies c ON c.slug=i.company WHERE i.code_hash=?`, s.unix(), a.ID, hash(code)), &l.Slug, &l.Name, &l.Email, &l.Role, &expires, &l.Valid, &l.Member)
	if !found {
		return inviteLink{}, false
	}
	if l.Email == "" && l.Role == "owner" {
		l.Valid = false
	}
	if l.Slug == "lumen" {
		l.Name = "Personal"
	}
	l.Expires = date(expires)
	return l, true
}

type inviteRow struct {
	ID, Email, Role, State, Expires string
	Pending, CanRevoke, CanReissue  bool
}

// inviteHistory is the owner's view of recent invitations, including revoked
// ones, with the actions that are safe for each state. It never returns codes.
func (s *site) inviteHistory(slug, actor string) (out []inviteRow) {
	s.read(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		now := s.unix()
		rows(tx, func(r *sql.Rows) {
			var item inviteRow
			var state string
			var phase int
			var expires int64
			var used, revoked bool
			var currentAccess string
			scan(r, &item.ID, &item.Email, &item.Role, &expires, &used, &revoked, &state, &phase, &currentAccess)
			member := currentAccess != ""
			item.Expires = date(expires)
			switch {
			case used:
				// This describes the addressed account's current membership,
				// never infers a recipient for a link or grants access by email.
				switch currentAccess {
				case syncLinkRequired:
					item.State = "Aceito · acesso pendente: revisar vínculo"
				case syncPending:
					item.State = "Aceito · aguardando confirmação da equipe"
				case syncFailed:
					item.State = "Aceito · acesso ainda não confirmado pela equipe"
				case syncReady:
					item.State = "Aceito · acesso confirmado pela equipe"
				default:
					item.State = "Aceito · confira o acesso atual na lista de pessoas"
				}
			case revoked:
				item.State = "Revogado"
				// A revoked link-only invite cannot be told apart from one
				// already replaced; create a new link instead.
				item.CanReissue = item.Email != "" && !member
			case member:
				item.State = "Destinatário já participa da organização"
				item.CanRevoke = expires > now
			case item.Email == "" && item.Role == "owner":
				item.State = "Convite de administrador sem e-mail desativado. Revogue e convide pelo e-mail."
				item.CanRevoke = true
			case expires <= now:
				item.State = "Expirado"
				item.CanReissue = true
			case item.Email == "":
				item.State = "Aguardando aceite por link"
				item.Pending, item.CanRevoke, item.CanReissue = true, true, true
			default:
				item.State = mailLabel(state, phase) + " Aguardando aceite."
				item.Pending, item.CanRevoke, item.CanReissue = true, true, true
			}
			out = append(out, item)
		}, `SELECT i.id,i.email,i.role,i.expires_at,i.used_at IS NOT NULL,i.revoked<>0,coalesce(r.state,''),coalesce(e.phase,0),
 coalesce((SELECT `+memberSyncSQL+` FROM memberships m JOIN accounts a ON a.id=m.account
 WHERE i.email<>'' AND m.company=i.company AND m.state='active' AND a.email=i.email),'')
 FROM invites i LEFT JOIN mail_receipts r ON r.ref='invite:'||i.id LEFT JOIN mail_events e ON e.message_hash=r.message_hash
 WHERE i.company=? ORDER BY i.expires_at DESC,i.id DESC LIMIT 20`, slug)
	})
	return
}

// revokeInvite is idempotent: revoking twice or an already used invitation
// changes nothing. Unknown IDs (or IDs of another company) are not found.
func (s *site) revokeInvite(slug, actor, id string) {
	s.write(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		if count(tx, `SELECT count(*) FROM invites WHERE company=? AND id=?`, slug, id) == 0 {
			notFound()
		}
		exec(tx, `UPDATE invites SET revoked=1 WHERE company=? AND id=? AND used_at IS NULL AND revoked=0`, slug, id)
	})
}

// reissueInvite replaces an invitation that was not accepted with a new one
// for the same recipient and role, in one transaction. Repeating the request
// never leaves two active invitations: for an email, an existing active
// invitation is reused; a link-only invitation can be replaced only once.
// Reused tells the caller no new invitation (or email) was created.
func (s *site) reissueInvite(slug, actor, id string) (result newInvite, reused bool) {
	s.write(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		var email, r string
		var used, revoked bool
		now := s.unix()
		if !scan(tx.QueryRow(`SELECT email,role,used_at IS NOT NULL,revoked<>0 FROM invites WHERE company=? AND id=?`, slug, id), &email, &r, &used, &revoked) {
			notFound()
		}
		if used {
			fail(409, "invite_used", "Invite was already accepted")
		}
		if email == "" && revoked {
			fail(409, "invite_replaced", "Invite was already revoked or replaced")
		}
		if email != "" && count(tx, `SELECT count(*) FROM memberships m JOIN accounts a ON a.id=m.account WHERE m.company=? AND m.state='active' AND a.email=?`, slug, email) > 0 {
			fail(409, "already_member", "Recipient is already a member")
		}
		requireInviteRole(tx, slug, email, r, now)
		exec(tx, `UPDATE invites SET revoked=1 WHERE company=? AND id=? AND revoked=0`, slug, id)
		if email != "" {
			var other, digest string
			var expires int64
			if scan(tx.QueryRow(`SELECT i.id,i.code_hash,i.expires_at FROM invites i
 JOIN memberships o ON o.company=i.company AND o.account=i.inviter AND o.state='active' AND o.role='owner'
 WHERE i.company=? AND i.email=? AND i.role=? AND i.used_at IS NULL AND i.revoked=0 AND i.expires_at>?
 ORDER BY i.expires_at DESC,i.id LIMIT 1`, slug, email, r, now), &other, &digest, &expires) {
				reused = true
				result = newInvite{Role: r, ID: other, Expires: date(expires), Slug: slug, Delivery: "Já existe um convite ativo para este e-mail. Nenhum novo convite ou e-mail foi criado."}
				// Only links derived from the ID can be shown again. Older
				// invitations are stored as a hash and keep working by email.
				if code := s.inviteCode(other, email); hash(code) == digest {
					result.Code, result.URL = code, s.issuer+"/invites/"+code
				}
				return
			}
		}
		result = s.insertInvite(tx, slug, actor, email, r)
	})
	if !reused {
		s.kick()
	}
	return
}
