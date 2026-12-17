package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Webhook delivery for MCP Events (SEP-3415): events/subscribe registers an
// https callback; the broker POSTs signed events to it (Standard Webhooks,
// HMAC-SHA256 with the client's whsec_ secret) under a TTL the client
// refreshes. The subscription key is (grant, url, name, arguments); the id is
// derived from it. Rows live in SQLite (secret sealed with the broker key) so
// delivery survives a restart within the granted TTL.
//
// Safety: only https; the endpoint proves intent with a challenge before the
// first delivery; every connection resolves the host and refuses addresses
// that are not globally routable, then dials the checked address (no DNS
// rebinding), never follows redirects and never uses a proxy. Retries are
// bounded (5 attempts over about 10 minutes); 410 and 413 are final.

const webhookSchema = `
CREATE TABLE IF NOT EXISTS webhook_subs (
 id TEXT PRIMARY KEY, grant_id TEXT NOT NULL REFERENCES grants(id) ON DELETE CASCADE,
 url TEXT NOT NULL, name TEXT NOT NULL, args TEXT NOT NULL, secret BLOB NOT NULL, old_secret BLOB, rotated_at INTEGER NOT NULL DEFAULT 0,
 cursor TEXT NOT NULL DEFAULT '', expires INTEGER NOT NULL, active INTEGER NOT NULL DEFAULT 1,
 last_delivery INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '', failed_since INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS webhook_subs_grant ON webhook_subs(grant_id);
CREATE TABLE IF NOT EXISTS webhook_verified (grant_id TEXT NOT NULL REFERENCES grants(id) ON DELETE CASCADE, url TEXT NOT NULL, expires INTEGER NOT NULL, PRIMARY KEY(grant_id,url));
`

const (
	webhookTTLDefault   = time.Hour
	webhookTTLMin       = time.Minute
	webhookTTLMax       = 24 * time.Hour
	webhookPerGrant     = 20
	webhookTimeout      = 5 * time.Second
	webhookVerifiedFor  = 24 * time.Hour
	webhookRotationKeep = 5 * time.Minute
	webhookSuspendAfter = time.Hour
	codeCallback        = -32027
)

var webhookBackoff = []time.Duration{0, 5 * time.Second, 30 * time.Second, 2 * time.Minute, 7 * time.Minute}

type webhookDelivery struct {
	URL    string  `json:"url"`
	Secret *string `json:"secret"`
	Mode   string  `json:"mode"`
}

type webhookRequest struct {
	eventRequest
	Delivery webhookDelivery `json:"delivery"`
	TTL      json.RawMessage `json:"ttlMs"`
}

func validWebhookSecret(s string) ([]byte, bool) {
	rest, ok := strings.CutPrefix(s, "whsec_")
	if !ok {
		return nil, false
	}
	key, err := base64.StdEncoding.DecodeString(rest)
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(rest)
	}
	return key, err == nil && len(key) >= 24 && len(key) <= 64
}

func validWebhookURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2048 && u.Scheme == "https" && u.Host != "" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && !strings.ContainsAny(raw, " \t\r\n")
}

func canonicalArgs(raw json.RawMessage) string {
	var v any
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &v) != nil {
		return "{}"
	}
	out, _ := json.Marshal(v) // map keys sorted
	return string(out)
}

func webhookID(grant, u, name, args string) string {
	sum := sha256.Sum256([]byte(grant + "\x00" + u + "\x00" + name + "\x00" + args))
	return "sub_" + hex.EncodeToString(sum[:8])
}

// --- SSRF-safe client ---

var webhookAllowPrivate = os.Getenv("BROKER_WEBHOOK_ALLOW_PRIVATE") == "1" // tests only

func globalAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() || a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32",
		"64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "fc00::/7", "fe80::/10", "fec0::/10"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

var errBlockedAddress = errors.New("destination address is not globally routable")

func safeDial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("resolve: %w", err)
	}
	for _, ip := range ips {
		if !webhookAllowPrivate && !globalAddr(ip) {
			return nil, errBlockedAddress
		}
	}
	d := net.Dialer{Timeout: webhookTimeout}
	return d.DialContext(ctx, network, net.JoinHostPort(ips[0].Unmap().String(), port))
}

func newWebhookClient() *http.Client {
	tr := &http.Transport{Proxy: nil, DialContext: safeDial, TLSHandshakeTimeout: webhookTimeout, ResponseHeaderTimeout: webhookTimeout,
		MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	return &http.Client{Transport: tr, Timeout: webhookTimeout + 2*time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func errorCategory(err error, status int) string {
	switch {
	case err == nil && status >= 500:
		return "http_5xx"
	case err == nil && status >= 400:
		return "http_4xx"
	case err == nil && (status < 200 || status >= 300):
		return "http_4xx"
	case err == nil:
		return ""
	}
	var tlsErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	switch {
	case errors.As(err, &tlsErr) || errors.As(err, &recordErr) || strings.Contains(err.Error(), "tls:"):
		return "tls_error"
	case timedOut(err) || errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "connection_refused"
}

// --- signing ---

func signWebhook(keys [][]byte, id string, ts int64, body []byte) string {
	sigs := []string{}
	for _, key := range keys {
		mac := hmac.New(sha256.New, key)
		fmt.Fprintf(mac, "%s.%d.", id, ts)
		mac.Write(body)
		sigs = append(sigs, "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	}
	return strings.Join(sigs, " ")
}

func webhookMessageID(kind string) string {
	b := make([]byte, 15)
	rand.Read(b)
	if kind != "" {
		return "msg_" + kind + "_" + base64.RawURLEncoding.EncodeToString(b)
	}
	return "msg_" + base64.RawURLEncoding.EncodeToString(b)
}

// post sends one signed body. It regenerates the timestamp and signature on
// each call; the caller keeps the message id across retries.
func (b *broker) webhookPost(ctx context.Context, u, subID, msgID string, keys [][]byte, body []byte) (int, []byte, error) {
	ts := time.Now().Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", msgID)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("webhook-signature", signWebhook(keys, msgID, ts, body))
	req.Header.Set("X-MCP-Subscription-Id", subID)
	resp, err := b.webhookHTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, out, nil
}

// verifyEndpoint sends the challenge for a (grant, url) pair not verified yet.
func (b *broker) verifyEndpoint(ctx context.Context, grant, u, subID string, key []byte) *eventError {
	var until int64
	if b.db.QueryRowContext(ctx, `SELECT expires FROM webhook_verified WHERE grant_id=? AND url=?`, grant, u).Scan(&until) == nil && until > time.Now().Unix() {
		return nil
	}
	nonce := make([]byte, 24)
	rand.Read(nonce)
	challenge := base64.RawURLEncoding.EncodeToString(nonce)
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	status, reply, err := b.webhookPost(ctx, u, subID, webhookMessageID("verification"), [][]byte{key}, body)
	if err != nil || status < 200 || status >= 300 {
		return &eventError{codeCallback, "CallbackEndpointError", map[string]any{"reason": errorCategory(err, status)}}
	}
	var echo struct {
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal(reply, &echo) != nil || subtle.ConstantTimeCompare([]byte(echo.Challenge), []byte(challenge)) != 1 {
		return &eventError{codeCallback, "CallbackEndpointError", map[string]any{"reason": "challenge_failed"}}
	}
	_, _ = b.db.ExecContext(ctx, `INSERT INTO webhook_verified(grant_id,url,expires) VALUES(?,?,?) ON CONFLICT(grant_id,url) DO UPDATE SET expires=excluded.expires`, grant, u, time.Now().Add(webhookVerifiedFor).Unix())
	return nil
}

// --- subscribe / unsubscribe ---

func (b *broker) sealSecret(id string, key []byte) []byte {
	nonce := make([]byte, b.cipher.NonceSize())
	rand.Read(nonce)
	return b.cipher.Seal(nonce, nonce, key, []byte("webhook\x00"+id))
}

func (b *broker) openSecret(id string, sealed []byte) ([]byte, bool) {
	n := b.cipher.NonceSize()
	if len(sealed) < n {
		return nil, false
	}
	key, err := b.cipher.Open(nil, sealed[:n], sealed[n:], []byte("webhook\x00"+id))
	return key, err == nil
}

func grantTTL(raw json.RawMessage) time.Duration {
	if len(raw) == 0 {
		return webhookTTLDefault
	}
	if string(raw) == "null" {
		return webhookTTLMax // no expiry is not offered; the longest finite grant
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return webhookTTLDefault
	}
	return min(max(time.Duration(ms)*time.Millisecond, webhookTTLMin), webhookTTLMax)
}

func (b *broker) eventsSubscribe(ctx context.Context, grant string, raw json.RawMessage) (map[string]any, *eventError) {
	var p webhookRequest
	if json.Unmarshal(raw, &p) != nil {
		return nil, invalidParams("invalid subscribe params")
	}
	if p.Delivery.Mode != "" && p.Delivery.Mode != "webhook" {
		return nil, &eventError{codeUnsupported, "Unsupported", map[string]any{"feature": "deliveryMode", "value": p.Delivery.Mode}}
	}
	if !validWebhookURL(p.Delivery.URL) {
		return nil, invalidParams("delivery.url must be an absolute https URL")
	}
	if p.Delivery.Secret == nil {
		return nil, invalidParams("delivery.secret is required")
	}
	key, ok := validWebhookSecret(*p.Delivery.Secret)
	if !ok {
		return nil, invalidParams("delivery.secret must be whsec_ followed by base64 of 24 to 64 bytes")
	}
	sub, e := b.newEventSub(ctx, grant, p.Name, p.Arguments)
	if e != nil {
		return nil, e
	}
	cur, resume, e := p.cursor()
	if e != nil {
		return nil, e
	}
	args := canonicalArgs(p.Arguments)
	id := webhookID(grant, p.Delivery.URL, p.Name, args)
	ttl := grantTTL(p.TTL)
	expires := time.Now().Add(ttl)
	var existing struct {
		cursor                          string
		sealed                          []byte
		active                          bool
		lastDelivery, failedSince, exps int64
		lastError                       string
	}
	err := b.db.QueryRowContext(ctx, `SELECT cursor, secret, active, last_delivery, failed_since, last_error, expires FROM webhook_subs WHERE id=? AND grant_id=?`, id, grant).
		Scan(&existing.cursor, &existing.sealed, &existing.active, &existing.lastDelivery, &existing.failedSince, &existing.lastError, &existing.exps)
	live := err == nil && existing.exps > time.Now().Unix()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, &eventError{-32603, "Internal error", nil}
	}
	if errors.Is(err, sql.ErrNoRows) {
		var n int
		_ = b.db.QueryRowContext(ctx, `SELECT count(*) FROM webhook_subs WHERE grant_id=?`, grant).Scan(&n)
		if n >= webhookPerGrant {
			return nil, &eventError{codeExhausted, "ResourceExhausted", map[string]any{"limit": "subscriptions", "max": webhookPerGrant}}
		}
	}
	if e := b.verifyEndpoint(ctx, grant, p.Delivery.URL, id, key); e != nil {
		return nil, e
	}
	result := map[string]any{"id": id, "refreshBefore": expires.UTC().Format(time.RFC3339), "truncated": false}
	sealed := b.sealSecret(id, key)
	if live {
		// Refresh: keep the in-flight position; rotate the secret (dual-sign
		// for a short while); reactivate a suspended subscription.
		oldKey, _ := b.openSecret(id, existing.sealed)
		rotated := !hmac.Equal(oldKey, key)
		q := `UPDATE webhook_subs SET secret=?, expires=?, active=1, failed_since=CASE WHEN active=0 THEN 0 ELSE failed_since END`
		argsSQL := []any{sealed, expires.Unix()}
		if rotated {
			q += `, old_secret=?, rotated_at=?`
			argsSQL = append(argsSQL, existing.sealed, time.Now().Unix())
		}
		q += ` WHERE id=?`
		argsSQL = append(argsSQL, id)
		if _, err := b.db.ExecContext(ctx, q, argsSQL...); err != nil {
			return nil, &eventError{-32603, "Internal error", nil}
		}
		status := map[string]any{"active": existing.active, "lastError": nil}
		if existing.lastDelivery > 0 {
			status["lastDeliveryAt"] = time.Unix(existing.lastDelivery, 0).UTC().Format(time.RFC3339)
		}
		if existing.lastError != "" {
			status["lastError"] = existing.lastError
		}
		if existing.failedSince > 0 {
			status["failedSince"] = time.Unix(existing.failedSince, 0).UTC().Format(time.RFC3339)
		}
		result["deliveryStatus"] = status
		result["cursor"] = existing.cursor
		b.webhooks.kick(id)
		return result, nil
	}
	// New (or lapsed) subscription: start from the client's cursor or now.
	if !resume {
		cur = nil
	}
	cur = b.heads(ctx, grant, sub, cur)
	encoded := cur.encode()
	minAt := int64(0)
	if resume {
		minAt = p.minAt()
	}
	if _, err := b.db.ExecContext(ctx, `INSERT INTO webhook_subs(id,grant_id,url,name,args,secret,cursor,expires,active,created,failed_since,last_error,last_delivery)
   VALUES(?,?,?,?,?,?,?,?,1,?,0,'',0) ON CONFLICT(id) DO UPDATE SET secret=excluded.secret,cursor=excluded.cursor,expires=excluded.expires,active=1,failed_since=0,last_error='',old_secret=NULL`,
		id, grant, p.Delivery.URL, p.Name, args, sealed, encoded, expires.Unix(), time.Now().Unix()); err != nil {
		return nil, &eventError{-32603, "Internal error", nil}
	}
	result["cursor"] = encoded
	b.webhooks.start(b, id, minAt)
	return result, nil
}

func (b *broker) eventsUnsubscribe(ctx context.Context, grant string, raw json.RawMessage) *eventError {
	var p webhookRequest
	if json.Unmarshal(raw, &p) != nil || p.Name == "" || p.Delivery.URL == "" {
		return invalidParams("name, arguments and delivery.url are required")
	}
	id := webhookID(grant, p.Delivery.URL, p.Name, canonicalArgs(p.Arguments))
	res, err := b.db.ExecContext(ctx, `DELETE FROM webhook_subs WHERE id=? AND grant_id=?`, id, grant)
	if err != nil {
		return &eventError{-32603, "Internal error", nil}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &eventError{codeNotFound, "NotFound", map[string]any{"kind": "subscription"}}
	}
	b.webhooks.stop(id)
	return nil
}

// --- delivery workers ---

type webhookWorkers struct {
	mu      sync.Mutex
	running map[string]*webhookWorker
	ctx     context.Context
}

type webhookWorker struct {
	cancel context.CancelFunc
	kick   chan struct{}
}

func (w *webhookWorkers) start(b *broker, id string, minAt int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx == nil {
		return // not serving (tests that never started the manager)
	}
	if w.running == nil {
		w.running = map[string]*webhookWorker{}
	}
	if old := w.running[id]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(w.ctx)
	worker := &webhookWorker{cancel: cancel, kick: make(chan struct{}, 1)}
	w.running[id] = worker
	go func() {
		b.runWebhook(ctx, id, minAt, worker.kick)
		w.mu.Lock()
		if w.running[id] == worker {
			delete(w.running, id)
		}
		w.mu.Unlock()
	}()
}

func (w *webhookWorkers) stop(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r := w.running[id]; r != nil {
		r.cancel()
		delete(w.running, id)
	}
}

func (w *webhookWorkers) kick(id string) {
	w.mu.Lock()
	r := w.running[id]
	w.mu.Unlock()
	if r == nil {
		return
	}
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

func (w *webhookWorkers) has(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running[id] != nil
}

// startWebhooks resumes the stored subscriptions and reaps expired ones.
func (b *broker) startWebhooks(ctx context.Context) {
	b.webhooks.mu.Lock()
	b.webhooks.ctx = ctx
	b.webhooks.mu.Unlock()
	go func() {
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			_, _ = b.db.ExecContext(ctx, `DELETE FROM webhook_subs WHERE expires<=?`, time.Now().Unix())
			_, _ = b.db.ExecContext(ctx, `DELETE FROM webhook_verified WHERE expires<=?`, time.Now().Unix())
			rows, err := b.db.QueryContext(ctx, `SELECT id FROM webhook_subs WHERE active=1 AND expires>?`, time.Now().Unix())
			if err == nil {
				var ids []string
				for rows.Next() {
					var id string
					if rows.Scan(&id) == nil {
						ids = append(ids, id)
					}
				}
				rows.Close()
				for _, id := range ids {
					if !b.webhooks.has(id) {
						b.webhooks.start(b, id, 0)
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

type webhookRow struct {
	grant, url, name, args, cursor string
	keys                           [][]byte
	expires                        int64
	active                         bool
}

func (b *broker) loadWebhook(ctx context.Context, id string) (webhookRow, error) {
	var r webhookRow
	var sealed, old []byte
	var rotatedAt int64
	err := b.db.QueryRowContext(ctx, `SELECT grant_id,url,name,args,cursor,secret,old_secret,rotated_at,expires,active FROM webhook_subs WHERE id=?`, id).
		Scan(&r.grant, &r.url, &r.name, &r.args, &r.cursor, &sealed, &old, &rotatedAt, &r.expires, &r.active)
	if err != nil {
		return r, err
	}
	key, ok := b.openSecret(id, sealed)
	if !ok {
		return r, errors.New("sealed secret unreadable")
	}
	r.keys = [][]byte{key}
	if len(old) > 0 && time.Since(time.Unix(rotatedAt, 0)) < webhookRotationKeep {
		if k, ok := b.openSecret(id, old); ok {
			r.keys = append(r.keys, k)
		}
	}
	return r, nil
}

func (b *broker) webhookFailed(id, category string) {
	now := time.Now().Unix()
	_, _ = b.db.Exec(`UPDATE webhook_subs SET last_error=?, failed_since=CASE WHEN failed_since=0 THEN ? ELSE failed_since END,
   active=CASE WHEN failed_since>0 AND ?-failed_since>=? THEN 0 ELSE active END WHERE id=?`, category, now, now, int64(webhookSuspendAfter.Seconds()), id)
}

// runWebhook follows the subscription's sources and delivers in order. The
// stored cursor is the watermark: it moves past an event once the endpoint
// acknowledged it or the retries gave up.
func (b *broker) runWebhook(ctx context.Context, id string, minAt int64, kick <-chan struct{}) {
	row, err := b.loadWebhook(ctx, id)
	if err != nil {
		return
	}
	terminate := func(e *eventError) {
		body, _ := json.Marshal(map[string]any{"type": "terminated", "error": e.body()})
		_, _, _ = b.webhookPost(context.Background(), row.url, id, webhookMessageID("terminated"), row.keys, body)
		_, _ = b.db.Exec(`DELETE FROM webhook_subs WHERE id=?`, id)
	}
	sub, e := b.newEventSub(ctx, row.grant, row.name, json.RawMessage(row.args))
	if e != nil {
		if e.Code == codeForbidden || e.Code == codeNotFound {
			terminate(e)
		}
		return
	}
	cur, ok := decodeCursor(row.cursor)
	if !ok {
		cur = nil
	}
	cur = b.heads(ctx, row.grant, sub, cur)
	until := time.Unix(row.expires, 0)
	followCtx, stop := context.WithCancel(ctx)
	defer stop()
	pages := make(chan sourcePage, len(sub.sources))
	go b.follow(followCtx, row.grant, sub, cur, minAt, pages)
	check := time.NewTicker(30 * time.Second)
	defer check.Stop()
	save := func() { _, _ = b.db.Exec(`UPDATE webhook_subs SET cursor=? WHERE id=?`, cur.encode(), id) }
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			if r, err := b.loadWebhook(ctx, id); err == nil {
				row.keys, until = r.keys, time.Unix(r.expires, 0)
			}
		case <-check.C:
			if time.Now().After(until) {
				return
			}
			if !b.stillAllowed(ctx, row.grant, sub) {
				terminate(forbidden("o acesso foi revogado"))
				return
			}
			if r, err := b.loadWebhook(ctx, id); err != nil {
				return // unsubscribed or reaped
			} else {
				row.keys, until = r.keys, time.Unix(r.expires, 0)
				if !r.active {
					return // suspended until the next refresh
				}
			}
		case sp := <-pages:
			if sp.err != nil {
				if errors.Is(sp.err, errReconnect) || errors.Is(sp.err, errNoAccount) {
					terminate(forbidden("o vínculo com " + sp.src.Label + " não vale mais; reconecte o conector"))
					return
				}
				continue
			}
			if sp.page.Truncated {
				cur[sp.src.ID] = sp.page.Cursor
				save()
				body, _ := json.Marshal(map[string]any{"type": "gap", "cursor": cur.encode()})
				_, _, _ = b.webhookPost(ctx, row.url, id, webhookMessageID("gap"), row.keys, body)
			}
			for _, ev := range sp.page.Events {
				if !sub.matches(sp.src, ev) {
					continue
				}
				next := cur.clone()
				next[sp.src.ID] = ev.Seq
				encoded := next.encode()
				body, _ := json.Marshal(sub.occurrence(sp.src, ev, &encoded))
				if len(body) > 256<<10 {
					cur = next
					continue
				}
				msgID := webhookMessageID("")
				delivered := false
				for attempt, wait := range webhookBackoff {
					if wait > 0 {
						select {
						case <-time.After(wait):
						case <-ctx.Done():
							return
						}
					}
					status, _, err := b.webhookPost(ctx, row.url, id, msgID, row.keys, body)
					if err == nil && status >= 200 && status < 300 {
						delivered = true
						break
					}
					if err == nil && (status == http.StatusGone || status == http.StatusRequestEntityTooLarge) {
						break // final for this event
					}
					cat := errorCategory(err, status)
					b.webhookFailed(id, cat)
					if attempt == len(webhookBackoff)-1 {
						log.Printf("webhook %s: event abandoned after %d attempts (%s)", id, len(webhookBackoff), cat)
					}
				}
				cur = next
				if delivered {
					_, _ = b.db.Exec(`UPDATE webhook_subs SET last_delivery=?, last_error='', failed_since=0 WHERE id=?`, time.Now().Unix(), id)
				}
				save()
			}
			cur[sp.src.ID] = max(cur[sp.src.ID], sp.page.Cursor)
			save()
		}
	}
}
