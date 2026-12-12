package megamind

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

var directoryHash = regexp.MustCompile(`^[a-f0-9]{64}$`)

type directoryVerifier struct {
	mu           sync.Mutex
	cachedIssuer string
	keys         map[string]ed25519.PublicKey
	expires      time.Time
	// Bound unknown-kid refreshes, including parallel requests using random kids.
	unknownRefresh time.Time
	client         *http.Client
}

func newDirectoryVerifier() *directoryVerifier {
	return &directoryVerifier{client: &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (v *directoryVerifier) fetch(ctx context.Context, endpoint string, data any) error {
	r, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return err
	}
	return v.fetchJSON(r, data)
}

func (v *directoryVerifier) fetchJSON(r *http.Request, data any) error {
	res, err := v.client.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("issuer returned a non-200 response")
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 64<<10))
	if err := dec.Decode(data); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid issuer response")
	}
	return nil
}
func (v *directoryVerifier) key(ctx context.Context, issuer, kid string) (ed25519.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	fresh := v.cachedIssuer == issuer && now.Before(v.expires)
	if fresh {
		if key := v.keys[kid]; key != nil {
			return key, nil
		}
		if now.Before(v.unknownRefresh) {
			return nil, errors.New("unknown assertion kid")
		}
		v.unknownRefresh = now.Add(5 * time.Second)
	}
	var discovery struct {
		Issuer string `json:"issuer"`
		JWKS   string `json:"jwks_uri"`
	}
	if err := v.fetch(ctx, issuer+"/.well-known/openid-configuration", &discovery); err != nil {
		return nil, err
	}
	origin, _ := url.Parse(issuer)
	target, err := url.Parse(discovery.JWKS)
	if err != nil || discovery.Issuer != issuer || target.Scheme != origin.Scheme || target.Host != origin.Host || target.User != nil || target.Fragment != "" {
		return nil, errors.New("invalid issuer discovery")
	}
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Alg string `json:"alg"`
			Use string `json:"use"`
		} `json:"keys"`
	}
	if err := v.fetch(ctx, discovery.JWKS, &jwks); err != nil {
		return nil, err
	}
	keys := make(map[string]ed25519.PublicKey)
	for _, k := range jwks.Keys {
		if k.Kid == "" || k.Kty != "OKP" || k.Crv != "Ed25519" || (k.Alg != "" && k.Alg != "EdDSA") || (k.Use != "" && k.Use != "sig") {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			continue
		}
		if keys[k.Kid] != nil {
			return nil, errors.New("duplicate assertion kid")
		}
		keys[k.Kid] = ed25519.PublicKey(raw)
	}
	v.cachedIssuer, v.keys, v.expires = issuer, keys, now.Add(10*time.Minute)
	if keys[kid] == nil {
		return nil, errors.New("unknown assertion kid")
	}
	return keys[kid], nil
}

type directoryAssertion struct {
	jwt.RegisteredClaims
	Azp               string `json:"azp"`
	MembershipRev     int64  `json:"membership_rev"`
	SessionGeneration *int64 `json:"session_generation"`
	Purpose           string `json:"purpose"`
	CNF               struct {
		Hash string `json:"credential_hash"`
	} `json:"cnf"`
}

func directoryIssuer() (string, error) {
	issuer := strings.TrimSpace(os.Getenv("MEGAMIND_DIRECTORY_URL"))
	if issuer == "" {
		issuer = strings.TrimSpace(os.Getenv("MEGAMIND_SITE_ISSUER"))
	}
	origin, err := url.Parse(issuer)
	if err != nil || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || origin.Path != "" {
		return "", errors.New("invalid site issuer configuration")
	}
	local := origin.Hostname() == "127.0.0.1" || origin.Hostname() == "::1"
	if origin.Scheme != "https" && !(origin.Scheme == "http" && local && Env("ALLOW_LOCAL_HTTP") == "1") {
		return "", errors.New("issuer must use HTTPS")
	}
	return issuer, nil
}

func (v *directoryVerifier) assertion(ctx context.Context, token, hash string) (*directoryAssertion, error) {
	issuer, err := directoryIssuer()
	if err != nil {
		return nil, err
	}
	claims := new(directoryAssertion)
	_, err = jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		// Don't fetch keys for obviously invalid assertions.
		if t.Header["typ"] != "megamind-exchange+jwt" || kid == "" || len(kid) > 200 || claims.Issuer != issuer || len(claims.Audience) != 1 || claims.Audience[0] != "hub:"+Tenant() || claims.Azp != "megamind-app" || claims.Purpose != "device_exchange" || claims.MembershipRev < 1 || claims.SessionGeneration == nil || *claims.SessionGeneration < 0 || claims.CNF.Hash != hash || !directoryAccount.MatchString(claims.Subject) || claims.ID == "" || len(claims.ID) > 128 {
			return nil, errors.New("invalid exchange claims")
		}
		return v.key(ctx, issuer, kid)
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(issuer), jwt.WithAudience("hub:"+Tenant()), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	return claims, err
}

type directoryExchangeResult struct {
	Device string `db:"device" json:"device_id"`
	User   string `db:"user" json:"user"`
	Role   string `db:"role" json:"role"`
}

func (v *directoryVerifier) exchange(e *core.RequestEvent) error {
	if !directoryAccountLogin() && !directoryEnforced(e.App) {
		return directoryFeatureDisabled(e, "account_login", "MEGAMIND_ACCOUNT_LOGIN")
	}
	var in struct {
		Assertion string `json:"assertion"`
		Hash      string `json:"credential_hash"`
		Label     string `json:"label"`
	}
	invalid := directoryError(401, "invalid_assertion", "Invalid exchange assertion.")
	if omniDecode(e, &in) != nil || len(in.Assertion) > 8192 || !directoryHash.MatchString(in.Hash) {
		return invalid.write(e)
	}
	claims, err := v.assertion(e.Request.Context(), in.Assertion, in.Hash)
	if err != nil {
		return invalid.write(e)
	}
	var reply directoryReply
	err = e.App.RunInTransaction(func(tx core.App) error {
		if disabled, err := directoryDisabled(tx); err != nil {
			return err
		} else if disabled {
			return omniFail("forbidden")
		}
		now := time.Now()
		if !now.Before(claims.ExpiresAt.Time) {
			reply = invalid
			return nil
		}
		member, err := directoryFind(tx, "account", claims.Subject)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if member == nil || member.GetString("state") != "active" {
			// The directory E2E client pins the legacy membership refusal.
			reply = directorySignedError(403, "not_a_member", "An active membership is required.")
			return nil
		}
		var sessionFloor, memberFloor int64
		err = tx.DB().NewQuery(`SELECT session_floor,membership_floor FROM mm_directory_epochs WHERE account={:account}`).Bind(dbx.Params{"account": claims.Subject}).Row(&sessionFloor, &memberFloor)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if claims.MembershipRev > directoryView(member).Rev || claims.MembershipRev <= memberFloor || *claims.SessionGeneration < sessionFloor {
			reply = invalid
			return nil
		}
		var first struct {
			directoryExchangeResult
			Hash    string `db:"hash"`
			Account string `db:"account"`
		}
		p := dbx.Params{"jti": claims.ID, "hash": in.Hash, "account": claims.Subject, "cutoff": now.Add(-time.Hour).Unix()}
		err = tx.DB().NewQuery(`SELECT device,user,role,hash,account FROM mm_directory_exchanges WHERE jti={:jti}`).Bind(p).One(&first)
		if err == nil {
			if first.Hash != in.Hash || first.Account != claims.Subject {
				reply = directoryError(409, "assertion_used", "This assertion was already consumed.")
			} else {
				reply = directoryJSON(200, first.directoryExchangeResult)
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if !omniLabel(in.Label) {
			reply = directoryError(400, "invalid_request", "Invalid device label.")
			return nil
		}
		var count int
		if err := tx.DB().NewQuery(`SELECT count(*) FROM mm_directory_exchanges WHERE account={:account} AND issued>{:cutoff}`).Bind(p).Row(&count); err != nil {
			return err
		}
		if count >= 10 {
			e.Response.Header().Set("Retry-After", "3600")
			reply = directoryError(429, "rate_limited", "Too many device exchanges.")
			return nil
		}
		if err := tx.DB().NewQuery(`SELECT (SELECT count(*) FROM mm_devices WHERE credential_hash={:hash} OR previous_credential_hash={:hash}) + (SELECT count(*) FROM mm_device_enrollments WHERE credential_hash={:hash})`).Bind(p).Row(&count); err != nil {
			return err
		}
		if count > 0 {
			reply = directoryError(409, "credential_conflict", "This credential is already reserved.")
			return nil
		}
		userID := member.GetString("user")
		if _, err := tx.FindRecordById("users", userID); err != nil {
			return err
		}
		col, err := tx.FindCollectionByNameOrId("mm_devices")
		if err != nil {
			return err
		}
		device := core.NewRecord(col)
		device.Set("owner", userID)
		device.Set("label", in.Label)
		device.Set("credential_hash", in.Hash)
		device.Set("source", "exchange")
		device.Set("created_at", now)
		device.Set("expires_at", now.Add(365*24*time.Hour))
		if err := tx.Save(device); err != nil {
			return err
		}
		role := member.GetString("role")
		p["device"], p["user"], p["role"], p["issued"] = device.Id, userID, role, now.Unix()
		if _, err := tx.DB().NewQuery(`INSERT INTO mm_directory_exchanges (jti,account,hash,device,user,role,issued) VALUES ({:jti},{:account},{:hash},{:device},{:user},{:role},{:issued})`).Bind(p).Execute(); err != nil {
			return err
		}
		reply = directoryJSON(200, directoryExchangeResult{device.Id, userID, role})
		return nil
	})
	if err != nil {
		e.App.Logger().Error("device exchange failed", "error", err)
		return directoryError(503, "upstream_unavailable", "Device exchange unavailable.").write(e)
	}
	return reply.write(e)
}
