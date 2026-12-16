package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/smtp"
	"net/textproto"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func env(name, defaultValue string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return defaultValue
}
func pemFile(path, kind string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p, left := pem.Decode(b)
	if p == nil || p.Type != kind || strings.TrimSpace(string(left)) != "" {
		return nil, fmt.Errorf("%s: expected one %s PEM block", path, kind)
	}
	return p.Bytes, nil
}
func privateKey(path string) (ed25519.PrivateKey, error) {
	b, e := pemFile(path, "PRIVATE KEY")
	if e != nil {
		return nil, e
	}
	k, e := x509.ParsePKCS8PrivateKey(b)
	if e != nil {
		return nil, e
	}
	key, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: expected Ed25519", path)
	}
	return key, nil
}
func loadRetired(dir string) ([]retiredKey, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var previous []retiredKey
	for _, entry := range entries {
		filename, ok := strings.CutSuffix(entry.Name(), ".pem")
		if !ok {
			continue
		}
		epoch, e := strconv.ParseInt(filename, 10, 64)
		if e != nil {
			return nil, fmt.Errorf("%s: use <retired-unix-time>.pem", entry.Name())
		}
		b, e := pemFile(filepath.Join(dir, entry.Name()), "PUBLIC KEY")
		if e != nil {
			return nil, e
		}
		k, e := x509.ParsePKIXPublicKey(b)
		if e != nil {
			return nil, e
		}
		key, ok := k.(ed25519.PublicKey)
		if !ok {
			return nil, fmt.Errorf("%s: expected Ed25519 public key", entry.Name())
		}
		previous = append(previous, retiredKey{key, time.Unix(epoch, 0)})
	}
	return previous, nil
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
func configure() (*site, error) {
	issuer := env("CONTROL_ISSUER", "https://localhost")
	if _, err := siteOrigin(issuer); err != nil {
		return nil, fmt.Errorf("CONTROL_ISSUER: %w", err)
	}
	syncKey, err := privateKey(env("CONTROL_SYNC_KEY", "sync.pem"))
	if err != nil {
		return nil, err
	}
	key, err := privateKey(env("CONTROL_OIDC_KEY", "oidc.pem"))
	if err != nil {
		return nil, err
	}
	if key.Equal(syncKey) {
		return nil, errors.New("use separate sync and OIDC keys")
	}
	previous, err := loadRetired(os.Getenv("CONTROL_OIDC_RETIRED_DIR"))
	if err != nil {
		return nil, err
	}
	founders := map[string]bool{}
	for _, e := range strings.Split(os.Getenv("CONTROL_FOUNDERS"), ",") {
		if strings.TrimSpace(e) == "" {
			continue
		}
		n := normalize(e)
		if n == "" {
			return nil, errors.New("invalid CONTROL_FOUNDERS email")
		}
		founders[n] = true
	}
	m, err := loadMailer()
	if err != nil {
		return nil, err
	}
	if err = checkMailPolicy(issuer, m); err != nil {
		return nil, err
	}
	sink, err := loadEventSink()
	if err != nil {
		return nil, err
	}
	hookKey, err := loadMailHook(os.Getenv("RESEND_WEBHOOK_SECRET_FILE"))
	if err != nil {
		return nil, err
	}
	github, err := loadGitHub()
	if err != nil {
		return nil, err
	}
	if err := loadBrokerRedirects(); err != nil {
		return nil, err
	}
	return openSite(env("CONTROL_DB", "control.db"), site{issuer: issuer, key: key, syncKey: syncKey, previous: previous, founders: founders, mail: m, mailHookKey: hookKey, events: sink, github: github})
}
func loadSMTP() (smtpMailer, error) {
	m := smtpMailer{os.Getenv("SMTP_HOST"), env("SMTP_PORT", "587"), normalize(os.Getenv("SMTP_FROM")), os.Getenv("SMTP_USER"), os.Getenv("SMTP_PASSWORD")}
	path := os.Getenv("SMTP_PASSWORD_FILE")
	if path != "" {
		if m.password != "" {
			return m, errors.New("set only SMTP_PASSWORD_FILE or SMTP_PASSWORD")
		}
		password, err := readSecretFile("SMTP_PASSWORD_FILE", path)
		if err != nil {
			return m, err
		}
		m.password = password
	}
	if os.Getenv("CONTROL_REQUIRE_PRODUCTION_SMTP") == "1" {
		host := strings.ToLower(strings.TrimRight(m.host, "."))
		if m.from == "" || m.user == "" || m.password == "" || path == "" || !strings.Contains(host, ".") || strings.HasPrefix(host, "mailpit.") || (m.port != "465" && m.port != "587") {
			return m, errors.New("production requires an authenticated TLS SMTP relay and SMTP_PASSWORD_FILE")
		}
	}
	return m, nil
}

func (s *site) serve() error {
	if m, ok := s.mail.(smtpMailer); ok && (m.host == "" || m.from == "") {
		return errors.New("set SMTP_HOST and SMTP_FROM")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var ln net.Listener
	var err error
	h := s.handler()
	if path := os.Getenv("CONTROL_SOCKET"); path != "" {
		if stat, e := os.Lstat(path); e == nil {
			if stat.Mode()&os.ModeSocket == 0 {
				return errors.New("CONTROL_SOCKET is not a socket")
			}
			c, e := net.DialTimeout("unix", path, time.Second)
			if e == nil {
				c.Close()
				return errors.New("CONTROL_SOCKET is already serving")
			}
			if !errors.Is(e, syscall.ECONNREFUSED) {
				return e
			}
			if e = os.Remove(path); e != nil {
				return e
			}
		} else if !os.IsNotExist(e) {
			return e
		}
		ln, err = net.Listen("unix", path)
		if err == nil {
			if err = os.Chmod(path, 0660); err != nil {
				ln.Close()
				return err
			}
		}
		h = withFrontendIP(h)
	} else {
		ln, err = net.Listen("tcp", env("CONTROL_LISTEN", "127.0.0.1:8080"))
	}
	if err != nil {
		return err
	}
	defer ln.Close()
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); s.worker(ctx) }()
	server := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(ln) }()
	select {
	case err = <-serverDone:
		stop()
	case <-ctx.Done():
	}
	grace, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if e := server.Shutdown(grace); e != nil {
		_ = server.Close()
		err = e
	}
	<-workerDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

const usage = "usage: control serve | control company add <slug> <origin> --founder <email> [--api-prefix <path>] [--name <name>] | control company delete <slug> --founder <email> --force | control company linked <slug> <account> --founder <email>"

func run(args []string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			if e, ok := p.(error); ok {
				err = e
			} else {
				panic(p)
			}
		}
	}()
	if len(args) == 1 && args[0] == "serve" {
		s, e := configure()
		if e != nil {
			return e
		}
		defer s.close()
		return s.serve()
	}
	if len(args) < 3 || (args[0] != "company" && !(args[0] == "hub" && args[1] == "add")) {
		return errors.New(usage)
	}
	action, slug := args[1], args[2]
	rest := args[3:]
	var extra string
	if action == "add" || action == "linked" {
		if len(rest) == 0 {
			return errors.New(usage)
		}
		extra, rest = rest[0], rest[1:]
	}
	f := flag.NewFlagSet(action, flag.ContinueOnError)
	founder := f.String("founder", "", "allowlisted, verified email")
	name := f.String("name", slug, "company display name")
	prefix := f.String("api-prefix", "/api/"+slug, "hub API prefix")
	f.Bool("force", false, "deprecated; acknowledgement is required")
	if err = f.Parse(rest); err != nil {
		return err
	}
	if f.NArg() != 0 || !slugOK(slug) {
		return errors.New(usage)
	}
	s, e := configure()
	if e != nil {
		return e
	}
	defer s.close()
	email := normalize(*founder)
	if !s.founders[email] {
		forbidden()
	}
	a := account{Email: email}
	if !scan(s.readDB.QueryRow(`SELECT id,name FROM accounts WHERE email=?`, email), &a.ID, &a.Name) {
		return errors.New("founder must sign in by email first")
	}
	switch action {
	case "add":
		r := s.register(a, slug, *name, extra, *prefix)
		fmt.Printf("slug=%s job=%s\n", r.Slug, r.Job)
		if r.Secret != "" {
			fmt.Printf("MEGAMIND_DIRECTORY_URL=%s\nMEGAMIND_DIRECTORY_KEY=%s\nMEGAMIND_REGISTRATION_SECRET=%s\n", s.issuer, base64.StdEncoding.EncodeToString(s.syncKey.Public().(ed25519.PublicKey)), r.Secret)
		}
	case "delete":
		return errors.New("initiate deregistration as an owner through the API; completion requires acknowledgement from the old hub")
	case "linked":
		if exec(s.db, `UPDATE deliveries SET due=?,attempts=0 WHERE company=? AND account=? AND kind='member' AND link_required=1 AND due IS NULL`, s.unix(), slug, extra) == 0 {
			return errors.New("no pending link for that membership")
		}
	default:
		return errors.New(usage)
	}
	return nil
}
func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}
