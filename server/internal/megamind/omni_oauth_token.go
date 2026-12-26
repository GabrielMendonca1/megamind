package megamind

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/url"
	"regexp"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const (
	omniOAuthAccessTTL  = time.Hour
	omniOAuthRefreshTTL = 90 * 24 * time.Hour
)

var (
	errOmniOAuthGrant = errors.New("invalid OAuth grant")
	omniOAuthVerifier = regexp.MustCompile(`^[a-zA-Z0-9._~-]{43,128}$`)
)

type omniOAuthTokens struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token,omitempty"`
	Type      string `json:"token_type"`
	ExpiresIn int    `json:"expires_in"`
	Scope     string `json:"scope"`
}

func (o *omniOAuth) token(e *core.RequestEvent) error {
	e.Response.Header().Set("Pragma", "no-cache")
	if !o.rate.rate(e, []string{"token:" + omniIP(e)}, []int{120}) {
		return omniOAuthError(e, 429, "temporarily_unavailable")
	}
	q, ok := omniOAuthForm(e)
	if !ok || q.Has("client_secret") || e.Request.Header.Get("Authorization") != "" {
		return omniOAuthError(e, 400, "invalid_request")
	}
	u := omniOAuthEndpoints(e.App)
	if !omniOAuthResourceMatches(q, u.resource) {
		return omniOAuthError(e, 400, "invalid_target")
	}
	client, err := omniOAuthClient(e.App, q.Get("client_id"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errOmniOAuthGrant) {
			return omniOAuthError(e, 400, "invalid_client")
		}
		return omniOAuthError(e, 500, "server_error")
	}
	var tokens omniOAuthTokens
	switch q.Get("grant_type") {
	case "authorization_code":
		err = e.App.RunInTransaction(func(tx core.App) error {
			tokens, err = omniOAuthRedeem(tx, client, u.resource, q)
			return err
		})
	case "refresh_token":
		if !client.GetBool("allow_refresh") {
			return omniOAuthError(e, 400, "unauthorized_client")
		}
		err = e.App.RunInTransaction(func(tx core.App) error {
			tokens, err = omniOAuthRefresh(tx, client, u.resource, q.Get("refresh_token"))
			return err
		})
	default:
		return omniOAuthError(e, 400, "unsupported_grant_type")
	}
	// A replay commits the family revocation, but never returns tokens.
	if errors.Is(err, errOmniOAuthGrant) || tokens.Access == "" && err == nil {
		return omniOAuthError(e, 400, "invalid_grant")
	}
	if err != nil {
		return omniOAuthError(e, 500, "server_error")
	}
	return e.JSON(200, tokens)
}

func omniOAuthGrant(app core.App, collection, secret string, client *core.Record, resource string) (*core.Record, error) {
	if !omniOAuthValidSecret(secret) {
		return nil, errOmniOAuthGrant
	}
	r, err := app.FindFirstRecordByFilter(collection, "secret_hash = {:hash}", dbx.Params{"hash": omniHash(secret)})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errOmniOAuthGrant
	}
	if err != nil {
		return nil, err
	}
	if r.GetString("client") != client.Id || r.GetString("resource") != resource || omniExpired(r, "expires_at") {
		return nil, errOmniOAuthGrant
	}
	return r, nil
}

func omniOAuthRedeem(tx core.App, client *core.Record, resource string, q url.Values) (omniOAuthTokens, error) {
	var empty omniOAuthTokens
	verifier := q.Get("code_verifier")
	if !omniOAuthVerifier.MatchString(verifier) || !omniOAuthRedirectAllowed(tx, q.Get("redirect_uri")) {
		return empty, errOmniOAuthGrant
	}
	code, err := omniOAuthGrant(tx, "mm_oauth_codes", q.Get("code"), client, resource)
	if err != nil {
		return empty, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if code.GetString("redirect_uri") != q.Get("redirect_uri") ||
		subtle.ConstantTimeCompare([]byte(code.GetString("challenge")), []byte(challenge)) != 1 {
		return empty, errOmniOAuthGrant
	}
	owner := code.GetString("owner")
	if _, f := omniCurrentUser(tx, owner); f != nil {
		return empty, errOmniOAuthGrant
	}
	now := time.Now()
	device, err := omniOAuthDevice(tx, client, owner, connectorLabel(client.GetString("client_name")), resource, now)
	if err != nil {
		return empty, err
	}
	if err := tx.Delete(code); err != nil {
		return empty, err
	}
	var refreshExpiry time.Time
	if client.GetBool("allow_refresh") {
		refreshExpiry = now.Add(omniOAuthRefreshTTL)
	}
	return omniOAuthIssue(tx, client, device, resource, now, refreshExpiry)
}

// omniOAuthDevice is the unsaved device of a client that acts for owner.
func omniOAuthDevice(tx core.App, client *core.Record, owner, label, audience string, now time.Time) (*core.Record, error) {
	device, err := newRecord(tx, "mm_devices")
	if err != nil {
		return nil, err
	}
	device.Set("created_at", now)
	device.Set("owner", owner)
	device.Set("label", label)
	device.Set("source", "oauth")
	device.Set("oauth_audience", audience)
	device.Set("oauth_client", client.Id)
	return device, nil
}

func omniOAuthRefresh(tx core.App, client *core.Record, resource, secret string) (omniOAuthTokens, error) {
	var empty omniOAuthTokens
	r, err := omniOAuthGrant(tx, "mm_oauth_refresh", secret, client, resource)
	if err != nil {
		return empty, err
	}
	device, err := tx.FindRecordById("mm_devices", r.GetString("device"))
	if errors.Is(err, sql.ErrNoRows) {
		return empty, errOmniOAuthGrant
	}
	if err != nil {
		return empty, err
	}
	if !device.GetDateTime("revoked_at").IsZero() || device.GetString("source") != "oauth" ||
		!omniDeviceAllows(device, resource) || device.GetString("oauth_client") != client.Id {
		return empty, errOmniOAuthGrant
	}
	now := time.Now()
	if !r.GetDateTime("used_at").IsZero() {
		device.Set("revoked_at", now)
		return empty, tx.Save(device)
	}
	if _, f := omniCurrentUser(tx, device.GetString("owner")); f != nil {
		return empty, errOmniOAuthGrant
	}
	r.Set("used_at", now)
	if err := tx.Save(r); err != nil {
		return empty, err
	}
	refreshExpiry := r.GetDateTime("expires_at").Time()
	if omniOwnerGrantLive(tx, device.GetString("owner"), client.GetString("client_id")) {
		// A connection with the owner grant lasts until the person disconnects:
		// each use extends it, so nobody has to connect again to renew it.
		refreshExpiry = now.Add(omniOAuthRefreshTTL)
	}
	return omniOAuthIssue(tx, client, device, resource, now, refreshExpiry)
}

func omniOAuthIssue(tx core.App, client, device *core.Record, resource string, now, refreshExpiry time.Time) (omniOAuthTokens, error) {
	ttl := omniOAuthAccessTTL
	if !refreshExpiry.IsZero() {
		ttl = min(ttl, refreshExpiry.Sub(now))
	}
	// Requested scopes do not change the grant: the token uses the consenting
	// user's existing MCP permissions, not privileges from the OAuth client.
	tokens := omniOAuthTokens{Access: omniOAuthSecret(), Type: "Bearer", ExpiresIn: int(ttl / time.Second), Scope: omniOAuthScope}
	device.Set("credential_hash", omniHash(tokens.Access))
	device.Set("expires_at", now.Add(ttl))
	device.Set("previous_credential_hash", "")
	device.Set("previous_valid_until", "")
	device.Set("rotation_nonce", "")
	if err := tx.Save(device); err != nil {
		return omniOAuthTokens{}, err
	}
	if err := omniOAuthTouchClient(tx, client.Id, now); err != nil {
		return omniOAuthTokens{}, err
	}
	if refreshExpiry.IsZero() {
		return tokens, nil
	}
	r, err := newRecord(tx, "mm_oauth_refresh")
	if err != nil {
		return omniOAuthTokens{}, err
	}
	tokens.Refresh = omniOAuthSecret()
	r.Set("secret_hash", omniHash(tokens.Refresh))
	r.Set("client", client.Id)
	r.Set("device", device.Id)
	r.Set("resource", resource)
	r.Set("expires_at", refreshExpiry)
	return tokens, tx.Save(r)
}
