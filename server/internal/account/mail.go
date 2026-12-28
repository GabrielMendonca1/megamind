package account

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"time"
)

func env(name, defaultValue string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return defaultValue
}

type smtpMailer struct{ host, port, from, user, password string }

// smtpError carries only the stage and reply code, never the server text,
// which can echo the recipient.
type smtpError struct {
	stage string
	code  int
	final bool // after the DATA terminator was (possibly) written
}

func (e smtpError) Error() string {
	if e.code != 0 {
		return fmt.Sprintf("smtp: %s: status %d", e.stage, e.code)
	}
	return "smtp: " + e.stage + " failed"
}

// SMTP has no idempotency key. Before the final reply to DATA the relay has
// not taken the message (an interrupted DATA is discarded), so a retry is
// safe. A lost final reply is ambiguous: the relay may have queued it.
func (e smtpError) outcome() sendOutcome {
	switch {
	case e.code >= 500 && (e.stage == "recipient" || e.stage == "data" || e.final):
		return sendPermanent
	case e.code == 0 && e.final:
		return sendAmbiguous
	}
	return sendTransient
}

func smtpFail(stage string, err error, final bool) error {
	var reply *textproto.Error
	if errors.As(err, &reply) {
		return smtpError{stage: stage, code: reply.Code, final: final}
	}
	return smtpError{stage: stage, final: final}
}

func (m smtpMailer) Send(to, subject, body string) error {
	tc := &tls.Config{ServerName: m.host, MinVersion: tls.VersionTLS12}
	dial := net.Dialer{Timeout: 5 * time.Second}
	addr := net.JoinHostPort(m.host, m.port)
	var conn net.Conn
	var e error
	if m.port == "465" {
		conn, e = tls.DialWithDialer(&dial, "tcp", addr, tc)
	} else {
		conn, e = dial.Dial("tcp", addr)
	}
	if e != nil {
		return smtpFail("connect", e, false)
	}
	defer conn.Close()
	if e = conn.SetDeadline(time.Now().Add(10 * time.Second)); e != nil {
		return smtpFail("connect", e, false)
	}
	client, e := smtp.NewClient(conn, m.host)
	if e != nil {
		return smtpFail("connect", e, false)
	}
	defer client.Close()
	if m.port != "465" {
		if e = client.StartTLS(tc); e != nil {
			return smtpFail("tls", e, false)
		}
	}
	if m.user != "" {
		if e = client.Auth(smtp.PlainAuth("", m.user, m.password, m.host)); e != nil {
			return smtpFail("auth", e, false)
		}
	}
	if e = client.Mail(m.from); e != nil {
		return smtpFail("sender", e, false)
	}
	if e = client.Rcpt(to); e != nil {
		return smtpFail("recipient", e, false)
	}
	w, e := client.Data()
	if e != nil {
		return smtpFail("data", e, false)
	}
	if _, e = fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n%s", m.from, to, subject, body); e != nil {
		return smtpFail("data", e, false)
	}
	if e = w.Close(); e != nil {
		return smtpFail("data", e, true)
	}
	// The relay accepted the message; a failed QUIT must not trigger a resend.
	_ = client.Quit()
	return nil
}
func loadSMTP() (smtpMailer, error) {
	m := smtpMailer{os.Getenv("SMTP_HOST"), env("SMTP_PORT", "587"), normalize(os.Getenv("SMTP_FROM")), os.Getenv("SMTP_USER"), os.Getenv("SMTP_PASSWORD")}
	path := os.Getenv("SMTP_PASSWORD_FILE")
	if path != "" {
		if m.password != "" {
			return m, errors.New("set only SMTP_PASSWORD_FILE or SMTP_PASSWORD")
		}
		var err error
		m.password, err = readSecretFile(path)
		if err != nil {
			return m, err
		}
	}
	if m.from == "" {
		return m, errors.New("SMTP_HOST needs SMTP_FROM")
	}
	return m, nil
}
