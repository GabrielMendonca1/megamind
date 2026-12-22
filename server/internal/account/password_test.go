package account

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func (f *fixture) password(b *browserTest, email, password string) *httptest.ResponseRecorder {
	w := f.request(b, "POST", "/login/password", "", "application/x-www-form-urlencoded", url.Values{"email": {email}, "password": {password}, "next": {"/app"}}.Encode())
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			b.session = c
		}
	}
	return w
}

// A server without e-mail: one link from the operator, then a password.
func TestPasswordLogin(t *testing.T) {
	f := newFixture(t)
	f.s.Mail = nil
	link, err := f.s.LoginLink("ana@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ana := &browserTest{}
	status(t, f.page(ana, strings.TrimPrefix(link, issuer), url.Values{}), 303)
	pageContains(t, f.page(ana, "/app", nil), "Senha", "Opcional")
	const password = "correct horse battery"
	errorCode(t, f.password(&browserTest{}, "ana@example.com", password), 400, "invalid_password")
	status(t, f.page(ana, "/app/password", url.Values{"password": {"short"}}), 400)
	status(t, f.page(ana, "/app/password", url.Values{"password": {strings.Repeat("x", 73)}}), 400)
	w := f.page(ana, "/app/password", url.Values{"password": {password}})
	status(t, w, 303)
	pageContains(t, f.page(ana, w.Header().Get("Location"), nil), "Senha salva", "Definida")
	pageContains(t, f.page(&browserTest{}, "/login", nil), "Entrar com senha")

	other := &browserTest{}
	status(t, f.password(other, " Ana@Example.com ", password), 303)
	if other.session == nil || !other.session.HttpOnly || !other.session.Secure || f.accountOf(other).ID != f.accountOf(ana).ID {
		t.Fatal("not signed in")
	}
	var stored string
	scan(f.s.readDB.QueryRow(`SELECT hash FROM passwords`), &stored)
	if stored == "" || strings.Contains(stored, password) {
		t.Fatal("the password is stored in clear")
	}
	for email, wrong := range map[string]string{"ana@example.com": "wrong password", "nobody@example.com": password, "": password} {
		b := &browserTest{}
		errorCode(t, f.password(b, email, wrong), 400, "invalid_password")
		if b.session != nil {
			t.Fatal("signed in with a wrong password")
		}
	}
	pageContains(t, f.page(&browserTest{}, "/login/password", url.Values{"email": {"ana@example.com"}, "password": {"wrong one"}}), "E-mail ou senha incorretos", "ana@example.com")

	// Changing it takes a fresh sign-in, and ends the other browsers.
	f.clock.Add(passwordAfterSignIn)
	w = f.page(other, "/app/password", url.Values{"password": {"stolen browser"}})
	if w.Code != 303 || !strings.HasPrefix(w.Header().Get("Location"), "/login") {
		t.Fatalf("an old session changed the password: %d", w.Code)
	}
	fresh := &browserTest{}
	status(t, f.password(fresh, "ana@example.com", password), 303)
	status(t, f.page(fresh, "/app/password", url.Values{"password": {"another password"}}), 303)
	if f.accountOf(ana).ID != "" || f.accountOf(other).ID != "" || f.accountOf(fresh).ID == "" {
		t.Fatal("changing the password must end the other browsers only")
	}
	errorCode(t, f.password(&browserTest{}, "ana@example.com", password), 400, "invalid_password")

	// From another site.
	r := httptest.NewRequest("POST", issuer+"/app/password", strings.NewReader("password=attacker+password"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://attacker.example")
	r.AddCookie(fresh.session)
	w = httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	status(t, w, 403)
}

func TestPasswordGuessesAreBounded(t *testing.T) {
	f := newFixture(t)
	const email, password = "ana@example.com", "correct horse battery"
	ana := f.signIn(t, email)
	status(t, f.page(ana, "/app/password", url.Values{"password": {password}}), 303)
	attacker := &browserTest{ip: "192.0.2.9"}
	for range passwordPerEmail {
		errorCode(t, f.password(attacker, email, "guess guess"), 400, "invalid_password")
	}
	errorCode(t, f.password(attacker, email, password), 429, "rate_limited")
	// The block is for the password. A code still signs in.
	status(t, f.send(&browserTest{ip: "192.0.2.1"}, email), 200)
	f.signIn(t, email)
	for i := range passwordPerIP - passwordPerEmail {
		errorCode(t, f.password(attacker, string(rune('a'+i%26))+strings.Repeat("x", i)+"@example.com", "guess guess"), 400, "invalid_password")
	}
	errorCode(t, f.password(attacker, "fresh@example.com", "guess guess"), 429, "rate_limited")
	f.clock.Add(3600)
	status(t, f.password(&browserTest{ip: "192.0.2.1"}, email, password), 303)
}

func TestPasswordsOff(t *testing.T) {
	f := newFixture(t)
	ana := f.signIn(t, "ana@example.com")
	status(t, f.page(ana, "/app/password", url.Values{"password": {"correct horse battery"}}), 303)
	f.s.NoPasswords = true
	f.handler = f.s.Handler()
	status(t, f.password(&browserTest{}, "ana@example.com", "correct horse battery"), 404)
	status(t, f.page(ana, "/app/password", url.Values{"password": {"another password"}}), 404)
	notContains(t, f.page(ana, "/app", nil), "senha")
	notContains(t, f.page(&browserTest{}, "/login", nil), "senha")
}
