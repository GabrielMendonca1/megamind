package account

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Webhook delivery for MCP Events (SEP-3415): events/subscribe registers an
// https callback; this server POSTs signed events to it (Standard Webhooks,
// HMAC-SHA256 with the client's whsec_ secret) under a TTL the client
// refreshes. The subscription key is (connection, url, name, arguments); the id
// is derived from it. Rows live in server.db (the secret sealed with a key of
// server.key) so delivery survives a restart within the granted TTL.
//
// Safety: only https; the endpoint proves intent with a challenge before the
// first delivery; publicClient reaches public addresses only and follows no
// redirect. Retries are bounded (5 attempts over about 10 minutes); 410 and 413
// are final.

const (
	webhookTTLDefault   = time.Hour
	webhookTTLMin       = time.Minute
	webhookTTLMax       = 24 * time.Hour
	webhookEachAgent    = 20
	webhookVerifiedFor  = 24 * time.Hour
	webhookRotationKeep = 5 * time.Minute
	webhookSuspendAfter = time.Hour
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

func webhookID(connection, u, name, args string) string {
	sum := sha256.Sum256([]byte(connection + "\x00" + u + "\x00" + name + "\x00" + args))
	return "sub_" + hex.EncodeToString(sum[:8])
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
	var timeout net.Error
	switch {
	case errors.As(err, &tlsErr) || errors.As(err, &recordErr) || strings.Contains(err.Error(), "tls:"):
		return "tls_error"
	case errors.As(err, &timeout) && timeout.Timeout() || errors.Is(err, context.DeadlineExceeded):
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
func (s *Server) webhookPost(ctx context.Context, u, subID, msgID string, keys [][]byte, body []byte) (int, []byte, error) {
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
	resp, err := s.webhooks.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, out, nil
}

// verifyEndpoint sends the challenge for a (connection, url) pair not verified yet.
func (s *Server) verifyEndpoint(ctx context.Context, connection, u, subID string, key []byte) *rpcError {
	var until int64
	if s.readDB.QueryRowContext(ctx, `SELECT expires_at FROM webhook_verified WHERE connection=? AND url=?`, connection, u).Scan(&until) == nil && until > time.Now().Unix() {
		return nil
	}
	nonce := make([]byte, 24)
	rand.Read(nonce)
	challenge := base64.RawURLEncoding.EncodeToString(nonce)
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	status, reply, err := s.webhookPost(ctx, u, subID, webhookMessageID("verification"), [][]byte{key}, body)
	if err != nil || status < 200 || status >= 300 {
		return &rpcError{codeCallback, "CallbackEndpointError", map[string]any{"reason": errorCategory(err, status)}}
	}
	var echo struct {
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal(reply, &echo) != nil || subtle.ConstantTimeCompare([]byte(echo.Challenge), []byte(challenge)) != 1 {
		return &rpcError{codeCallback, "CallbackEndpointError", map[string]any{"reason": "challenge_failed"}}
	}
	_, _ = s.db.ExecContext(ctx, `INSERT INTO webhook_verified(connection,url,expires_at) VALUES(?,?,?) ON CONFLICT(connection,url) DO UPDATE SET expires_at=excluded.expires_at`, connection, u, time.Now().Add(webhookVerifiedFor).Unix())
	return nil
}

// --- subscribe / unsubscribe ---

func (s *Server) webhookCipher() cipher.AEAD {
	block, err := aes.NewCipher(s.derive("megamind-webhook-secret-v1"))
	must(err)
	aead, err := cipher.NewGCM(block)
	must(err)
	return aead
}

func (s *Server) sealSecret(id string, key []byte) []byte {
	aead := s.webhookCipher()
	nonce := randBytes(aead.NonceSize())
	return aead.Seal(nonce, nonce, key, []byte("webhook\x00"+id))
}

func (s *Server) openSecret(id string, sealed []byte) ([]byte, bool) {
	aead := s.webhookCipher()
	n := aead.NonceSize()
	if len(sealed) < n {
		return nil, false
	}
	key, err := aead.Open(nil, sealed[:n], sealed[n:], []byte("webhook\x00"+id))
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

func (s *Server) eventsSubscribe(ctx context.Context, g agent, raw json.RawMessage) (map[string]any, *rpcError) {
	var p webhookRequest
	if json.Unmarshal(raw, &p) != nil {
		return nil, invalidParams("invalid subscribe params")
	}
	if p.Delivery.Mode != "" && p.Delivery.Mode != "webhook" {
		return nil, &rpcError{codeUnsupported, "Unsupported", map[string]any{"feature": "deliveryMode", "value": p.Delivery.Mode}}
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
	sub, e := s.newEventSub(ctx, g, p.Name, p.Arguments)
	if e != nil {
		return nil, e
	}
	cur, resume, e := p.cursor()
	if e != nil {
		return nil, e
	}
	args := canonicalArgs(p.Arguments)
	id := webhookID(g.ID, p.Delivery.URL, p.Name, args)
	ttl := grantTTL(p.TTL)
	expires := time.Now().Add(ttl)
	var existing struct {
		cursor                          string
		sealed                          []byte
		active                          bool
		lastDelivery, failedSince, exps int64
		lastError                       string
	}
	err := s.readDB.QueryRowContext(ctx, `SELECT cursor, secret, active, last_delivery, failed_since, last_error, expires_at FROM webhook_subs WHERE id=? AND connection=?`, id, g.ID).
		Scan(&existing.cursor, &existing.sealed, &existing.active, &existing.lastDelivery, &existing.failedSince, &existing.lastError, &existing.exps)
	live := err == nil && existing.exps > time.Now().Unix()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, &rpcError{-32603, "Internal error", nil}
	}
	if errors.Is(err, sql.ErrNoRows) {
		var n int
		_ = s.readDB.QueryRowContext(ctx, `SELECT count(*) FROM webhook_subs WHERE connection=?`, g.ID).Scan(&n)
		if n >= webhookEachAgent {
			return nil, &rpcError{codeExhausted, "ResourceExhausted", map[string]any{"limit": "subscriptions", "max": webhookEachAgent}}
		}
	}
	if e := s.verifyEndpoint(ctx, g.ID, p.Delivery.URL, id, key); e != nil {
		return nil, e
	}
	result := map[string]any{"id": id, "refreshBefore": expires.UTC().Format(time.RFC3339), "truncated": false}
	sealed := s.sealSecret(id, key)
	if live {
		// Refresh: keep the in-flight position; rotate the secret (dual-sign
		// for a short while); reactivate a suspended subscription.
		oldKey, _ := s.openSecret(id, existing.sealed)
		rotated := !hmac.Equal(oldKey, key)
		q := `UPDATE webhook_subs SET secret=?, expires_at=?, active=1, failed_since=CASE WHEN active=0 THEN 0 ELSE failed_since END`
		argsSQL := []any{sealed, expires.Unix()}
		if rotated {
			q += `, old_secret=?, rotated_at=?`
			argsSQL = append(argsSQL, existing.sealed, time.Now().Unix())
		}
		q += ` WHERE id=?`
		argsSQL = append(argsSQL, id)
		if _, err := s.db.ExecContext(ctx, q, argsSQL...); err != nil {
			return nil, &rpcError{-32603, "Internal error", nil}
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
		s.webhooks.kick(id)
		return result, nil
	}
	// New (or lapsed) subscription: start from the client's cursor or now.
	if !resume {
		cur = nil
	}
	cur = s.heads(ctx, g, sub, cur)
	encoded := cur.encode()
	minAt := int64(0)
	if resume {
		minAt = p.minAt()
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO webhook_subs(id,connection,url,name,args,secret,cursor,expires_at,active,created,failed_since,last_error,last_delivery)
   VALUES(?,?,?,?,?,?,?,?,1,?,0,'',0) ON CONFLICT(id) DO UPDATE SET secret=excluded.secret,cursor=excluded.cursor,expires_at=excluded.expires_at,active=1,failed_since=0,last_error='',old_secret=NULL`,
		id, g.ID, p.Delivery.URL, p.Name, args, sealed, encoded, expires.Unix(), time.Now().Unix()); err != nil {
		return nil, &rpcError{-32603, "Internal error", nil}
	}
	result["cursor"] = encoded
	s.webhooks.start(s, id, minAt)
	return result, nil
}

func (s *Server) eventsUnsubscribe(g agent, raw json.RawMessage) *rpcError {
	var p webhookRequest
	if json.Unmarshal(raw, &p) != nil || p.Name == "" || p.Delivery.URL == "" {
		return invalidParams("name, arguments and delivery.url are required")
	}
	id := webhookID(g.ID, p.Delivery.URL, p.Name, canonicalArgs(p.Arguments))
	res, err := s.db.Exec(`DELETE FROM webhook_subs WHERE id=? AND connection=?`, id, g.ID)
	if err != nil {
		return &rpcError{-32603, "Internal error", nil}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &rpcError{codeNotFound, "NotFound", map[string]any{"kind": "subscription"}}
	}
	s.webhooks.stop(id)
	return nil
}

// --- delivery workers ---

type webhookWorkers struct {
	client  *http.Client
	streams streamCounter // open streams per connection
	mu      sync.Mutex
	running map[string]*webhookWorker
	work    sync.WaitGroup
	ctx     context.Context
}

type webhookWorker struct {
	cancel context.CancelFunc
	kick   chan struct{}
}

func (w *webhookWorkers) start(s *Server, id string, minAt int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx == nil || w.ctx.Err() != nil {
		return // not working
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
	w.work.Go(func() {
		workerSafe(func() { s.runWebhook(ctx, id, minAt, worker.kick) })
		w.mu.Lock()
		if w.running[id] == worker {
			delete(w.running, id)
		}
		w.mu.Unlock()
	})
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

// runWebhooks resumes the stored subscriptions until ctx ends, and returns
// after the workers.
func (s *Server) runWebhooks(ctx context.Context) {
	s.webhooks.mu.Lock()
	s.webhooks.ctx = ctx
	s.webhooks.mu.Unlock()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		workerSafe(func() {
			var ids []string
			rows(s.readDB, func(r *sql.Rows) { var id string; scan(r, &id); ids = append(ids, id) }, `SELECT id FROM webhook_subs WHERE active=1 AND expires_at>?`, time.Now().Unix())
			for _, id := range ids {
				if !s.webhooks.has(id) {
					s.webhooks.start(s, id, 0)
				}
			}
		})
		select {
		case <-ctx.Done():
			// A start that saw ctx alive has joined work before this lock.
			s.webhooks.mu.Lock()
			s.webhooks.mu.Unlock()
			s.webhooks.work.Wait()
			return
		case <-tick.C:
		}
	}
}

type webhookRow struct {
	connection, url, name, args, cursor string
	keys                                [][]byte
	expires                             int64
	active                              bool
}

func (s *Server) loadWebhook(ctx context.Context, id string) (webhookRow, error) {
	var r webhookRow
	var sealed, old []byte
	var rotatedAt int64
	err := s.readDB.QueryRowContext(ctx, `SELECT connection,url,name,args,cursor,secret,old_secret,rotated_at,expires_at,active FROM webhook_subs WHERE id=?`, id).
		Scan(&r.connection, &r.url, &r.name, &r.args, &r.cursor, &sealed, &old, &rotatedAt, &r.expires, &r.active)
	if err != nil {
		return r, err
	}
	key, ok := s.openSecret(id, sealed)
	if !ok {
		return r, errors.New("sealed secret unreadable")
	}
	r.keys = [][]byte{key}
	if len(old) > 0 && time.Since(time.Unix(rotatedAt, 0)) < webhookRotationKeep {
		if k, ok := s.openSecret(id, old); ok {
			r.keys = append(r.keys, k)
		}
	}
	return r, nil
}

func (s *Server) webhookFailed(id, category string) {
	now := time.Now().Unix()
	_, _ = s.db.Exec(`UPDATE webhook_subs SET last_error=?, failed_since=CASE WHEN failed_since=0 THEN ? ELSE failed_since END,
   active=CASE WHEN failed_since>0 AND ?-failed_since>=? THEN 0 ELSE active END WHERE id=?`, category, now, now, int64(webhookSuspendAfter.Seconds()), id)
}

// runWebhook follows the subscription's sources and delivers in order. The
// stored cursor is the watermark: it moves past an event once the endpoint
// acknowledged it or the retries gave up.
func (s *Server) runWebhook(ctx context.Context, id string, minAt int64, kick <-chan struct{}) {
	row, err := s.loadWebhook(ctx, id)
	if err != nil {
		return
	}
	g, live := s.liveAgent(row.connection)
	terminate := func(e *rpcError) {
		body, _ := json.Marshal(map[string]any{"type": "terminated", "error": e})
		_, _, _ = s.webhookPost(context.WithoutCancel(ctx), row.url, id, webhookMessageID("terminated"), row.keys, body)
		_, _ = s.db.Exec(`DELETE FROM webhook_subs WHERE id=?`, id)
	}
	if !live {
		terminate(eventForbidden("a conexão deste agente terminou"))
		return
	}
	sub, e := s.newEventSub(ctx, g, row.name, json.RawMessage(row.args))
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
	cur = s.heads(ctx, g, sub, cur)
	until := time.Unix(row.expires, 0)
	followCtx, stop := context.WithCancel(ctx)
	defer stop()
	pages := make(chan sourcePage, len(sub.sources))
	go s.follow(followCtx, g, sub, cur, minAt, pages)
	check := time.NewTicker(30 * time.Second)
	defer check.Stop()
	save := func() { _, _ = s.db.Exec(`UPDATE webhook_subs SET cursor=? WHERE id=?`, cur.encode(), id) }
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			if r, err := s.loadWebhook(ctx, id); err == nil {
				row.keys, until = r.keys, time.Unix(r.expires, 0)
			}
		case <-check.C:
			if time.Now().After(until) {
				return
			}
			if !s.stillAllowed(g.ID, sub) {
				terminate(eventForbidden("o acesso foi revogado"))
				return
			}
			if r, err := s.loadWebhook(ctx, id); err != nil {
				return // unsubscribed or reaped
			} else {
				row.keys, until = r.keys, time.Unix(r.expires, 0)
				if !r.active {
					return // suspended until the next refresh
				}
			}
		case sp := <-pages:
			if sp.err != nil {
				if errors.Is(sp.err, errAgentGone) {
					terminate(eventForbidden("o vínculo com " + sp.src.Label + " não vale mais; reconecte o conector"))
					return
				}
				continue
			}
			if sp.page.Truncated {
				cur[sp.src.ID] = sp.page.Cursor
				save()
				body, _ := json.Marshal(map[string]any{"type": "gap", "cursor": cur.encode()})
				_, _, _ = s.webhookPost(ctx, row.url, id, webhookMessageID("gap"), row.keys, body)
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
					status, _, err := s.webhookPost(ctx, row.url, id, msgID, row.keys, body)
					if err == nil && status >= 200 && status < 300 {
						delivered = true
						break
					}
					if err == nil && (status == http.StatusGone || status == http.StatusRequestEntityTooLarge) {
						break // final for this event
					}
					cat := errorCategory(err, status)
					s.webhookFailed(id, cat)
					if attempt == len(webhookBackoff)-1 {
						log.Printf("webhook %s: event abandoned after %d attempts (%s)", id, len(webhookBackoff), cat)
					}
				}
				cur = next
				if delivered {
					_, _ = s.db.Exec(`UPDATE webhook_subs SET last_delivery=?, last_error='', failed_since=0 WHERE id=?`, time.Now().Unix(), id)
				}
				save()
			}
			cur[sp.src.ID] = max(cur[sp.src.ID], sp.page.Cursor)
			save()
		}
	}
}
