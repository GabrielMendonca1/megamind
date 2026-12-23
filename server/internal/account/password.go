package account

import (
	"database/sql"
	"net/http"
	"net/url"

	"github.com/henrygd/beszel/internal/megamind"
	"golang.org/x/crypto/bcrypt"
)

// Signing in with a password, for those who set one on their account page. It
// is how a person comes back to a server without e-mail. There is no reset
// page: whoever forgot it signs in with a code or a link and sets another.
// DISABLE_PASSWORD_AUTH=true turns it off.

const (
	passwordMin = 8
	passwordMax = 72 // what bcrypt reads, in bytes
	// Failures per hour, for an e-mail address and for a source address. They
	// block the password only: codes and links keep working.
	passwordPerEmail, passwordPerIP = 10, 50
	// A password is set within this many seconds of signing in, so a browser
	// left open is not enough to take an account.
	passwordAfterSignIn = 10 * 60
)

// noPassword is compared when there is nothing to compare, so the time of an
// answer does not tell which accounts exist.
var noPassword, _ = bcrypt.GenerateFromPassword([]byte("no account has this password"), bcrypt.DefaultCost)

func (s *Server) passwordRoutes(m *http.ServeMux) {
	if s.NoPasswords {
		return
	}
	m.HandleFunc("POST /login/password", s.passwordLogin)
	m.HandleFunc("POST /app/password", s.setPassword)
}

func (s *Server) passwordLogin(w http.ResponseWriter, r *http.Request) {
	webForm(r)
	email, password := normalize(r.PostForm.Get("email")), r.PostForm.Get("password")
	if email == "" || password == "" || len(password) > passwordMax {
		fail(400, "invalid_password", "Wrong email or password")
	}
	now, ip := s.unix(), megamind.ClientIP(r)
	var id string
	stored := noPassword
	s.write(func(tx *sql.Tx) {
		if !allowed(tx, "password", email, ip, now, passwordPerEmail, passwordPerIP) {
			fail(429, "rate_limited", "Try again later")
		}
		// Counted before the comparison: parallel guesses do not escape.
		exec(tx, `INSERT INTO login_limits VALUES('password',?,?,?)`, email, ip, now)
		var hashed string
		if scan(tx.QueryRow(`SELECT a.id,p.hash FROM accounts a JOIN passwords p ON p.account=a.id WHERE a.email=?`, email), &id, &hashed) {
			stored = []byte(hashed)
		}
	})
	if bcrypt.CompareHashAndPassword(stored, []byte(password)) != nil || id == "" {
		fail(400, "invalid_password", "Wrong email or password")
	}
	token := secret(32)
	s.write(func(tx *sql.Tx) {
		// It may have been changed during the comparison.
		if count(tx, `SELECT count(*) FROM passwords WHERE account=? AND hash=?`, id, string(stored)) == 0 {
			fail(400, "invalid_password", "Wrong email or password")
		}
		exec(tx, `DELETE FROM login_limits WHERE kind='password' AND email=? AND ip=?`, email, ip)
		s.startSession(tx, r, token, id)
	})
	setCookie(w, sessionCookie, token, browserAge)
	http.Redirect(w, r, localNext(r.PostForm.Get("next")), 303)
}

// setPassword also ends the person's other browser sessions: changing the
// password is what one does after losing control of it.
func (s *Server) setPassword(w http.ResponseWriter, r *http.Request) {
	a, ok := s.signedIn(w, r)
	if !ok {
		return
	}
	webForm(r)
	password := r.PostForm.Get("password")
	if len(password) < passwordMin || len(password) > passwordMax {
		fail(400, "bad_password", "Use 8 to 72 characters")
	}
	session := hash(cookieValue(r, sessionCookie))
	if !s.justSignedIn(s.readDB, session) {
		http.Redirect(w, r, "/login?next="+url.QueryEscape("/app"), 303)
		return
	}
	hashed, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	must(err)
	s.write(func(tx *sql.Tx) {
		if !s.justSignedIn(tx, session) {
			fail(401, "login_required", "Sign in again")
		}
		exec(tx, `INSERT INTO passwords(account,hash) VALUES(?,?) ON CONFLICT(account) DO UPDATE SET hash=excluded.hash`, a.ID, string(hashed))
		exec(tx, `DELETE FROM browser_sessions WHERE account=? AND hash<>?`, a.ID, session)
	})
	http.Redirect(w, r, "/app?password=1", 303)
}

func (s *Server) justSignedIn(q queryer, session string) bool {
	return count(q, `SELECT count(*) FROM browser_sessions WHERE hash=? AND expires_at>?`, session, s.unix()+browserAge-passwordAfterSignIn) == 1
}
