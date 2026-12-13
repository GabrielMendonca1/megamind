package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

func loadMailHook(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	v, err := readSecretFile("RESEND_WEBHOOK_SECRET_FILE", path)
	if err != nil {
		return nil, err
	}
	encoded, ok := strings.CutPrefix(v, "whsec_")
	key, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || len(key) < 16 {
		return nil, errors.New("invalid Resend webhook signing secret")
	}
	return key, nil
}

// Only provider-signed events can advance beyond 'accepted'. The provider can
// notify before the HTTP send completes, so keep events separate from receipts.
func (s *site) sendTracked(ref string, expires int64, to, subject, body string) error {
	var err error
	var messageHash string
	state := "accepted"
	if m, ok := s.mail.(resendMailer); ok {
		var id string
		id, err = m.sendWithID(to, subject, body, hash(ref)[:32])
		if err == nil && safeID(id) != "unknown" {
			messageHash = hash(id)
		}
	} else {
		err = s.mail.Send(to, subject, body)
		if m, ok := s.mail.(smtpMailer); ok && strings.EqualFold(m.host, "mailpit") {
			state = "sandbox"
		}
	}
	if err != nil {
		state = "failed"
	}
	s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT OR REPLACE INTO mail_receipts(ref,message_hash,state,expires_at) VALUES(?,?,?,?)`, ref, messageHash, state, expires)
		s.queueMailEvent(tx, messageHash)
	})
	return err
}

func mailLabel(state string, phase int) string {
	switch phase {
	case 3:
		return "O provedor informou falha na entrega. Confira o endereço."
	case 2:
		return "Entregue ao servidor do destinatário."
	case 1:
		return "Entrega atrasada. Aguarde antes de reenviar."
	}
	switch state {
	case "cancelled":
		return "Envio cancelado."
	case "queued":
		return "Convite na fila de envio."
	case "sandbox":
		return "Modo de teste: o e-mail não sai do Mailpit."
	case "accepted":
		return "Envio aceito pelo serviço de e-mail. Entrega não confirmada."
	case "failed":
		return "Não foi possível confirmar o envio."
	}
	return "Sem confirmação de envio."
}
func (s *site) deliveryLabel(ref string) string {
	var state string
	var phase int
	scan(s.readDB.QueryRow(`SELECT r.state,coalesce(e.phase,0) FROM mail_receipts r LEFT JOIN mail_events e ON e.message_hash=r.message_hash WHERE r.ref=? AND r.expires_at>?`, ref, s.unix()), &state, &phase)
	return mailLabel(state, phase)
}

func (s *site) receiveMailEvent(w http.ResponseWriter, r *http.Request) {
	defer admit(s.webhookSlots)()
	now := s.unix()
	stamp, id := r.Header.Get("svix-timestamp"), r.Header.Get("svix-id")
	ts, err := strconv.ParseInt(stamp, 10, 64)
	if len(s.mailHookKey) == 0 || id == "" || len(id) > 256 || err != nil || ts < now-300 || ts > now+300 {
		forbidden()
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(400, "invalid_webhook", "Invalid body")
	}
	mac := hmac.New(sha256.New, s.mailHookKey)
	io.WriteString(mac, id+"."+stamp+".")
	mac.Write(body)
	expected := mac.Sum(nil)
	valid := false
	for _, sig := range strings.Fields(r.Header.Get("svix-signature")) {
		if v, ok := strings.CutPrefix(sig, "v1,"); ok {
			got, err := base64.StdEncoding.DecodeString(v)
			if err == nil && hmac.Equal(got, expected) {
				valid = true
				break
			}
		}
	}
	if !valid {
		forbidden()
	}
	var event struct {
		Type string `json:"type"`
		Data struct {
			ID string `json:"email_id"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &event) != nil {
		fail(400, "invalid_webhook", "Invalid event")
	}
	phase := 0
	switch event.Type {
	case "email.delivery_delayed":
		phase = 1
	case "email.delivered":
		phase = 2
	case "email.failed", "email.bounced", "email.suppressed":
		phase = 3
	default:
		w.WriteHeader(204)
		return
	}
	if safeID(event.Data.ID) == "unknown" {
		fail(400, "invalid_webhook", "Invalid message ID")
	}
	// Deduplicate retries and ignore late, lower-priority delivery transitions.
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		exec(tx, `INSERT INTO mail_events VALUES(?,?,?) ON CONFLICT(message_hash) DO UPDATE SET phase=excluded.phase WHERE excluded.phase>mail_events.phase`, hash(event.Data.ID), phase, now+7*86400)
		s.queueMailEvent(tx, hash(event.Data.ID))
	})
	if s.events != nil {
		s.kick()
	}
	w.WriteHeader(204)
}

type inviteProgress struct{ Email, Role, State string }

func (s *site) recentInvites(slug, actor string) (out []inviteProgress) {
	s.read(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		rows(tx, func(r *sql.Rows) {
			var item inviteProgress
			var state string
			var phase int
			var expires int64
			var used bool
			scan(r, &item.Email, &item.Role, &expires, &used, &state, &phase)
			switch {
			case used:
				item.State = "Aceito"
			case expires <= s.unix():
				item.State = "Expirado"
			case item.Email == "":
				item.State = "Aguardando aceite por link"
			default:
				item.State = mailLabel(state, phase) + " Aguardando aceite."
			}
			out = append(out, item)
		}, `SELECT i.email,i.role,i.expires_at,i.used_at IS NOT NULL,coalesce(r.state,''),coalesce(e.phase,0)
 FROM invites i LEFT JOIN mail_receipts r ON r.ref='invite:'||i.id LEFT JOIN mail_events e ON e.message_hash=r.message_hash
 WHERE i.company=? AND i.revoked=0 ORDER BY i.expires_at DESC,i.id DESC LIMIT 20`, slug)
	})
	return
}

// Derive a 128-bit single-use capability from the random invitation ID and
// recipient. This lets the worker resume after restart without persisting the
// link or a reversible secret in SQLite. Existing links still verify by hash.
func (s *site) inviteCode(id, email string) string {
	key := sha256.Sum256(append([]byte("megamind-invite-subkey-v1\x00"), s.syncKey.Seed()...))
	h := hmac.New(sha256.New, key[:])
	io.WriteString(h, s.issuer+"\n"+id+"\n"+email)
	return raw64.EncodeToString(h.Sum(nil)[:16])
}

func (s *site) deliverInvite(id string) {
	ref := "invite:" + id
	var email, digest string
	var expires int64
	if !scan(s.readDB.QueryRow(`SELECT i.email,i.code_hash,i.expires_at FROM invites i
 JOIN mail_receipts r ON r.ref='invite:'||i.id JOIN companies c ON c.slug=i.company
 JOIN memberships m ON m.company=c.slug AND m.account=i.inviter
 WHERE i.id=? AND r.state='queued' AND i.revoked=0 AND i.used_at IS NULL AND i.expires_at>?
 AND c.state='active' AND m.state='active' AND m.role='owner'`, id, s.unix()), &email, &digest, &expires) {
		s.write(func(tx *sql.Tx) {
			exec(tx, `UPDATE mail_receipts SET state='cancelled' WHERE ref=? AND state='queued'`, ref)
		})
		return
	}
	code := s.inviteCode(id, email)
	if hash(code) != digest {
		s.write(func(tx *sql.Tx) {
			exec(tx, `UPDATE mail_receipts SET state='failed' WHERE ref=? AND state='queued'`, ref)
		})
		return
	}
	link := s.issuer + "/invites/" + code
	// Provider retries use the same idempotency key, including after restart.
	_ = s.sendTracked(ref, expires, email, "Megamind invitation", "Abra o convite para entrar no Megamind: "+link+"\r\nEntre com este e-mail até "+date(expires)+". Não compartilhe o link.\r\n")
}
