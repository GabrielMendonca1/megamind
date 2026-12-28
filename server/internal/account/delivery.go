package account

import (
	"cmp"
	"crypto/hmac"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// LoadMailHook reads the signing secret of Resend's delivery events.
func LoadMailHook(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	v, err := readSecretFile(path)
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

// send hands one message to the transport. ref names it: the same key on every
// try, also after a restart. It answers the state of its receipt and the hash
// of the provider's ID, to find it when the provider tells of the delivery.
func (s *Server) send(ref string, tries int, to, subject, body string) (state, messageHash string, err error) {
	var id string
	if m, ok := s.Mail.(idempotentMailer); ok {
		id, err = m.sendKeyed(to, subject, body, hash(ref)[:32], tries)
	} else {
		err = s.Mail.Send(to, subject, body)
	}
	if err != nil {
		return "failed", "", err
	}
	if safeID(id) != "unknown" {
		messageHash = hash(id)
	}
	if sandboxMailer(s.Mail) {
		return "sandbox", messageHash, nil
	}
	return "accepted", messageHash, nil
}

// Only provider-signed events can advance beyond 'accepted'. The provider can
// notify before the HTTP send completes, so keep events separate from receipts.
// Used for login codes: the person waits for the result, nothing is retried
// in the background and a failure is reported in the same request.
func (s *Server) sendTracked(ref string, expires int64, to, subject, body string) error {
	state, messageHash, err := s.send(ref, 3, to, subject, body)
	s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT OR REPLACE INTO mail_receipts(ref,message_hash,state,expires_at) VALUES(?,?,?,?)`, ref, messageHash, state, expires)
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
var mailStates = map[string]string{
	"cancelled": "Envio cancelado.",
	"queued":    "Convite na fila de envio.",
	"sending":   "Enviando ao serviço de e-mail.",
	"retrying":  "Falha temporária no envio. Nova tentativa automática agendada.",
	"sandbox":   "Modo de teste: o e-mail fica retido no serviço de captura local.",
	"accepted":  "Envio aceito pelo serviço de e-mail. Entrega não confirmada.",
	"rejected":  "O serviço de e-mail recusou o envio. Confira o endereço.",
	"gave_up":   "Envio não concluído após várias tentativas automáticas.",
	"uncertain": "Não foi possível confirmar se o e-mail saiu. Confira com o destinatário antes de reenviar.",
	"failed":    "Não foi possível confirmar o envio.",
}

// mailPhases are what the provider tells later, and says more than the receipt.
var mailPhases = map[int]string{
	1: "Entrega atrasada. Aguarde antes de reenviar.",
	2: "Entregue ao servidor do destinatário.",
	3: "O provedor informou falha na entrega. Confira o endereço.",
}

func mailLabel(state string, phase int) string {
	return cmp.Or(mailPhases[phase], mailStates[state], "Sem confirmação de envio.")
}
func (s *Server) deliveryLabel(ref string) string {
	var state string
	var phase int
	scan(s.readDB.QueryRow(`SELECT r.state,coalesce(e.phase,0) FROM mail_receipts r LEFT JOIN mail_events e ON e.message_hash=r.message_hash WHERE r.ref=? AND r.expires_at>?`, ref, s.unix()), &state, &phase)
	return mailLabel(state, phase)
}

func (s *Server) receiveMailEvent(w http.ResponseWriter, r *http.Request) {
	defer admit(s.webhookSlots)()
	now := s.unix()
	stamp, id := r.Header.Get("svix-timestamp"), r.Header.Get("svix-id")
	ts, err := strconv.ParseInt(stamp, 10, 64)
	if len(s.MailHookKey) == 0 || id == "" || len(id) > 256 || err != nil || ts < now-300 || ts > now+300 {
		forbidden()
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(400, "invalid_webhook", "Invalid body")
	}
	expected := mac(s.MailHookKey, id+"."+stamp+"."+string(body))
	if !slices.ContainsFunc(strings.Fields(r.Header.Get("svix-signature")), func(sig string) bool {
		v, ok := strings.CutPrefix(sig, "v1,")
		got, err := base64.StdEncoding.DecodeString(v)
		return ok && err == nil && hmac.Equal(got, expected)
	}) {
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
	messageHash := hash(event.Data.ID)
	// Deduplicate retries and ignore late, lower-priority delivery transitions.
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		exec(tx, `INSERT INTO mail_events VALUES(?,?,?) ON CONFLICT(message_hash) DO UPDATE SET phase=excluded.phase WHERE excluded.phase>mail_events.phase`, messageHash, phase, now+7*86400)
		s.queueMailEvent(tx, messageHash)
	})
	s.kick()
	w.WriteHeader(204)
}

// Derive a 128-bit single-use capability from the random invitation ID and
// recipient. This lets the worker resume after restart without persisting the
// link or a reversible secret in SQLite. Existing links still verify by hash.
func (s *Server) inviteCode(id, email string) string {
	return raw64.EncodeToString(mac(s.derive("megamind-invite-subkey-v1"), s.URL+"\n"+id+"\n"+email)[:16])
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
	sendKeyed(to, subject, body, key string, tries int) (string, error)
}

const (
	inviteMailAttempts = 8
	inviteMailLease    = 300       // seconds a claim is held before it is considered stale
	idempotencyWindow  = 23 * 3600 // stay inside the provider's 24-hour key retention
	inviteRetryCap     = 3600
)

func inviteRetryDelay(attempt int) int64 {
	if attempt >= 8 { // the eighth delay would already exceed one hour
		return inviteRetryCap
	}
	return int64(30) << (attempt - 1)
}

// deliverInvite sends one invitation email at most once per provider key.
// Retries are durable (mail_outbox), bounded, and stop as soon as the
// invitation is revoked, used, expired or its inviter is no longer an owner.
// A retry is only made when the previous attempt certainly did not hand the
// message over, or when the transport deduplicates by key within its window.
func (s *Server) deliverInvite(id string) {
	ref := "invite:" + id
	now := s.unix()
	_, keyed := s.Mail.(idempotentMailer)
	transport := "unkeyed"
	if keyed {
		transport = "keyed"
	}
	var email, digest, code string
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
		code = s.inviteCode(id, email)
		switch {
		case !eligible && maybeSent:
			finish("uncertain", "invalidated")
		case !eligible:
			finish("cancelled", "invalidated")
		case hash(code) != digest:
			finish("failed", "code_mismatch")
		case maybeSent && !(keyed && previous == "keyed" && first.Valid && now-first.Int64 < idempotencyWindow):
			finish("uncertain", "not_idempotent")
		case attempts >= inviteMailAttempts: // it stopped in the middle of the last one
			finish("uncertain", "exhausted")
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
	link := s.URL + "/invites/" + code
	subject, body := "Megamind invitation", "Abra o convite para entrar no Megamind: "+link+"\r\nEntre com este e-mail até "+date(expires)+". Não compartilhe o link.\r\n"
	sent, messageHash, err := s.send(ref, 1, email, subject, body)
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
			exec(tx, `UPDATE mail_receipts SET message_hash=? WHERE ref=?`, messageHash, ref)
			s.queueMailEvent(tx, messageHash)
			set(sent, "accepted", true, now)
			return
		}
		outcome := mailOutcome(err)
		switch {
		case outcome == sendPermanent:
			set("rejected", outcome.String(), false, now)
		case outcome == sendUncertain, outcome == sendAmbiguous && !keyed:
			set("uncertain", outcome.String(), true, now)
		case attempt >= inviteMailAttempts:
			// Earlier ambiguous attempts were idempotent retries of the same key;
			// keep reporting them truthfully.
			if outcome == sendAmbiguous || count(tx, `SELECT maybe_sent FROM mail_outbox WHERE ref=?`, ref) == 1 {
				set("uncertain", "exhausted", true, now)
			} else {
				set("gave_up", "exhausted", false, now)
			}
		default:
			set("retrying", outcome.String(), outcome == sendAmbiguous, now+inviteRetryDelay(attempt))
		}
	})
}
