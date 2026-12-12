package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/agentfiles"
)

// ClientID is the desktop OIDC client (contract §2.1).
const ClientID = "megamind-app"

// LoginTimeout bounds the wait for the browser callback.
const LoginTimeout = 3 * time.Minute

const loginExchangeTimeout = 30 * time.Second

// loginConfirmTimeout bounds the caller's confirmation (account lookup,
// vault write, enrollment) so sign-in never stays pending forever.
const loginConfirmTimeout = 2 * time.Minute

// Tokens is a site session. Access tokens are opaque and short-lived.
type Tokens struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresIn    float64   `json:"expires_in"`
	IDToken      string    `json:"id_token,omitempty"`
	ExpiresAt    time.Time `json:"-"`
}

type discovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

type jwk struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Alg string `json:"alg"`
}

// OIDC is the megamind-app PKCE client.
type OIDC struct {
	Issuer string
	HTTP   *http.Client
	// Now is the clock (tests).
	Now func() time.Time

	exchangeTimeout time.Duration
	ConfirmTimeout  time.Duration // bounds the caller's confirmation; 0 = 2 min
	mu              sync.Mutex
	keys            []jwk
	keysExp         time.Time
}

// NewOIDC validates the issuer: a bare HTTPS origin.
func NewOIDC(issuer string, client *http.Client) (*OIDC, error) {
	u, err := SafeHTTPS(issuer)
	if err != nil || u.Scheme+"://"+u.Host != issuer || u.RawQuery != "" {
		return nil, errors.New("Megamind site must be a bare HTTPS origin, e.g. https://megamind.example")
	}
	return &OIDC{Issuer: issuer, HTTP: client, Now: time.Now, exchangeTimeout: loginExchangeTimeout, ConfirmTimeout: loginConfirmTimeout}, nil
}

func (o *OIDC) sameOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme+"://"+u.Host == o.Issuer && u.User == nil && u.Fragment == ""
}

func (o *OIDC) discover(ctx context.Context) (discovery, error) {
	var d discovery
	if err := do(ctx, o.HTTP, request{url: o.Issuer + "/.well-known/openid-configuration", out: &d}); err != nil {
		return d, err
	}
	if d.Issuer != o.Issuer || !o.sameOrigin(d.AuthorizationEndpoint) || !o.sameOrigin(d.TokenEndpoint) || !o.sameOrigin(d.JWKSURI) {
		return d, errors.New("invalid Megamind OIDC discovery")
	}
	return d, nil
}

func (o *OIDC) token(ctx context.Context, endpoint string, form url.Values) (Tokens, error) {
	form.Set("client_id", ClientID)
	var t Tokens
	if err := do(ctx, o.HTTP, request{method: http.MethodPost, url: endpoint, form: form, out: &t}); err != nil {
		return t, err
	}
	if t.AccessToken == "" || t.RefreshToken == "" || !(t.ExpiresIn > 0) {
		return t, errors.New("invalid Megamind token response")
	}
	// Round(0) drops the monotonic reading: macOS's monotonic clock stops
	// while the Mac sleeps, so a monotonic comparison would keep an expired
	// token "valid" after wake (2026-12-05 sign-out).
	t.ExpiresAt = o.Now().Round(0).Add(time.Duration(t.ExpiresIn * float64(time.Second)))
	return t, nil
}

// Refresh rotates the refresh token. The caller must treat the old token as
// spent the moment this is called (contract §2.3).
func (o *OIDC) Refresh(ctx context.Context, refresh string) (Tokens, error) {
	d, err := o.discover(ctx)
	if err != nil {
		return Tokens{}, err
	}
	return o.token(ctx, d.TokenEndpoint, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
}

func random() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// SignIn runs the loopback PKCE flow (RFC 8252). open receives the
// authorization URL once the callback listener is up; it normally launches
// the system browser. If supplied, confirm finishes committing the sign-in
// before the browser can show success.
func (o *OIDC) SignIn(ctx context.Context, open func(authorizeURL string) error, confirm func(context.Context, string, Tokens) error) (account string, tokens Tokens, err error) {
	d, err := o.discover(ctx)
	if err != nil {
		return "", Tokens{}, err
	}
	verifier, state, nonce := random(), random(), random()
	challenge := sha256.Sum256([]byte(verifier))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", Tokens{}, err
	}
	host := listener.Addr().String()
	redirect := "http://" + host + "/callback"
	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	// outcome carries the final result of the sign-in back to the
	// browser tab, so the page says whether sign-in actually worked.
	outcome := make(chan error, 1)
	var once sync.Once
	finish := func(r result) bool {
		won := false
		once.Do(func() { won = true; done <- r })
		return won
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		matches := r.Method == http.MethodGet && r.Host == host && r.URL.Path == "/callback" && q.Get("state") == state
		code := q.Get("code")
		if !matches {
			callbackPage(w, http.StatusBadRequest, callbackInvalid)
			return
		}
		if code == "" {
			finish(result{err: errors.New("Megamind sign-in did not complete")})
			callbackPage(w, http.StatusBadRequest, callbackFailed)
			return
		}
		if !finish(result{code: code}) {
			callbackPage(w, http.StatusOK, callbackPending)
			return
		}
		wait := time.NewTimer(CallbackWait)
		defer wait.Stop()
		select {
		case err := <-outcome:
			if err != nil && !IsSignedInWarning(err) {
				callbackPage(w, http.StatusBadRequest, callbackFailed)
				return
			}
			callbackPage(w, http.StatusOK, callbackDone)
		case <-wait.C:
			callbackPage(w, http.StatusOK, callbackPending)
		case <-r.Context().Done():
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	defer func() {
		select {
		case outcome <- err:
		default:
		}
	}()
	auth, _ := url.Parse(d.AuthorizationEndpoint)
	q := auth.Query()
	for k, v := range map[string]string{
		"client_id": ClientID, "response_type": "code", "scope": "openid", "redirect_uri": redirect,
		"state": state, "nonce": nonce, "code_challenge_method": "S256",
		"code_challenge": base64.RawURLEncoding.EncodeToString(challenge[:]),
	} {
		q.Set(k, v)
	}
	auth.RawQuery = q.Encode()
	if err := open(auth.String()); err != nil {
		return "", Tokens{}, fmt.Errorf("could not open the browser: %w", err)
	}
	timer := time.NewTimer(LoginTimeout)
	defer timer.Stop()
	var r result
	select {
	case r = <-done:
	case <-timer.C:
		return "", Tokens{}, errors.New("Megamind sign-in timed out")
	case <-ctx.Done():
		return "", Tokens{}, ctx.Err()
	}
	if r.err != nil {
		return "", Tokens{}, r.err
	}
	timeout := o.exchangeTimeout
	if timeout <= 0 {
		timeout = loginExchangeTimeout
	}
	exchangeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tokens, err = o.token(exchangeCtx, d.TokenEndpoint, url.Values{"grant_type": {"authorization_code"}, "code": {r.code}, "redirect_uri": {redirect}, "code_verifier": {verifier}})
	if err != nil {
		return "", Tokens{}, err
	}
	if tokens.IDToken == "" {
		return "", Tokens{}, errors.New("missing Megamind ID token")
	}
	account, err = o.verifyIDToken(exchangeCtx, d.JWKSURI, tokens.IDToken, nonce)
	cancel()
	if err == nil && confirm != nil {
		err = o.runConfirm(ctx, confirm, account, tokens)
	}
	return account, tokens, err
}

func (o *OIDC) jwks(ctx context.Context, uri string, force bool) ([]jwk, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !force && o.keys != nil && o.Now().Before(o.keysExp) {
		return o.keys, nil
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := do(ctx, o.HTTP, request{url: uri, out: &set}); err != nil {
		return nil, err
	}
	o.keys, o.keysExp = set.Keys, o.Now().Add(10*time.Minute)
	return o.keys, nil
}

func (o *OIDC) verifyIDToken(ctx context.Context, jwksURI, token, nonce string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("invalid Megamind ID token")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &header); err != nil || header.Alg != "EdDSA" || header.Kid == "" {
		return "", errors.New("invalid Megamind ID token header")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("invalid Megamind ID token signature")
	}
	find := func(force bool) (ed25519.PublicKey, error) {
		keys, err := o.jwks(ctx, jwksURI, force)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			if k.Kid == header.Kid && k.Kty == "OKP" && k.Crv == "Ed25519" && (k.Alg == "" || k.Alg == "EdDSA") {
				x, err := base64.RawURLEncoding.DecodeString(k.X)
				if err == nil && len(x) == ed25519.PublicKeySize {
					return ed25519.PublicKey(x), nil
				}
			}
		}
		return nil, nil
	}
	key, err := find(false)
	if err == nil && key == nil {
		key, err = find(true) // one refresh on an unknown kid
	}
	if err != nil {
		return "", err
	}
	if key == nil || !ed25519.Verify(key, []byte(parts[0]+"."+parts[1]), sig) {
		return "", errors.New("invalid Megamind ID token signature")
	}
	var claims struct {
		Iss   string          `json:"iss"`
		Sub   string          `json:"sub"`
		Aud   json.RawMessage `json:"aud"`
		Azp   string          `json:"azp"`
		Exp   float64         `json:"exp"`
		Nonce string          `json:"nonce"`
	}
	if err := decodeSegment(parts[1], &claims); err != nil {
		return "", errors.New("invalid Megamind ID token claims")
	}
	var audiences []string
	var single string
	if json.Unmarshal(claims.Aud, &single) == nil {
		audiences = []string{single}
	} else if json.Unmarshal(claims.Aud, &audiences) != nil {
		return "", errors.New("invalid Megamind ID token audience")
	}
	hasClient := false
	for _, a := range audiences {
		hasClient = hasClient || a == ClientID
	}
	if claims.Iss != o.Issuer || !hasClient || (len(audiences) > 1 && claims.Azp == "") || (claims.Azp != "" && claims.Azp != ClientID) ||
		claims.Exp <= float64(o.Now().Unix()) || claims.Nonce != nonce || !agentfiles.AccountID.MatchString(claims.Sub) {
		return "", errors.New("invalid Megamind ID token claims")
	}
	return claims.Sub, nil
}

func decodeSegment(s string, v any) error {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// CallbackWait bounds how long the browser tab waits for sign-in to finish
// before it shows a neutral "finishing in the terminal" page.
var CallbackWait = 15 * time.Second

type callbackState int

const (
	callbackDone callbackState = iota
	callbackPending
	callbackFailed
	callbackInvalid
)

// callbackPage renders the loopback landing page. It is self-contained (no
// network loads) and in Portuguese, like the site.
func callbackPage(w http.ResponseWriter, status int, st callbackState) {
	title, body, mark := "Você entrou no Megamind", "Pode fechar esta aba e voltar ao terminal.", "✓"
	switch st {
	case callbackPending:
		title, body, mark = "Quase lá", "Conclua a entrada no terminal. Pode fechar esta aba.", "…"
	case callbackFailed:
		title, body, mark = "Não foi possível entrar", "Volte ao terminal e rode mm login de novo.", "!"
	case callbackInvalid:
		title, body, mark = "Link de entrada inválido", "Este link não pertence a uma entrada em andamento. Rode mm login de novo.", "!"
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "close")
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	closeScript := ""
	if st == callbackDone {
		closeScript = `<script>history.replaceState(null,"","/");setTimeout(function(){window.close()},1500)</script>`
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="pt-BR"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s · Megamind</title>
<style>:root{color-scheme:light dark}body{margin:0;min-height:100vh;display:grid;place-items:center;font:16px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#f6f6f4;color:#1b1b1a}
main{max-width:26rem;padding:2.5rem 2rem;text-align:center}.m{width:3rem;height:3rem;margin:0 auto 1.25rem;border-radius:50%%;display:grid;place-items:center;font-size:1.5rem;background:%s;color:#fff}
h1{font-size:1.35rem;margin:0 0 .5rem;font-weight:600}p{margin:0;color:#5c5c58}.b{margin-top:2rem;font-size:.8rem;letter-spacing:.08em;text-transform:uppercase;color:#9a9a94}
@media(prefers-color-scheme:dark){body{background:#121212;color:#ececea}p{color:#a8a8a3}.b{color:#6d6d69}}</style>
<main><div class="m" aria-hidden="true">%s</div><h1>%s</h1><p>%s</p><div class="b">Megamind</div></main>%s</html>`,
		title, map[bool]string{true: "#2f7d4f", false: "#a33a2b"}[st == callbackDone || st == callbackPending], mark, title, body, closeScript)
}

// runConfirm runs confirm under a deadline. The deadline and the start of
// the caller's durable commit are one decision (commitGate): if the deadline
// wins, BeginCommit reports false and the caller must not write anything; if
// the commit started first, runConfirm waits for it and reports its real
// result. A step that ignores its context before committing is abandoned.
func (o *OIDC) runConfirm(ctx context.Context, confirm func(context.Context, string, Tokens) error, account string, tokens Tokens) error {
	timeout := o.ConfirmTimeout
	if timeout <= 0 {
		timeout = loginConfirmTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	gate := &commitGate{}
	res := make(chan error, 1)
	go func() { res <- confirm(context.WithValue(cctx, commitGateKey{}, gate), account, tokens) }()
	select {
	case err := <-res:
		return err
	case <-cctx.Done():
		if gate.abandon() {
			return cctx.Err()
		}
		return <-res
	}
}

type commitGateKey struct{}

type commitGate struct {
	mu    sync.Mutex
	state int // 0 pending, 1 committing, 2 abandoned
}

func (g *commitGate) abandon() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == 0 {
		g.state = 2
	}
	return g.state == 2
}

// BeginCommit marks the start of a sign-in confirmation's durable writes.
// It returns false when the sign-in was already abandoned (its deadline
// passed or ctx is done): the caller must then write nothing. After true,
// the sign-in waits for the caller however long the commit takes, so the
// caller should continue under context.WithoutCancel plus its own bound.
func BeginCommit(ctx context.Context) bool {
	g, _ := ctx.Value(commitGateKey{}).(*commitGate)
	if g == nil {
		return ctx.Err() == nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == 0 && ctx.Err() == nil {
		g.state = 1
	}
	return g.state == 1
}

// SignedInWarning marks a confirmation error that still means "signed in"
// (e.g. some companies did not sync yet). The browser shows success.
type SignedInWarning interface{ SignedInWarning() }

// IsSignedInWarning reports whether err is, or wraps, a SignedInWarning.
func IsSignedInWarning(err error) bool {
	var w SignedInWarning
	return errors.As(err, &w)
}
