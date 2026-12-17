package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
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
// Used for login codes: the person waits for the result, nothing is retried
// in the background and a failure is reported in the same request.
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
	}
	if err == nil && sandboxMailer(s.mail) {
		state = "sandbox"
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

// Receipt states. Only 'accepted' (and 'sandbox') follow an explicit provider
// acceptance; delivery itself is only ever shown from a verified webhook phase.
//
//	queued    created, not attempted yet
//	sending   claimed by the worker (a lease; stale after a crash)
//	retrying  the last attempt certainly did not hand the message over; retry scheduled
//	accepted  the provider/relay accepted the message
//	sandbox   accepted by a local capture service (Mailpit and similar)
//	rejected  the provider refused this message permanently
//	gave_up   transient failures exhausted the bounded retry budget
//	uncertain the message may have left; retrying could duplicate it
//	cancelled the invitation stopped being valid before any send
//	failed    login code send failed (reported in the request) or internal mismatch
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
	case "sending":
		return "Enviando ao serviço de e-mail."
	case "retrying":
		return "Falha temporária no envio. Nova tentativa automática agendada."
	case "sandbox":
		return "Modo de teste: o e-mail fica retido no serviço de captura local."
	case "accepted":
		return "Envio aceito pelo serviço de e-mail. Entrega não confirmada."
	case "rejected":
		return "O serviço de e-mail recusou o envio. Confira o endereço."
	case "gave_up":
		return "Envio não concluído após várias tentativas automáticas."
	case "uncertain":
		return "Não foi possível confirmar se o e-mail saiu. Confira com o destinatário antes de reenviar."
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

// Outcome of one transport attempt, as far as the sender can know it.
type sendOutcome int

const (
	sendTransient sendOutcome = iota // certainly not handed over; safe to retry
	sendAmbiguous                    // may have been accepted (lost reply, timeout)
	sendPermanent                    // refused for this message; never retry
	sendUncertain                    // provider signals an earlier copy may exist; stop
)

func (o sendOutcome) String() string {
	return [...]string{"transient", "ambiguous", "permanent", "uncertain"}[o]
}

// Unclassified errors are treated as ambiguous: never guess "not sent".
func mailOutcome(err error) sendOutcome {
	var c interface{ outcome() sendOutcome }
	if errors.As(err, &c) {
		return c.outcome()
	}
	return sendAmbiguous
}

// idempotentMailer deduplicates by key on the provider side (Resend keeps keys
// for 24 hours). Plain SMTP has no such mechanism: once the final reply to
// DATA is lost, nobody can tell whether the relay accepted the message.
type idempotentMailer interface {
	sendOnce(to, subject, body, key string) (string, error)
}

const (
	inviteMailAttempts = 8
	inviteMailLease    = 300       // seconds a claim is held before it is considered stale
	idempotencyWindow  = 23 * 3600 // stay inside the provider's 24-hour key retention
	inviteRetryCap     = 3600
)

func inviteRetryDelay(attempt int) int64 {
	d := int64(30) << (attempt - 1)
	if attempt > 8 || d > inviteRetryCap {
		return inviteRetryCap
	}
	return d
}

// deliverInvite sends one invitation email at most once per provider key.
// Retries are durable (mail_outbox), bounded, and stop as soon as the
// invitation is revoked, used, expired or its inviter is no longer an owner.
// A retry is only made when the previous attempt certainly did not hand the
// message over, or when the transport deduplicates by key within its window.
func (s *site) deliverInvite(id string) {
	ref := "invite:" + id
	now := s.unix()
	_, keyed := s.mail.(idempotentMailer)
	transport := "unkeyed"
	if keyed {
		transport = "keyed"
	}
	var email, digest string
	var expires int64
	attempt := 0
	s.write(func(tx *sql.Tx) {
		var state, previous string
		var attempts int
		var due int64
		var first sql.NullInt64
		var maybeSent bool
		if !scan(tx.QueryRow(`SELECT r.state,coalesce(o.attempts,0),coalesce(o.due,0),o.first_try,coalesce(o.transport,''),coalesce(o.maybe_sent,0)
 FROM mail_receipts r LEFT JOIN mail_outbox o ON o.ref=r.ref WHERE r.ref=? AND r.expires_at>?`, ref, now), &state, &attempts, &due, &first, &previous, &maybeSent) {
			return
		}
		if (state != "queued" && state != "retrying" && state != "sending") || due > now {
			return
		}
		if state == "sending" {
			// A claim outlived its lease: the process stopped mid-send.
			maybeSent = true
		}
		finish := func(final, reason string) {
			exec(tx, `UPDATE mail_receipts SET state=? WHERE ref=?`, final, ref)
			exec(tx, `INSERT INTO mail_outbox(ref,attempts,due,transport,maybe_sent,reason,expires_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(ref) DO UPDATE SET maybe_sent=excluded.maybe_sent,reason=excluded.reason`, ref, attempts, now, previous, maybeSent, reason, now+86400)
			log.Printf("invite mail: %s -> %s (%s)", hash(ref)[:12], final, reason)
		}
		eligible := scan(tx.QueryRow(`SELECT i.email,i.code_hash,i.expires_at FROM invites i
 JOIN companies c ON c.slug=i.company JOIN memberships m ON m.company=c.slug AND m.account=i.inviter
 WHERE i.id=? AND i.revoked=0 AND i.used_at IS NULL AND i.expires_at>?
 AND c.state='active' AND m.state='active' AND m.role='owner'`, id, now), &email, &digest, &expires)
		switch {
		case !eligible && maybeSent:
			finish("uncertain", "invalidated")
		case !eligible:
			finish("cancelled", "invalidated")
		case hash(s.inviteCode(id, email)) != digest:
			finish("failed", "code_mismatch")
		case maybeSent && !(keyed && previous == "keyed" && first.Valid && now-first.Int64 < idempotencyWindow):
			finish("uncertain", "not_idempotent")
		case attempts >= inviteMailAttempts && maybeSent:
			finish("uncertain", "exhausted")
		case attempts >= inviteMailAttempts:
			finish("gave_up", "exhausted")
		default:
			attempt = attempts + 1
			exec(tx, `UPDATE mail_receipts SET state='sending' WHERE ref=?`, ref)
			exec(tx, `INSERT INTO mail_outbox(ref,attempts,due,transport,first_try,maybe_sent,expires_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(ref) DO UPDATE SET attempts=excluded.attempts,due=excluded.due,transport=excluded.transport,
 first_try=coalesce(mail_outbox.first_try,excluded.first_try),maybe_sent=excluded.maybe_sent,expires_at=excluded.expires_at`,
				ref, attempt, now+inviteMailLease, transport, now, maybeSent, expires)
		}
	})
	if attempt == 0 {
		return
	}
	link := s.issuer + "/invites/" + s.inviteCode(id, email)
	subject, body := "Megamind invitation", "Abra o convite para entrar no Megamind: "+link+"\r\nEntre com este e-mail até "+date(expires)+". Não compartilhe o link.\r\n"
	var messageID string
	var err error
	if m, ok := s.mail.(idempotentMailer); ok {
		// The same key on every attempt, including after restart.
		messageID, err = m.sendOnce(email, subject, body, hash(ref)[:32])
	} else {
		err = s.mail.Send(email, subject, body)
	}
	now = s.unix()
	s.write(func(tx *sql.Tx) {
		// Only the holder of this exact claim may record its outcome.
		if count(tx, `SELECT count(*) FROM mail_receipts r JOIN mail_outbox o ON o.ref=r.ref WHERE r.ref=? AND r.state='sending' AND o.attempts=?`, ref, attempt) == 0 {
			return
		}
		set := func(state, reason string, maybeSent bool, due int64) {
			exec(tx, `UPDATE mail_receipts SET state=? WHERE ref=?`, state, ref)
			exec(tx, `UPDATE mail_outbox SET due=?,reason=?,maybe_sent=maybe_sent OR ? WHERE ref=?`, due, reason, maybeSent, ref)
			log.Printf("invite mail: %s attempt %d -> %s (%s)", hash(ref)[:12], attempt, state, reason)
		}
		if err == nil {
			state := "accepted"
			if sandboxMailer(s.mail) {
				state = "sandbox"
			}
			messageHash := ""
			if safeID(messageID) != "unknown" {
				messageHash = hash(messageID)
			}
			exec(tx, `UPDATE mail_receipts SET message_hash=? WHERE ref=?`, messageHash, ref)
			set(state, "accepted", true, now)
			s.queueMailEvent(tx, messageHash)
			return
		}
		outcome := mailOutcome(err)
		switch {
		case outcome == sendPermanent:
			set("rejected", outcome.String(), false, now)
		case outcome == sendUncertain, outcome == sendAmbiguous && !keyed:
			set("uncertain", outcome.String(), true, now)
		case attempt >= inviteMailAttempts && outcome == sendAmbiguous:
			set("uncertain", "exhausted", true, now)
		case attempt >= inviteMailAttempts:
			// Earlier ambiguous attempts were idempotent retries of the same key;
			// keep reporting them truthfully.
			var earlier bool
			scan(tx.QueryRow(`SELECT maybe_sent FROM mail_outbox WHERE ref=?`, ref), &earlier)
			if earlier {
				set("uncertain", "exhausted", false, now)
			} else {
				set("gave_up", "exhausted", false, now)
			}
		default:
			set("retrying", outcome.String(), outcome == sendAmbiguous, now+inviteRetryDelay(attempt))
		}
	})
}
