package account

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"fmt"
	"math/big"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/henrygd/beszel/internal/megamind"
)

const loginCookie = "__Host-mm_login"
const sessionCookie = "__Host-mm_session"
const browserAge = 90 * 24 * 3600

var tokenChars = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var verifierChars = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
var sixDigits = regexp.MustCompile(`^[0-9]{6}$`)

type account struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}
type principal struct {
	account
	Client string
}

func normalize(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	a, err := mail.ParseAddress(email)
	if len(email) > 254 || err != nil || a.Address != email || a.Name != "" || strings.ContainsAny(email, " \r\n\t<>,;") {
		return ""
	}
	return email
}
func cookieValue(r *http.Request, name string) string {
	c, e := r.Cookie(name)
	if e == nil && tokenChars.MatchString(c.Value) {
		return c.Value
	}
	return ""
}
func setCookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}
func (s *Server) browser(r *http.Request) (a account) {
	if v := cookieValue(r, sessionCookie); v != "" {
		scan(s.readDB.QueryRow(`SELECT id,email,name FROM browser_sessions JOIN accounts ON id=account WHERE hash=? AND expires_at>?`, hash(v), s.unix()), &a.ID, &a.Email, &a.Name)
	}
	return
}
func (s *Server) bearer(r *http.Request) (p principal) {
	return s.bearerFrom(s.readDB, r)
}
func (s *Server) bearerFrom(q queryer, r *http.Request) (p principal) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !tokenChars.MatchString(token) || !scan(q.QueryRow(`SELECT a.id,a.email,a.name,f.client FROM access_tokens t JOIN families f ON t.family=f.id JOIN accounts a ON a.id=f.account WHERE t.hash=? AND t.expires_at>? AND f.revoked=0 AND f.client=?`, hash(token), s.unix(), appClient), &p.ID, &p.Email, &p.Name, &p.Client) {
		fail(401, "invalid_token", "A valid site access token is required")
	}
	return
}
func allowed(q queryer, kind, email, ip string, now int64, emailLimit, ipLimit int) bool {
	return emailAllowed(q, kind, email, now, emailLimit) && ipAllowed(q, kind, ip, now, ipLimit)
}
func emailAllowed(q queryer, kind, email string, now int64, limit int) bool {
	return count(q, `SELECT count(*) FROM login_limits WHERE kind=? AND email=? AND at>?`, kind, email, now-3600) < limit
}
func ipAllowed(q queryer, kind, ip string, now int64, limit int) bool {
	return count(q, `SELECT count(*) FROM login_limits WHERE kind=? AND ip=? AND at>?`, kind, ip, now-3600) < limit
}
func (s *Server) codeMAC(txn, email, code string) string {
	m := hmac.New(sha256.New, s.derive("megamind-otp-mac-subkey-v1"))
	fmt.Fprintf(m, "megamind-login-v1\n%s\n%s\n%s", txn, email, code)
	return raw64.EncodeToString(m.Sum(nil))
}

// The single Control writer releases the database during the mail call.
// Don't let a parallel resend restore a failed code, or a verification
// consume a provisional challenge. Distinct browsers never block each other.
func (s *Server) beginLoginRequest(key string) func() {
	if _, busy := s.loginBusy.LoadOrStore(key, struct{}{}); busy {
		fail(http.StatusConflict, "login_busy", "Login in progress. Try again shortly.")
	}
	return func() { s.loginBusy.Delete(key) }
}

func (s *Server) sendCode(w http.ResponseWriter, r *http.Request) {
	if s.Mail == nil {
		fail(503, "mail_not_configured", "This server sends no email. Ask its operator for a sign-in link (megamind login-link)")
	}
	form(r)
	email := normalize(r.FormValue("email"))
	if email == "" {
		fail(400, "invalid_email", "Enter a valid email address")
	}
	txn := cookieValue(r, loginCookie)
	if txn == "" {
		txn = secret(32)
	}
	key := hash(txn)
	defer s.beginLoginRequest(key)()
	next := localNext(r.FormValue("next"))
	browser := strings.Contains(r.Header.Get("Accept"), "text/html")
	resume := func() { http.Redirect(w, r, "/login?step=code&next="+url.QueryEscape(next), 303) }
	if browser && r.PostForm.Get("resend") != "1" && count(s.readDB, `SELECT count(*) FROM login_codes WHERE txn=? AND email=? AND code_hash<>'' AND expires_at>?`, key, email, s.unix()) > 0 {
		resume()
		return
	}
	var old, previousEmail string
	var expiry int64
	v, e := rand.Int(rand.Reader, big.NewInt(1_000_000))
	must(e)
	code := fmt.Sprintf("%06d", v.Int64())
	now, ip := s.unix(), megamind.ClientIP(r)
	s.write(func(tx *sql.Tx) {
		if !allowed(tx, "send", email, ip, now, 5, 20) {
			fail(429, "rate_limited", "Try again later")
		}
		exec(tx, `INSERT INTO login_limits VALUES ('send',?,?,?)`, email, ip, now)
		// Do not accidentally reissue the previous six digits on a resend.
		scan(tx.QueryRow(`SELECT code_hash,expires_at,email FROM login_codes WHERE txn=?`, key), &old, &expiry, &previousEmail)
		if expiry <= now {
			exec(tx, `DELETE FROM login_attempts WHERE txn=?`, key)
		} else if count(tx, `SELECT attempts FROM login_attempts WHERE txn=?`, key) >= 10 {
			fail(429, "rate_limited", "Try again after the challenge expires")
		}
		if old == s.codeMAC(key, email, code) {
			code = fmt.Sprintf("%06d", (v.Int64()+1)%1_000_000)
		}
		exec(tx, `INSERT INTO login_codes VALUES (?,?,?,?) ON CONFLICT(txn) DO UPDATE SET email=excluded.email,code_hash=excluded.code_hash,expires_at=excluded.expires_at`, key, email, s.codeMAC(key, email, code), now+600)
	})
	setCookie(w, loginCookie, txn, 3600)
	digest := s.codeMAC(key, email, code)
	ref := "otp:" + hash(digest)
	if err := s.sendTracked(ref, now+600, email, "Megamind login code", "Your Megamind login code: "+code+"\r\nVálido por 10 minutos. Não compartilhe este código.\r\n"); err != nil {
		// Never overwrite a later send or resurrect a consumed challenge. Keep the
		// attempt counters; an unavailable mail service must not reset OTP budgets.
		s.write(func(tx *sql.Tx) {
			if expiry > s.unix() && email == previousEmail {
				exec(tx, `UPDATE login_codes SET code_hash=?,expires_at=? WHERE txn=? AND code_hash=? AND expires_at=?`, old, expiry, key, digest, now+600)
			} else {
				exec(tx, `UPDATE login_codes SET code_hash='' WHERE txn=? AND code_hash=? AND expires_at=?`, key, digest, now+600)
			}
		})
		fail(503, "mail_unavailable", "Unable to send a code right now")
	}
	if browser {
		resume()
		return
	}
	s.loginPage(w, loginData{Email: email, Next: next, Sent: true, Delivery: s.deliveryLabel(ref)})
}
func (s *Server) verifyCode(w http.ResponseWriter, r *http.Request) {
	form(r)
	txn := cookieValue(r, loginCookie)
	if txn == "" {
		fail(400, "invalid_code", "Invalid or expired code")
	}
	key := hash(txn)
	defer s.beginLoginRequest(key)()
	code, provided := r.FormValue("code"), normalize(r.FormValue("email"))
	now, ip := s.unix(), megamind.ClientIP(r)
	status := 400
	token := secret(32)
	s.write(func(tx *sql.Tx) {
		// Each request within the IP budget records one attempt for the source
		// IP. The per-email budget is keyed by the email stored on the live
		// challenge for this txn, so a request with an unknown or expired txn
		// records an empty email and costs only the IP budget. A live
		// challenge whose email budget is spent fails exactly like an unknown
		// txn, without checking the code.
		if !ipAllowed(tx, "verify", ip, now, 200) {
			status = 429
			return
		}
		var email, saved string
		var expiry int64
		if !scan(tx.QueryRow(`SELECT email,code_hash,expires_at FROM login_codes WHERE txn=?`, key), &email, &saved, &expiry) || expiry <= now || !emailAllowed(tx, "verify", email, now, 50) {
			exec(tx, `INSERT INTO login_limits VALUES ('verify','',?,?)`, ip, now)
			return
		}
		if count(tx, `SELECT attempts FROM login_attempts WHERE txn=?`, key) >= 10 {
			exec(tx, `INSERT INTO login_limits VALUES ('verify','',?,?)`, ip, now)
			status = 429
			return
		}
		exec(tx, `INSERT INTO login_limits VALUES ('verify',?,?,?)`, email, ip, now)
		if provided != email || !sixDigits.MatchString(code) || subtle.ConstantTimeCompare([]byte(saved), []byte(s.codeMAC(key, email, code))) != 1 {
			exec(tx, `INSERT INTO login_attempts VALUES (?,1) ON CONFLICT(txn) DO UPDATE SET attempts=attempts+1`, key)
			return
		}
		exec(tx, `DELETE FROM login_codes WHERE txn=?`, key)
		s.startSession(tx, r, token, ensureAccount(tx, email))
		status = 303
	})
	if status == 429 {
		fail(429, "rate_limited", "Try again later")
	}
	if status != 303 {
		fail(400, "invalid_code", "Invalid or expired code")
	}
	setCookie(w, loginCookie, "", -1)
	setCookie(w, sessionCookie, token, browserAge)
	http.Redirect(w, r, localNext(r.FormValue("next")), 303)
}
func ensureAccount(tx *sql.Tx, email string) (id string) {
	exec(tx, `INSERT INTO accounts(id,email) VALUES(?,?) ON CONFLICT(email) DO NOTHING`, accountID(), email)
	scan(tx.QueryRow(`SELECT id FROM accounts WHERE email=?`, email), &id)
	return
}

// startSession signs this browser in, replacing its previous session.
func (s *Server) startSession(tx *sql.Tx, r *http.Request, token, account string) {
	if old := cookieValue(r, sessionCookie); old != "" {
		exec(tx, `DELETE FROM browser_sessions WHERE hash=?`, hash(old))
	}
	exec(tx, `INSERT INTO browser_sessions VALUES(?,?,?)`, hash(token), account, s.unix()+browserAge)
}

// LoginLink is a one-time sign-in link for email, whose account is created if
// it is new. Only the operator makes one (megamind login-link): it is how
// people sign in on a server without e-mail.
func (s *Server) LoginLink(email string) (link string, err error) {
	defer caught(&err)
	if email = normalize(email); email == "" {
		fail(400, "invalid_email", "Invalid email address")
	}
	token := secret(32)
	s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT INTO login_links VALUES(?,?,?)`, hash(token), ensureAccount(tx, email), s.unix()+loginLinkAge)
	})
	return s.URL + "/login/link/" + token, nil
}

const loginLinkAge = 15 * 60

func (s *Server) linkAccount(q queryer, token string) (a account) {
	scan(q.QueryRow(`SELECT a.id,a.email FROM login_links l JOIN accounts a ON a.id=l.account WHERE l.hash=? AND l.expires_at>?`, hash(token), s.unix()), &a.ID, &a.Email)
	return
}

// Opening the link only shows it: mail and chat scanners open links too.
func (s *Server) showLoginLink(w http.ResponseWriter, r *http.Request) {
	a := s.linkAccount(s.readDB, r.PathValue("token"))
	if a.ID == "" {
		fail(410, "link_expired", "This sign-in link was used or has expired")
	}
	render(w, "loginLink", a)
}

func (s *Server) useLoginLink(w http.ResponseWriter, r *http.Request) {
	webForm(r)
	token := secret(32)
	s.write(func(tx *sql.Tx) {
		a := s.linkAccount(tx, r.PathValue("token"))
		if a.ID == "" {
			fail(410, "link_expired", "This sign-in link was used or has expired")
		}
		exec(tx, `DELETE FROM login_links WHERE hash=?`, hash(r.PathValue("token")))
		s.startSession(tx, r, token, a.ID)
	})
	setCookie(w, sessionCookie, token, browserAge)
	http.Redirect(w, r, "/app", 303)
}
func form(r *http.Request) {
	if r.ParseForm() != nil {
		fail(400, "invalid_request", "Invalid form")
	}
}

func (s *Server) identityRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /.well-known/jwks.json", s.jwks)
	m.HandleFunc("POST /login/send", s.sendCode)
	m.HandleFunc("POST /login/verify", s.verifyCode)
	m.HandleFunc("GET /login/link/{token}", s.showLoginLink)
	m.HandleFunc("POST /login/link/{token}", s.useLoginLink)
}

// discovery describes the OAuth of c: mm and the agents read the same document.
func (s *Server) discovery(c connector) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{"issuer": c.issuer, "authorization_endpoint": c.issuer + "/authorize", "token_endpoint": c.issuer + "/token",
			"registration_endpoint": c.issuer + "/register", "jwks_uri": s.URL + "/.well-known/jwks.json",
			"response_types_supported": []string{"code"}, "response_modes_supported": []string{"query"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"EdDSA"}, "code_challenge_methods_supported": []string{"S256"},
			"scopes_supported": []string{"openid", agentScope}, "token_endpoint_auth_methods_supported": []string{"none"}, "authorization_response_iss_parameter_supported": true})
	}
}
func kid(pub ed25519.PublicKey) string { h := sha256.Sum256(pub); return raw64.EncodeToString(h[:]) }
func (s *Server) jwks(w http.ResponseWriter, r *http.Request) {
	jwk := func(p ed25519.PublicKey) map[string]string {
		return map[string]string{"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig", "kid": kid(p), "x": raw64.EncodeToString(p)}
	}
	keys := []map[string]string{jwk(s.key.Public().(ed25519.PublicKey))}
	if old := s.retiredKey(); old != nil {
		keys = append(keys, jwk(idTokenKey(old).Public().(ed25519.PublicKey)))
	}
	w.Header().Set("Cache-Control", "public, max-age=600")
	respond(w, 200, map[string]any{"keys": keys})
}
func (s *Server) jwt(typ string, claims any) string {
	head := map[string]string{"alg": "EdDSA", "typ": typ, "kid": kid(s.key.Public().(ed25519.PublicKey))}
	msg := raw64.EncodeToString([]byte(jsonText(head))) + "." + raw64.EncodeToString([]byte(jsonText(claims)))
	return msg + "." + raw64.EncodeToString(ed25519.Sign(s.key, []byte(msg)))
}
func (s *Server) redirectOK(client, redirect string) bool {
	if client == appClient {
		if redirect == "megamind://auth/callback" {
			return true
		}
		u, e := url.Parse(redirect)
		if e != nil {
			return false
		}
		port, err := strconv.Atoi(u.Port())
		return err == nil && port > 0 && port <= 65535 && redirect == "http://127.0.0.1:"+strconv.Itoa(port)+"/callback"
	}
	return false
}

func (s *Server) authorize(c connector) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			fail(400, "invalid_request", "Invalid authorization query")
		}
		for _, v := range q {
			if len(v) != 1 {
				fail(400, "invalid_request", "Duplicate authorization parameter")
			}
		}
		if c.personal() || q.Get("client_id") != appClient {
			s.agentAuthorize(w, r, c, q)
			return
		}
		client, redirect, state, nonce, challenge := q.Get("client_id"), q.Get("redirect_uri"), q.Get("state"), q.Get("nonce"), q.Get("code_challenge")
		if !s.redirectOK(client, redirect) {
			fail(400, "invalid_request", "Client or redirect is not registered")
		}
		if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !pkceOK(challenge) || state == "" || nonce == "" || len(state) > 512 || len(nonce) > 512 || !strings.Contains(" "+q.Get("scope")+" ", " openid ") {
			fail(400, "invalid_request", "Authorization requires openid, state, nonce and PKCE S256")
		}
		a := s.browser(r)
		if a.ID == "" {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), 303)
			return
		}
		consent := secret(32)
		sessionHash := hash(cookieValue(r, sessionCookie))
		s.write(func(tx *sql.Tx) {
			s.stillSignedIn(tx, sessionHash, a.ID)
			exec(tx, `DELETE FROM authorize_consents WHERE expires_at<=?`, s.unix())
			exec(tx, `INSERT INTO authorize_consents VALUES(?,?,?,?,?,?,?,?,?)`, hash(consent), sessionHash, a.ID, client, redirect, state, nonce, challenge, s.unix()+180)
		})
		render(w, "authorizeConfirm", struct {
			Email, Client, Redirect, Consent string
		}{a.Email, client, redirect, consent})
	}
}

func (s *Server) authorizeConfirm(c connector) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		webForm(r)
		a := s.browser(r)
		if a.ID == "" {
			fail(401, "login_required", "Sign in again")
		}
		consent := r.PostForm.Get("consent")
		if consent == "" {
			fail(400, "invalid_request", "Missing consent token")
		}
		sessionHash := hash(cookieValue(r, sessionCookie))
		var redirect, state string
		var answer url.Values
		s.write(func(tx *sql.Tx) {
			s.stillSignedIn(tx, sessionHash, a.ID)
			var client, nonce, challenge string
			if !scan(tx.QueryRow(`DELETE FROM authorize_consents WHERE hash=? AND session=? AND account=? AND expires_at>? RETURNING client,redirect,state,nonce,challenge`,
				hash(consent), sessionHash, a.ID, s.unix()), &client, &redirect, &state, &nonce, &challenge) {
				fail(400, "consent_expired", "Invalid or expired authorization consent")
			}
			if c.personal() || client != appClient {
				answer = s.agentApprove(tx, c, a, r.PostForm, client, redirect, challenge)
				answer.Set("iss", c.issuer)
				return
			}
			if !s.redirectOK(client, redirect) {
				fail(400, "invalid_request", "Client or redirect is not registered")
			}
			code := secret(32)
			exec(tx, `INSERT INTO auth_codes VALUES(?,?,?,?,?,?,?)`, hash(code), a.ID, client, redirect, challenge, nonce, s.unix()+120)
			answer = url.Values{"code": {code}}
		})
		dest, _ := url.Parse(redirect)
		if state != "" {
			answer.Set("state", state)
		}
		for k, v := range dest.Query() { // an agent's address may carry its own
			answer[k] = v
		}
		dest.RawQuery = answer.Encode()
		http.Redirect(w, r, dest.String(), 303)
	}
}

func pkceOf(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return raw64.EncodeToString(digest[:])
}

// refreshReuseGrace is how long a just-rotated refresh token may be replayed
// once (lost response) before reuse revokes the family.
const refreshReuseGrace = 60

func (s *Server) token(c connector) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		form(r)
		if r.URL.RawQuery != "" {
			fail(400, "invalid_request", "Use a form POST")
		}
		for _, v := range r.PostForm {
			if len(v) != 1 {
				fail(400, "invalid_request", "Duplicate token parameter")
			}
		}
		get := r.PostForm.Get
		client, now := get("client_id"), s.unix()
		forAgent := c.personal() || client != appClient
		if forAgent {
			switch {
			case mediaType(r) != "application/x-www-form-urlencoded" || r.Header.Get("Authorization") != "" || get("client_secret") != "":
				fail(400, "invalid_request", "A public client sends a form, without credentials of its own")
			case r.PostForm.Has("resource") && get("resource") != c.mcp:
				fail(400, "invalid_target", "This server gives access to "+c.mcp)
			case !tokenChars.MatchString(client):
				fail(400, "invalid_client", "Unknown client")
			}
		}
		if !s.tokenRate.allow(now/60, megamind.ClientIP(r)) {
			fail(429, "temporarily_unavailable", "Token endpoint rate limit exceeded")
		}
		switch get("grant_type") {
		case "authorization_code":
			if !tokenChars.MatchString(get("code")) || !verifierChars.MatchString(get("code_verifier")) || get("redirect_uri") == "" {
				fail(400, "invalid_grant", "Invalid or expired grant")
			}
		case "refresh_token":
			if !tokenChars.MatchString(get("refresh_token")) {
				fail(400, "invalid_grant", "Invalid or expired grant")
			}
		default:
			fail(400, "unsupported_grant_type", "Use authorization_code or refresh_token")
		}
		defer admit(s.tokenSlots)()
		access, refresh := secret(32), secret(32)
		var family, idToken string
		accepted := false
		lifetime := 900
		s.writeRequest(r.Context(), func(tx *sql.Tx) {
			if forAgent {
				var withRefresh bool
				lifetime = agentAccess
				if withRefresh, accepted = s.agentToken(tx, w, c, r.PostForm, access, refresh); !withRefresh {
					refresh = ""
				}
				return
			}
			switch get("grant_type") {
			case "authorization_code":
				var a account
				var redirect, challenge, nonce string
				var exp int64
				if !scan(tx.QueryRow(`SELECT a.id,a.email,a.name,c.redirect,c.challenge,c.nonce,c.expires_at FROM auth_codes c JOIN accounts a ON a.id=c.account WHERE c.hash=? AND c.client=?`, hash(get("code")), client), &a.ID, &a.Email, &a.Name, &redirect, &challenge, &nonce, &exp) ||
					exp <= now || get("redirect_uri") != redirect || !s.redirectOK(client, redirect) || subtle.ConstantTimeCompare([]byte(challenge), []byte(pkceOf(get("code_verifier")))) != 1 {
					return
				}
				exec(tx, `DELETE FROM auth_codes WHERE hash=?`, hash(get("code")))
				idToken = s.jwt("JWT", map[string]any{"iss": s.URL, "sub": a.ID, "aud": client, "azp": client, "iat": now, "exp": now + 900, "nonce": nonce, "email": a.Email, "email_verified": true, "name": a.Name})
				family = secret(16)
				exec(tx, `INSERT INTO families(id,account,client) VALUES(?,?,?)`, family, a.ID, client)
			case "refresh_token":
				var exp, spentAt int64
				var spent, revoked bool
				old := hash(get("refresh_token"))
				if !scan(tx.QueryRow(`SELECT t.family,t.expires_at,t.spent,t.spent_at,f.revoked FROM refresh_tokens t JOIN families f ON f.id=t.family WHERE t.hash=? AND f.client=?`, old, client), &family, &exp, &spent, &spentAt, &revoked) || revoked {
					return
				}
				if spent {
					// A client whose rotation response was lost (connection reset)
					// retries with the token it still holds. Within a short window,
					// and only while its successor was never presented, replace that
					// unused successor instead of revoking the whole family. Any
					// other reuse is treated as theft.
					if spentAt <= 0 || now-spentAt > refreshReuseGrace || exp <= now || count(tx, `SELECT count(*) FROM refresh_tokens WHERE family=? AND spent=1 AND hash<>? AND spent_at>=?`, family, old, spentAt) > 0 {
						exec(tx, `UPDATE families SET revoked=1 WHERE id=?`, family)
						return
					}
					exec(tx, `UPDATE refresh_tokens SET spent=1,spent_at=? WHERE family=? AND spent=0`, spentAt, family)
					break
				}
				if exp <= now {
					return
				}
				exec(tx, `UPDATE refresh_tokens SET spent=1,spent_at=? WHERE hash=?`, now, old)
			}
			exec(tx, `INSERT INTO refresh_tokens(hash,family,expires_at) VALUES(?,?,?)`, hash(refresh), family, now+browserAge)
			exec(tx, `INSERT INTO access_tokens VALUES(?,?,?)`, hash(access), family, now+900)
			accepted = true
		})
		if !accepted {
			fail(400, "invalid_grant", "Invalid or expired grant")
		}
		result := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": lifetime}
		if refresh != "" {
			result["refresh_token"] = refresh
		}
		if forAgent {
			result["scope"] = agentScope
		}
		if idToken != "" {
			result["id_token"] = idToken
		}
		respond(w, 200, result)
	}
}
