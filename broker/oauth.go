package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	dcrQuota              = 10000
	pendingDCR            = 200
	pendingPersonalDCR    = 20
	personalAuthorizeRate = 10
	dcrPerIP              = 20
	accessTTL             = time.Hour
	refreshTTL            = 90 * 24 * time.Hour
	codeTTL               = 2 * time.Minute
)

type registration struct {
	Name      string   `json:"client_name"`
	Redirects []string `json:"redirect_uris"`
	Auth      *string  `json:"token_endpoint_auth_method,omitempty"`
	Grants    []string `json:"grant_types,omitempty"`
	Responses []string `json:"response_types,omitempty"`
}
type registered struct {
	registration
	ID string `json:"client_id"`
}
type tokens struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token,omitempty"`
	Type      string `json:"token_type"`
	ExpiresIn int    `json:"expires_in"`
	Scope     string `json:"scope,omitempty"`
}

type oauthWindow struct {
	start                             time.Time
	dcr, authorizeIP, authorizeClient map[string]int
}

// Caller holds dcrMu. Each configured audience has its own minute buckets.
func (b *broker) rateWindow(c connector) *oauthWindow {
	window := &b.oauthLimits[c.audienceIndex()]
	now := time.Now().Truncate(time.Minute)
	if window.start != now {
		*window = oauthWindow{start: now, dcr: map[string]int{}, authorizeIP: map[string]int{}, authorizeClient: map[string]int{}}
	}
	return window
}

func rateAvailable(m map[string]int, key string, limit int) bool {
	return m[key] < limit && (m[key] != 0 || len(m) < dcrQuota)
}

func (b *broker) dcrAllowed(c connector, ip string) bool {
	b.dcrMu.Lock()
	defer b.dcrMu.Unlock()
	m := b.rateWindow(c).dcr
	if !rateAvailable(m, ip, dcrPerIP) {
		return false
	}
	m[ip]++
	return true
}

func (b *broker) personalAuthorizeAllowed(c connector, ip, client string) bool {
	b.dcrMu.Lock()
	defer b.dcrMu.Unlock()
	win := b.rateWindow(c)
	if !rateAvailable(win.authorizeIP, ip, personalAuthorizeRate) || !rateAvailable(win.authorizeClient, client, personalAuthorizeRate) {
		return false
	}
	win.authorizeIP[ip]++
	win.authorizeClient[client]++
	return true
}

func (b *broker) register(w http.ResponseWriter, r *http.Request) {
	conn := b.connector(r.Context())
	audience := conn.resource()
	limit := pendingDCR
	if conn.personal {
		limit = pendingPersonalDCR
	}
	if !b.dcrAllowed(conn, b.clientIP(r)) {
		w.Header().Set("Retry-After", "60")
		oauthError(w, 429, "temporarily_unavailable")
		return
	}
	var in registration
	d := json.NewDecoder(r.Body) // DCR metadata is extensible; unknown fields are ignored.
	if !media(r, "application/json") || d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF ||
		(in.Auth != nil && *in.Auth != "none") || (in.Responses != nil && !slices.Equal(in.Responses, []string{"code"})) ||
		len(in.Name) > 128 || strings.ContainsFunc(in.Name, unicode.IsControl) || len(in.Redirects) == 0 || len(in.Redirects) > 8 {
		oauthErrorReason(w, 400, "invalid_client_metadata", "register:bad_metadata")
		return
	}
	for _, uri := range in.Redirects {
		if !b.redirectAllowed(uri) {
			oauthErrorReason(w, 400, "invalid_redirect_uri", "register:redirect_not_allowed")
			return
		}
	}
	if in.Grants == nil {
		in.Grants = []string{"authorization_code"}
	}
	if !slices.Contains(in.Grants, "authorization_code") || len(in.Grants) > 2 ||
		(len(in.Grants) == 2 && !slices.Contains(in.Grants, "refresh_token")) {
		oauthErrorReason(w, 400, "invalid_client_metadata", "register:bad_grants")
		return
	}
	if in.Name == "" {
		in.Name = "Conector MCP"
	}
	none := "none"
	in.Auth = &none
	in.Responses = []string{"code"}
	out := registered{in, randomSecret()}
	uris, _ := json.Marshal(in.Redirects)
	b.flowMu.Lock()
	defer b.flowMu.Unlock()
	now := time.Now()
	protected := b.openClients(now)
	ctx := r.Context()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `DELETE FROM grants WHERE expires<=?`, now.Unix())
	if err == nil {
		_, err = tx.ExecContext(ctx, expireClients+` AND audience=?`, now.Add(-time.Hour).Unix(), protected, audience)
	}
	var count int
	if err == nil {
		err = tx.QueryRowContext(ctx, `SELECT count(*) FROM clients c WHERE c.audience=? AND NOT EXISTS(SELECT 1 FROM grants WHERE client=c.id)`, audience).Scan(&count)
	}
	if err == nil && count >= limit {
		row, e := tx.ExecContext(ctx, `DELETE FROM clients WHERE id IN (SELECT c.id FROM clients c JOIN client_pending p ON p.client=c.id WHERE c.audience=? AND NOT EXISTS(SELECT 1 FROM grants WHERE client=c.id) AND c.id NOT IN (SELECT value FROM json_each(?)) ORDER BY p.created,p.rowid LIMIT ?)`, audience, protected, count-limit+1)
		err = e
		if err == nil {
			if n, _ := row.RowsAffected(); n != int64(count-limit+1) {
				w.Header().Set("Retry-After", "60")
				oauthError(w, 429, "temporarily_unavailable")
				return
			}
		}
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO clients(id,name,redirects,refresh,audience) VALUES(?,?,?,?,?)`, out.ID, in.Name, string(uris), slices.Contains(in.Grants, "refresh_token"), audience)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO client_pending(client,created) VALUES(?,?)`, out.ID, now.Unix())
	}
	if err != nil || tx.Commit() != nil {
		oauthError(w, 500, "server_error")
		return
	}
	sendJSON(w, 201, out)
}

var verifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
var refreshLimited = errors.New("refresh rate limited")
var invalidGrant = errors.New("invalid grant")

func validChallenge(raw string) bool {
	if !secretPattern.MatchString(raw) {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	return err == nil
}

func (b *broker) token(w http.ResponseWriter, r *http.Request) {
	q, ok := readForm(r)
	if !ok {
		oauthErrorReason(w, 400, "invalid_request", "token:bad_form")
		return
	}
	if r.Header.Get("Authorization") != "" {
		oauthErrorReason(w, 400, "invalid_request", "token:has_auth_header")
		return
	}
	if q.Get("client_secret") != "" {
		oauthErrorReason(w, 400, "invalid_request", "token:has_client_secret")
		return
	}
	if q.Has("resource") && q.Get("resource") != b.connector(r.Context()).resource() {
		oauthErrorReason(w, 400, "invalid_target", "token:resource_mismatch")
		return
	}
	client := q.Get("client_id")
	if !secretPattern.MatchString(client) {
		oauthErrorReason(w, 400, "invalid_client", "token:bad_client_id")
		return
	}
	var out tokens
	var err error
	switch q.Get("grant_type") {
	case "authorization_code":
		out, err = b.redeem(r.Context(), client, q.Get("code"), q.Get("redirect_uri"), q.Get("code_verifier"))
	case "refresh_token":
		out, err = b.rotate(r.Context(), client, q.Get("refresh_token"))
	default:
		oauthErrorReason(w, 400, "unsupported_grant_type", "token:unsupported_grant")
		return
	}
	if errors.Is(err, refreshLimited) {
		w.Header().Set("Retry-After", "10")
		oauthError(w, 429, "temporarily_unavailable")
		return
	}
	if errors.Is(err, invalidGrant) || errors.Is(err, sql.ErrNoRows) {
		oauthErrorReason(w, 400, "invalid_grant", "token:invalid_grant")
		return
	}
	if err != nil {
		oauthError(w, 500, "server_error")
		return
	}
	sendJSON(w, 200, out)
}

func (b *broker) redeem(ctx context.Context, client, code, redirectURI, verifier string) (tokens, error) {
	if !secretPattern.MatchString(code) || !verifierPattern.MatchString(verifier) || !b.redirectAllowed(redirectURI) {
		return tokens{}, invalidGrant
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return tokens{}, err
	}
	defer tx.Rollback()
	now := time.Now()
	var grant, expected string
	var refresh bool
	err = tx.QueryRowContext(ctx, `SELECT g.id,c.challenge,cl.refresh FROM codes c JOIN grants g ON c.grant_id=g.id JOIN clients cl ON g.client=cl.id
  WHERE c.hash=? AND g.client=? AND c.redirect=? AND g.expires>? AND cl.audience=?`, digest(code), client, redirectURI, now.Unix(), b.connector(ctx).resource()).Scan(&grant, &expected, &refresh)
	if err != nil {
		return tokens{}, err
	}
	if subtle.ConstantTimeCompare([]byte(challenge(verifier)), []byte(expected)) != 1 {
		return tokens{}, invalidGrant
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM codes WHERE hash=?`, digest(code)); err != nil {
		return tokens{}, err
	}
	ttl := accessTTL
	if refresh {
		ttl = refreshTTL
	}
	expires := now.Add(ttl).Unix()
	if _, err = tx.ExecContext(ctx, `UPDATE grants SET expires=? WHERE id=?`, expires, grant); err != nil {
		return tokens{}, err
	}
	out, err := issue(ctx, tx, grant, refresh, now, expires)
	if err != nil {
		return tokens{}, err
	}
	return out, tx.Commit()
}

func (b *broker) rotate(ctx context.Context, client, secret string) (tokens, error) {
	if !secretPattern.MatchString(secret) {
		return tokens{}, invalidGrant
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return tokens{}, err
	}
	defer tx.Rollback()
	now := time.Now()
	var grant string
	var expires int64
	var used bool
	err = tx.QueryRowContext(ctx, `SELECT g.id,g.expires,t.used FROM tokens t JOIN grants g ON t.grant_id=g.id JOIN clients cl ON cl.id=g.client
  WHERE t.hash=? AND t.kind='refresh' AND t.expires>? AND g.client=? AND g.expires>? AND cl.audience=?`, digest(secret), now.Unix(), client, now.Unix(), b.connector(ctx).resource()).Scan(&grant, &expires, &used)
	if err != nil {
		return tokens{}, err
	}
	if used {
		// Commit the cascade before returning invalid_grant. This removes every token and link.
		if _, err = tx.ExecContext(ctx, `DELETE FROM grants WHERE id=?`, grant); err != nil {
			return tokens{}, err
		}
		if err = tx.Commit(); err != nil {
			return tokens{}, err
		}
		return tokens{}, invalidGrant
	}
	limit, err := tx.ExecContext(ctx, `INSERT INTO refreshed_grants(grant_id,last) VALUES(?,?) ON CONFLICT(grant_id) DO UPDATE SET last=excluded.last WHERE refreshed_grants.last<=excluded.last-10000`, grant, now.UnixMilli())
	if err != nil {
		return tokens{}, err
	}
	if n, _ := limit.RowsAffected(); n != 1 {
		return tokens{}, refreshLimited
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tokens SET used=1,expires=MIN(expires,?) WHERE hash=?`, now.Add(7*24*time.Hour).Unix(), digest(secret)); err != nil {
		return tokens{}, err
	}
	// The connection lasts while it is used: each refresh extends the grant,
	// so the Duet never has to connect again just because time passed.
	expires = max(expires, now.Add(refreshTTL).Unix())
	if _, err = tx.ExecContext(ctx, `UPDATE grants SET expires=? WHERE id=?`, expires, grant); err != nil {
		return tokens{}, err
	}
	out, err := issue(ctx, tx, grant, true, now, expires)
	if err != nil {
		return tokens{}, err
	}
	return out, tx.Commit()
}

func issue(ctx context.Context, tx *sql.Tx, grant string, refresh bool, now time.Time, expires int64) (tokens, error) {
	accessExpires := min(now.Add(accessTTL).Unix(), expires)
	out := tokens{Access: randomSecret(), Type: "Bearer", Scope: scope, ExpiresIn: int(accessExpires - now.Unix())}
	if _, err := tx.ExecContext(ctx, `INSERT INTO tokens(hash,grant_id,kind,expires) VALUES (?,?,'access',?)`, digest(out.Access), grant, accessExpires); err != nil {
		return tokens{}, err
	}
	if refresh {
		out.Refresh = randomSecret()
		if _, err := tx.ExecContext(ctx, `INSERT INTO tokens(hash,grant_id,kind,expires) VALUES (?,?,'refresh',?)`, digest(out.Refresh), grant, expires); err != nil {
			return tokens{}, err
		}
	}
	return out, nil
}
