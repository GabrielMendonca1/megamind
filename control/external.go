package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

var blockedNetworks = func() []netip.Prefix {
	var out []netip.Prefix
	for _, n := range strings.Fields("0.0.0.0/8 100.64.0.0/10 192.0.0.0/24 192.0.2.0/24 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 240.0.0.0/4 64:ff9b::/96 64:ff9b:1::/48 100::/64 2001::/23 2001:db8::/32 2002::/16 3fff::/20") {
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

func externalClient(lookup lookupIP, dial dialContext) *http.Client {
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
		} else {
			ips, err = lookup(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
		}
		if len(ips) == 0 {
			return nil, errors.New("hub hostname has no addresses")
		}
		for _, ip := range ips {
			if !publicIP(ip) {
				return nil, errors.New("hub resolves to a non-public address")
			}
		}
		for _, ip := range ips { // Dial the checked address, not the hostname; TLS still checks the original hostname.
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

type registration struct {
	Slug   string `json:"slug"`
	Job    string `json:"job"`
	Secret string `json:"registration_secret,omitempty"`
}

func (s *site) register(a account, slug, name, origin, prefix string) registration {
	if !s.founders[a.Email] {
		forbidden()
	}
	if !slugOK(slug) {
		fail(400, "invalid_slug", "Invalid or reserved slug")
	}
	u, err := siteOrigin(origin)
	if err != nil || !prefixPattern.MatchString(prefix) || len(prefix) > 200 {
		fail(400, "invalid_hub", "Expected an HTTPS origin and canonical API prefix")
	}
	if ip, e := netip.ParseAddr(u.Hostname()); (e == nil && !publicIP(ip)) || strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), "localhost") {
		fail(400, "invalid_hub", "Hub must use a public address")
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 120 {
		fail(400, "invalid_name", "Invalid company name")
	}
	result := registration{Slug: slug}
	now := s.unix()
	s.write(func(tx *sql.Tx) {
		var oldOrigin, oldPrefix, state string
		exists := scan(tx.QueryRow(`SELECT origin,api_prefix,state FROM companies WHERE slug=?`, slug), &oldOrigin, &oldPrefix, &state)
		if exists {
			if state == "deleting" || state == "deleted" || role(tx, slug, a.ID) != "owner" {
				fail(409, "slug_taken", "This slug is reserved")
			}
			var nextOrigin, nextPrefix string
			if scan(tx.QueryRow(`SELECT origin,api_prefix,job FROM hub_replacements WHERE company=?`, slug), &nextOrigin, &nextPrefix, &result.Job) {
				if nextOrigin != origin || nextPrefix != prefix {
					fail(409, "replacement_pending", "The old hub has not confirmed deregistration")
				}
				return
			}
			if oldOrigin == origin && oldPrefix == prefix {
				scan(tx.QueryRow(`SELECT id FROM jobs WHERE company=? AND kind='register' AND state IN ('queued','done') ORDER BY rowid DESC LIMIT 1`, slug), &result.Job)
				return
			}
		} else if count(tx, `SELECT count(*) FROM companies WHERE state IN ('pending','active','deleting')`) >= 3 {
			fail(409, "company_limit", "At most three companies are allowed")
		}
		result.Job, result.Secret = secret(16), secret(32)
		if exists {
			exec(tx, `UPDATE companies SET state='pending',registration_secret='',generation=generation+1,last_health=NULL WHERE slug=?`, slug)
			exec(tx, `UPDATE jobs SET state='failed',step='superseded' WHERE company=? AND kind='register' AND state='queued'`, slug)
			revokeHubClient(tx, slug)
			exec(tx, `INSERT INTO jobs(id,company,kind,state,step) VALUES(?,?,'register','queued','deregister')`, result.Job, slug)
			exec(tx, `INSERT INTO hub_replacements VALUES(?,?,?,?,?)`, slug, origin, prefix, result.Secret, result.Job)
			exec(tx, `INSERT INTO deliveries(id,company,account,kind,due) VALUES(?,?,'','replace',?)`, result.Job, slug, now)
			return
		} else {
			exec(tx, `INSERT INTO companies(slug,name,state,origin,api_prefix,registration_secret,verify_at) VALUES(?,?,'pending',?,?,?,?)`, slug, name, origin, prefix, result.Secret, now)
			exec(tx, `INSERT INTO memberships VALUES(?,?, 'owner',?,1,'active')`, slug, a.ID, now)
		}
		exec(tx, `INSERT INTO jobs(id,company,kind,state,step) VALUES(?,?,'register','queued','verify')`, result.Job, slug)
	})
	s.kick()
	return result
}
func revokeHubClient(tx *sql.Tx, slug string) {
	exec(tx, `UPDATE families SET revoked=1 WHERE client=?`, "hub-"+slug)
	exec(tx, `DELETE FROM auth_codes WHERE client=?`, "hub-"+slug)
}
func (s *site) deleteCompany(slug, actor string) (id string) {
	s.write(func(tx *sql.Tx) {
		if role(tx, slug, actor) != "owner" {
			forbidden()
		}
		var state string
		scan(tx.QueryRow(`SELECT state FROM companies WHERE slug=?`, slug), &state)
		if state == "deleted" || state == "deleting" {
			scan(tx.QueryRow(`SELECT id FROM jobs WHERE company=? AND kind='delete'`, slug), &id)
			return
		}
		if count(tx, `SELECT count(*) FROM hub_replacements WHERE company=?`, slug) != 0 {
			fail(409, "replacement_pending", "The old hub has not confirmed deregistration")
		}
		id = secret(16)
		exec(tx, `UPDATE companies SET state='deleting',registration_secret='',generation=generation+1 WHERE slug=?`, slug)
		revokeHubClient(tx, slug)
		exec(tx, `UPDATE invites SET revoked=1 WHERE company=?`, slug)
		exec(tx, `UPDATE jobs SET state='failed',step='superseded' WHERE company=? AND kind='register' AND state='queued'`, slug)
		exec(tx, `INSERT INTO jobs(id,company,kind,state,step) VALUES(?,?,'delete','queued','deregister')`, id, slug)
		exec(tx, `DELETE FROM deliveries WHERE company=?`, slug)
		exec(tx, `INSERT INTO deliveries(id,company,account,kind,due) VALUES(?,?,'','delete',?)`, id, slug, s.unix())
	})
	s.kick()
	return
}
func finishDelete(tx *sql.Tx, slug string) {
	exec(tx, `DELETE FROM company_github WHERE company=?`, slug)
	exec(tx, `UPDATE companies SET state='deleted' WHERE slug=? AND state='deleting'`, slug)
	exec(tx, `UPDATE jobs SET state='done',step='done',error='' WHERE company=? AND kind='delete'`, slug)
	exec(tx, `DELETE FROM deliveries WHERE company=?`, slug)
}

func (s *site) finishReplacement(tx *sql.Tx, slug string) {
	var origin, prefix, key, job string
	if !scan(tx.QueryRow(`SELECT origin,api_prefix,registration_secret,job FROM hub_replacements WHERE company=?`, slug), &origin, &prefix, &key, &job) {
		return
	}
	exec(tx, `UPDATE companies SET origin=?,api_prefix=?,registration_secret=?,verify_at=?,generation=generation+1 WHERE slug=?`, origin, prefix, key, s.unix(), slug)
	exec(tx, `UPDATE jobs SET state='queued',step='verify',error='' WHERE id=?`, job)
	exec(tx, `DELETE FROM deliveries WHERE id=?`, job)
	exec(tx, `DELETE FROM hub_replacements WHERE company=?`, slug)
}

type destination struct {
	slug, origin, prefix string
	generation           int64
}

func (s *site) verifyHub(ctx context.Context, d destination, registrationSecret string) {
	nonce := secret(24)
	var proof struct{ Tenant, HMAC string }
	res, err := s.callHub(ctx, d, http.MethodPost, "/directory/verify", jsonText(map[string]string{"nonce": nonce}), 0, false)
	verified := false
	if err == nil && res.status == 200 && res.decode(&proof) == nil && proof.Tenant == d.slug {
		mac := hmac.New(sha256.New, []byte(registrationSecret))
		fmt.Fprint(mac, nonce+"\n"+proof.Tenant)
		verified = hmac.Equal([]byte(proof.HMAC), []byte(hex.EncodeToString(mac.Sum(nil))))
	}
	s.write(func(tx *sql.Tx) {
		if !verified {
			exec(tx, `UPDATE companies SET verify_at=? WHERE slug=? AND generation=? AND state='pending'`, s.unix()+15, d.slug, d.generation)
			return
		}
		if exec(tx, `UPDATE companies SET state='active',registration_secret='',last_health=? WHERE slug=? AND generation=? AND state='pending'`, s.unix(), d.slug, d.generation) == 0 {
			return
		}
		exec(tx, `UPDATE jobs SET state='done',step='verified' WHERE company=? AND kind='register' AND state='queued'`, d.slug)
		exec(tx, `UPDATE deliveries SET link_required=0,due=?,attempts=0,last_ts=0,clock_offset=0 WHERE company=?`, s.unix(), d.slug)
		var ids []string
		rows(tx, func(r *sql.Rows) { var id string; scan(r, &id); ids = append(ids, id) }, `SELECT account FROM memberships WHERE company=?`, d.slug)
		for _, id := range ids {
			s.queueMember(tx, d.slug, id)
		}
		if c, ok := readGitHubConfig(tx, d.slug); ok {
			s.queueGitHubConfig(tx, d.slug, c)
		}
	})
	if verified {
		s.kick()
	}
}
