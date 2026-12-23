package account

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// The optional onboarding webhook: another system learns that an invitation
// of one company was created, delivered or accepted. Set by the operator, never
// from a person's request. No account, e-mail, code or link leaves the server.
type eventHook struct {
	company, endpoint, destination string
	key                            []byte
	client                         *http.Client
}

func LoadEventHook() (*eventHook, error) {
	slug, endpoint, path := os.Getenv("ONBOARDING_HOOK_COMPANY"), os.Getenv("ONBOARDING_HOOK_URL"), os.Getenv("ONBOARDING_HOOK_SECRET_FILE")
	if slug == "" && endpoint == "" && path == "" {
		return nil, nil
	}
	u, err := url.Parse(endpoint)
	if !slugOK(slug) || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Port() != "" && u.Port() != "443") {
		return nil, errors.New("invalid ONBOARDING_HOOK_COMPANY or ONBOARDING_HOOK_URL")
	}
	secret, err := readSecretFile(path)
	if err != nil {
		return nil, err
	}
	if len(secret) < 32 {
		return nil, errors.New("onboarding hook secret must have at least 32 bytes")
	}
	return &eventHook{slug, endpoint, hash(slug + "\n" + endpoint), []byte(secret), publicClient(nil, nil)}, nil
}

func (s *Server) queueEvent(tx *sql.Tx, slug, invitation, kind string) {
	if s.Events == nil || slug != s.Events.company {
		return
	}
	now := s.unix()
	exec(tx, `INSERT INTO onboarding_events(id,destination,company,invitation,kind,created,due,expires_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(destination,invitation,kind) DO NOTHING`, secret(16), s.Events.destination, slug, invitation, kind, now, now, now+7*86400)
}

// queueMailEvent is called on both sides of the race between sending and the
// provider's notice. Login codes never get here.
func (s *Server) queueMailEvent(tx *sql.Tx, messageHash string) {
	if s.Events == nil || messageHash == "" {
		return
	}
	var slug, id string
	var phase int
	if scan(tx.QueryRow(`SELECT i.company,i.id,e.phase FROM mail_events e JOIN mail_receipts r ON r.message_hash=e.message_hash JOIN invites i ON r.ref='invite:'||i.id WHERE e.message_hash=? AND r.message_hash<>''`, messageHash), &slug, &id, &phase) {
		switch phase {
		case 2:
			s.queueEvent(tx, slug, id, "email.delivered")
		case 3:
			s.queueEvent(tx, slug, id, "email.failed")
		}
	}
}

type onboardingEvent struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Company    string `json:"company"`
	Invitation string `json:"invite_id"`
	Created    int64  `json:"created_at"`
}

func (s *Server) dueEvents(ctx context.Context) (out []work) {
	if s.Events == nil {
		return nil
	}
	rows(s.readDB, func(r *sql.Rows) {
		var e onboardingEvent
		var attempts int
		scan(r, &e.ID, &e.Type, &e.Company, &e.Invitation, &e.Created, &attempts)
		out = append(out, work{"event:" + e.ID, func() { s.sendEvent(ctx, e, attempts) }})
	}, `SELECT id,kind,company,invitation,created,attempts FROM onboarding_events WHERE destination=? AND company=? AND due<=? AND expires_at>? ORDER BY due,rowid LIMIT 2`, s.Events.destination, s.Events.company, s.unix(), s.unix())
	return out
}

func (s *Server) sendEvent(ctx context.Context, e onboardingEvent, attempts int) {
	body, err := json.Marshal(e)
	must(err)
	ts := strconv.FormatInt(s.unix(), 10)
	mac := hmac.New(sha256.New, s.Events.key)
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	req, err := http.NewRequestWithContext(ctx, "POST", s.Events.endpoint, strings.NewReader(string(body)))
	must(err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Megamind-Timestamp", ts)
	req.Header.Set("Megamind-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("Idempotency-Key", e.ID)
	res, err := s.Events.client.Do(req)
	status := 0
	if err == nil {
		status = res.StatusCode
		res.Body.Close()
	}
	if ctx.Err() != nil {
		return
	}
	state := "failed"
	var due any
	if status >= 200 && status < 300 {
		state = "sent"
	} else if attempts < 6 && (status == 0 || status == 408 || status == 429 || status >= 500) {
		state = "pending"
		due = s.unix() + int64(5<<attempts)
	}
	s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE onboarding_events SET attempts=attempts+1,status=?,due=? WHERE id=? AND attempts=?`, state, due, e.ID, attempts)
	})
}

type eventProgress struct {
	Kind, State, Date string
	Attempts          int
}

// recentEvents is the owner's view of the webhook.
func (s *Server) recentEvents(slug, actor string) (out []eventProgress) {
	if s.Events == nil || slug != s.Events.company {
		return
	}
	s.read(func(tx *sql.Tx) {
		requireMember(tx, slug, actor, true)
		rows(tx, func(r *sql.Rows) {
			var item eventProgress
			var created int64
			scan(r, &item.Kind, &item.State, &item.Attempts, &created)
			item.Date = date(created)
			item.State = map[string]string{"pending": "Pendente", "sent": "Entregue", "failed": "Falhou"}[item.State]
			out = append(out, item)
		}, `SELECT kind,status,attempts,created FROM onboarding_events WHERE company=? AND destination=? ORDER BY created DESC,rowid DESC LIMIT 20`, slug, s.Events.destination)
	})
	return
}

var blockedNetworks = func() []netip.Prefix {
	var out []netip.Prefix
	for _, n := range strings.Fields("0.0.0.0/8 100.64.0.0/10 192.0.0.0/24 192.0.2.0/24 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 240.0.0.0/4 64:ff9b::/96 64:ff9b:1::/48 100::/64 2001::/23 2001:db8::/32 2002::/16 3fff::/20 fec0::/10") {
		out = append(out, netip.MustParsePrefix(n))
	}
	return out
}()

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	for _, p := range blockedNetworks {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

type lookupIP func(context.Context, string, string) ([]netip.Addr, error)
type dialContext func(context.Context, string, string) (net.Conn, error)

// publicClient reaches public addresses only and follows no redirect.
func publicClient(lookup lookupIP, dial dialContext) *http.Client {
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	if dial == nil {
		dial = (&net.Dialer{Timeout: 4 * time.Second}).DialContext
	}
	tr := &http.Transport{TLSHandshakeTimeout: 4 * time.Second, MaxIdleConns: 16, IdleConnTimeout: 60 * time.Second, ForceAttemptHTTP2: true}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		var ips []netip.Addr
		if ip, e := netip.ParseAddr(host); e == nil {
			ips = []netip.Addr{ip}
		} else if ips, err = lookup(ctx, "ip", host); err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New("the hostname has no addresses")
		}
		for _, ip := range ips {
			if !publicIP(ip) {
				return nil, errors.New("the hostname resolves to a non-public address")
			}
		}
		for _, ip := range ips { // Dial the checked address, not the hostname; TLS still checks the hostname.
			var conn net.Conn
			conn, err = dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, err
	}
	return &http.Client{Transport: tr, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
