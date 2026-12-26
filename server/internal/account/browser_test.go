package account

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func (f *fixture) page(b *browserTest, path string, form url.Values) *httptest.ResponseRecorder {
	method := "GET"
	if form != nil {
		method = "POST"
	}
	r := httptest.NewRequest(method, issuer+path, strings.NewReader(form.Encode()))
	r.Header.Set("Accept", "text/html")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", issuer)
	if b.login != nil {
		r.AddCookie(b.login)
	}
	if b.session != nil {
		r.AddCookie(b.session)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case loginCookie:
			b.login = c
		case sessionCookie:
			b.session = c
		}
	}
	return w
}
func pageContains(t *testing.T, w *httptest.ResponseRecorder, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(w.Body.String(), part) {
			t.Fatalf("missing %q in %s", part, w.Body)
		}
	}
}
func TestBrowserJourney(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "arca", owner, nil)
	user := &browserTest{}
	status(t, f.page(user, "/app", nil), 303)
	const mail = "friend@example.com"
	w := f.page(owner, "/companies/arca/invites", url.Values{"email": {mail}, "role": {"creator"}})
	status(t, w, 200)
	pageContains(t, w, "na fila de envio", "Acompanhar convite")
	var id string
	scan(f.s.readDB.QueryRow("SELECT id FROM invites"), &id)
	path := "/invites/" + f.s.inviteCode(id, mail)
	pageContains(t, w, path)
	w = f.page(owner, path, nil)
	pageContains(t, w, "Você já participa de arca", "continua válido")
	if strings.Contains(w.Body.String(), mail) || strings.Contains(w.Body.String(), "<button>Aceitar") {
		t.Fatal("member view leaked identity or offered acceptance")
	}
	w = f.page(f.signIn(t, "other@example.com"), path, nil)
	pageContains(t, w, "outro e-mail", "Trocar de conta")
	if strings.Contains(w.Body.String(), mail) || strings.Contains(w.Body.String(), "arca") || strings.Contains(w.Body.String(), "<button>Aceitar") {
		t.Fatal("mismatch leaked identity or offered acceptance")
	}
	w = f.page(user, path, nil)
	status(t, w, 303)
	pageContains(t, f.page(user, w.Header().Get("Location"), nil), "Entre para aceitar", path)
	form := url.Values{"email": {mail}, "next": {path}}
	w = f.page(user, "/login/send", form)
	status(t, w, 303)
	step := w.Header().Get("Location")
	if strings.Contains(step, mail) {
		t.Fatal("email in URL")
	}
	code := f.mail.code(mail)
	for range 3 {
		w = f.page(user, step, nil)
		status(t, w, 200)
		pageContains(t, w, "Código de 6 dígitos", path, "Entrega não confirmada")
	}
	status(t, f.page(user, "/login/send", form), 303)
	if count(f.s.readDB, `SELECT count(*) FROM login_limits WHERE email=? AND kind='send'`, mail) != 1 {
		t.Fatal("refresh or double submit sent another code")
	}
	form.Set("code", "0000000")
	w = f.page(user, "/login/verify", form)
	status(t, w, 400)
	pageContains(t, w, "Código inválido", path, "/login/verify")
	form.Set("code", code)
	w = f.page(user, "/login/verify", form)
	status(t, w, 303)
	if w.Header().Get("Location") != path {
		t.Fatal("lost invite")
	}
	w = f.page(user, path, nil)
	status(t, w, 200)
	pageContains(t, w, "Convite para arca", "Aceitar convite")
	w = f.page(user, path, url.Values{})
	status(t, w, 303)
	landing := f.page(user, w.Header().Get("Location"), nil)
	pageContains(t, landing, "Você entrou em arca", "mm login "+issuer)
	// The company knows the person already: nothing to wait for.
	if _, err := f.s.company("arca").AddDevice(f.accountOf(user).ID, strings.Repeat("a1", 32), "Friend laptop"); err != nil {
		t.Fatal(err)
	}
	pageContains(t, f.page(user, path, nil), "Você já participa de arca", "/companies/arca")
	pageContains(t, f.page(owner, "/companies/arca", nil), "Últimos convites", "Aceito")
	if strings.Contains(f.page(user, "/companies/arca", nil).Body.String(), "Últimos convites") {
		t.Fatal("member saw owner history")
	}
	pageContains(t, f.page(user, "/app", nil), "Conectar", "mm login "+issuer)
	f.authenticate(t, user, appClient, loopback)
	pageContains(t, f.page(user, "/app", nil), "cliente autorizado")
	status(t, f.page(user, "/logout-all", url.Values{}), 303)
	status(t, f.page(user, "/app", nil), 303)
}

// Every form of the browser proves that it comes from our own pages, also a
// request the general cross-origin check lets through (it carries a bearer, or
// says nothing of where it comes from), and nothing happens without a sign-in.
func TestFormsComeFromOurPages(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "acme", owner, nil)
	post := func(b *browserTest, path string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", issuer+path, nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		if b != nil {
			r.AddCookie(b.session)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	resumed := map[string]string{"/invites/x": "/login?next=%2Finvites%2Fx", "/app/invites/x": "/login?next=%2Fapp", "/app/agents/x/disconnect": "/login?next=%2Fapp"}
	for _, path := range []string{"/companies/acme/invites", "/companies/acme/members/x/remove", "/companies/acme/invites/x/revoke", "/app/password", "/logout-all", "/invites/x", "/app/invites/x", "/app/agents/x/disconnect"} {
		for name, headers := range map[string]map[string]string{"no origin": {}, "another site with a bearer": {"Authorization": "Bearer x", "Origin": "https://attacker.example"}, "another page": {"Referer": "https://attacker.example/x"}} {
			errorCode(t, post(owner, path, headers), 403, "forbidden")
			if f.accountOf(owner).ID == "" {
				t.Fatalf("%s, %s: signed out", path, name)
			}
		}
		ours := map[string]string{"Origin": issuer}
		errorCode(t, post(nil, path, ours), 401, "login_required")
		ours["Accept"] = "text/html"
		if w := post(nil, path, ours); w.Header().Get("Location") != resumed[path] || resumed[path] == "" && w.Code != 401 {
			t.Errorf("%s signed out: %d to %q", path, w.Code, w.Header().Get("Location"))
		}
	}
	status(t, post(owner, "/companies/acme/invites/x/other", map[string]string{"Referer": issuer + "/companies/acme"}), 404)
	status(t, post(owner, "/logout-all", map[string]string{"Sec-Fetch-Site": "same-origin"}), 303)
	for _, path := range []string{"/app", "/companies/acme", "/invites/x"} {
		if w := f.page(&browserTest{}, path, nil); w.Code != 303 || w.Header().Get("Location") != "/login?next="+url.QueryEscape(path) {
			t.Errorf("%s signed out: %d to %q", path, w.Code, w.Header().Get("Location"))
		}
	}
}

func TestWebResendFailurePreservesChallenge(t *testing.T) {
	f := newFixture(t)
	b := &browserTest{}
	mail := "example@example.com"
	status(t, f.send(b, mail), 200)
	old := f.mail.code(mail)
	f.s.Mail, _ = testResend(t, &fakeResend{statuses: []int{401}})
	w := f.page(b, "/login/send", url.Values{"resend": {"1"}, "email": {mail}, "next": {"/app"}})
	status(t, w, 503)
	pageContains(t, w, "Não foi possível enviar", "/login/verify", "/app")
	status(t, f.verify(b, mail, old), 303)
}
func TestInvitationMailAndDeliveryEvents(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "arca", owner, nil)
	addr := "member@example.org"
	fake := &fakeResend{}
	f.s.Mail, _ = testResend(t, fake)
	status(t, f.request(nil, "POST", "/webhooks/resend", "", "", ""), 404)
	f.s.MailHookKey = randBytes(32)
	f.handler = f.s.Handler()
	inv := f.s.makeInvite("arca", f.s.browser(&http.Request{Header: http.Header{"Cookie": {owner.session.String()}}}).ID, addr, "owner")
	if fake.calls.Load() != 0 || len(f.s.dueInvites()) != 1 {
		t.Fatal("invite should commit before mail")
	}
	hook := func(kind string, delta int64, valid bool) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"type":%q,"data":{"email_id":"49a3999c-0ce1-4ea6-ab68-afcd6dc2e794"}}`, kind)
		r := httptest.NewRequest("POST", issuer+"/webhooks/resend", strings.NewReader(body))
		ts := strconv.FormatInt(f.s.unix()+delta, 10)
		r.Header.Set("svix-id", "msg_test")
		r.Header.Set("svix-timestamp", ts)
		mac := hmac.New(sha256.New, f.s.MailHookKey)
		io.WriteString(mac, "msg_test."+ts+"."+body)
		forged := "v1," + base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
		if r.Header.Set("svix-signature", forged); valid {
			r.Header.Set("svix-signature", forged+" v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	status(t, hook("email.delivered", 0, false), 403)
	status(t, hook("email.delivered", -301, true), 403)
	if count(f.s.readDB, "SELECT count(*) FROM mail_events") != 0 {
		t.Fatal("accepted forged or stale event")
	}
	// Fast webhook arrives before the sender's HTTP response.
	status(t, hook("email.delivered", 0, true), 204)
	runMail(f)
	if fake.calls.Load() != 1 || !strings.Contains(fake.bodies[0]["text"].(string), inv.URL) {
		t.Fatal("missing queued email")
	}
	status(t, hook("email.delivered", 0, true), 204)
	status(t, hook("email.delivery_delayed", 0, true), 204)
	w := f.page(owner, "/companies/arca", nil)
	pageContains(t, w, "Entregue ao servidor")
	if strings.Contains(w.Body.String(), inv.Code) {
		t.Fatal("invite secret in history")
	}
	status(t, hook("email.bounced", 0, true), 204)
	pageContains(t, f.page(owner, "/companies/arca", nil), "falha na entrega")
	f.s.deliverInvite(inv.ID)
	if fake.calls.Load() != 1 {
		t.Fatal("mail delivered twice")
	}
}
