package megamind

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pocketbase/pocketbase/core"
)

func directoryLoginURL() string {
	if directoryAccountLogin() {
		return companyAPIPrefix() + "/auth/oidc/start"
	}
	return ""
}

const oidcCookie = "__Secure-mm-oidc"

var oidcComplete = template.Must(template.New("complete").Parse(`<!doctype html><meta charset="utf-8"><title>Megamind</title><script nonce="{{.Nonce}}">localStorage.setItem("pocketbase_auth", JSON.stringify({token:{{.Token}},record:{{.Record}}}));location.replace("/");</script>`))

type hubOIDCDiscovery struct {
	Issuer        string `json:"issuer"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
}

func (v *directoryVerifier) oidcConfig(e *core.RequestEvent) (hubOIDCDiscovery, string, error) {
	var d hubOIDCDiscovery
	issuer, err := directoryIssuer()
	if err != nil {
		return d, "", err
	}
	origin, err := url.Parse(BaseURL())
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return d, "", errors.New("invalid hub origin")
	}
	if err := v.fetch(e.Request.Context(), issuer+"/.well-known/openid-configuration", &d); err != nil {
		return d, "", err
	}
	base, _ := url.Parse(issuer)
	for _, endpoint := range []string{d.Authorization, d.Token} {
		target, err := url.Parse(endpoint)
		if err != nil || d.Issuer != issuer || target.Host != base.Host || target.Scheme != base.Scheme || target.User != nil || target.Fragment != "" || target.RawQuery != "" {
			return d, "", errors.New("invalid OIDC discovery")
		}
	}
	return d, origin.String() + companyAPIPrefix() + "/auth/oidc/callback", nil
}

func (v *directoryVerifier) oidcStart(e *core.RequestEvent) error {
	if !directoryAccountLogin() {
		return omniError(e, "not_found")
	}
	d, cb, err := v.oidcConfig(e)
	if err != nil {
		return directoryError(503, "upstream_unavailable", "Login Megamind indisponível.").write(e)
	}
	state, nonce, verifier := omniOAuthSecret(), omniOAuthSecret(), omniOAuthSecret()
	sum := sha256.Sum256([]byte(verifier))
	http.SetCookie(e.Response, &http.Cookie{Name: oidcCookie, Value: strings.Join([]string{state, nonce, verifier}, "."), Path: companyAPIPrefix() + "/auth/oidc/callback", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 300})
	q := url.Values{"response_type": {"code"}, "scope": {"openid"}, "client_id": {"hub-" + Tenant()}, "redirect_uri": {cb}, "state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}
	return e.Redirect(http.StatusFound, d.Authorization+"?"+q.Encode())
}

func (v *directoryVerifier) oidcCallback(e *core.RequestEvent) error {
	if !directoryAccountLogin() {
		return omniError(e, "not_found")
	}
	invalid := directoryError(401, "invalid_login", "Não foi possível concluir o login Megamind.")
	cookie, err := e.Request.Cookie(oidcCookie)
	http.SetCookie(e.Response, &http.Cookie{Name: oidcCookie, Path: companyAPIPrefix() + "/auth/oidc/callback", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	if err != nil {
		return invalid.write(e)
	}
	parts := strings.Split(cookie.Value, ".")
	q := e.Request.URL.Query()
	if len(parts) != 3 || !omniOAuthValidSecret(parts[0]) || !omniOAuthValidSecret(parts[1]) || !omniOAuthValidSecret(parts[2]) || len(q["state"]) != 1 || subtle.ConstantTimeCompare([]byte(parts[0]), []byte(q.Get("state"))) != 1 || len(q["code"]) != 1 || q.Get("code") == "" || len(q.Get("code")) > 2048 || q.Has("error") {
		return invalid.write(e)
	}
	d, callback, err := v.oidcConfig(e)
	if err != nil {
		return directoryError(503, "upstream_unavailable", "Login Megamind indisponível.").write(e)
	}
	client := "hub-" + Tenant()
	form := url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "client_id": {client}, "redirect_uri": {callback}, "code_verifier": {parts[2]}}
	req, err := http.NewRequestWithContext(e.Request.Context(), http.MethodPost, d.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return invalid.write(e)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var tokens struct {
		IDToken string `json:"id_token"`
	}
	if err := v.fetchJSON(req, &tokens); err != nil || len(tokens.IDToken) > 8192 {
		return invalid.write(e)
	}
	claims := struct {
		jwt.RegisteredClaims
		Azp   string `json:"azp"`
		Nonce string `json:"nonce"`
	}{}
	_, err = jwt.ParseWithClaims(tokens.IDToken, &claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if kid == "" || len(kid) > 200 || t.Header["typ"] == "megamind-exchange+jwt" || claims.Azp != client || len(claims.Audience) != 1 || claims.Audience[0] != client || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(parts[1])) != 1 || !directoryAccount.MatchString(claims.Subject) {
			return nil, errors.New("invalid ID token claims")
		}
		return v.key(e.Request.Context(), d.Issuer, kid)
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(d.Issuer), jwt.WithAudience(client), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	if err != nil {
		return invalid.write(e)
	}
	var user *core.Record
	var token string
	err = e.App.RunInTransaction(func(tx core.App) error {
		if disabled, err := directoryDisabled(tx); err != nil {
			return err
		} else if disabled {
			return omniFail("forbidden")
		}
		if !time.Now().Before(claims.ExpiresAt.Time) {
			return errors.New("expired ID token")
		}
		member, err := directoryFind(tx, "account", claims.Subject)
		if err != nil || member.GetString("state") != "active" {
			return omniFail("not_a_member")
		}
		user, err = tx.FindRecordById("users", member.GetString("user"))
		if err != nil {
			return err
		}
		token, err = user.NewAuthToken()
		return err
	})
	if f, ok := err.(*omniFailure); ok {
		return omniWriteError(e, f)
	}
	if err != nil {
		return invalid.write(e)
	}
	nonce := omniOAuthSecret()
	h := e.Response.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	var body strings.Builder
	if err := oidcComplete.Execute(&body, map[string]any{"Token": token, "Record": user.PublicExport(), "Nonce": nonce}); err != nil {
		return err
	}
	return e.HTML(200, body.String())
}
