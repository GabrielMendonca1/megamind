package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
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
	f := newFixture(t, nil)
	owner := f.signIn(t, founderEmail)
	seedGitHubCompany(f, "arca", owner, nil)
	user := &browserTest{}
	for _, p := range []string{"/", "/baixar", "/docs"} {
		w := f.page(user, p, nil)
		status(t, w, 200)
		pageContains(t, w, "Megamind")
		if strings.Contains(w.Body.String(), founderEmail) {
			t.Fatal("private home")
		}
	}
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
	// No hub acknowledged the membership yet: accepted, not confirmed.
	landing := f.page(user, w.Header().Get("Location"), nil)
	pageContains(t, landing, "Convite aceito", "conectando você", "conectar este computador")
	if strings.Contains(landing.Body.String(), "Você entrou") || strings.Contains(landing.Body.String(), "Acesso confirmado") {
		t.Fatal("success shown before the hub confirmed the membership")
	}
	pageContains(t, f.page(user, path, nil), "Sua conta em arca", "aguardando a equipe", "/companies/arca")
	pageContains(t, f.page(owner, "/companies/arca", nil), "Últimos convites", "Aceito · aguardando confirmação da equipe")
	if strings.Contains(f.page(user, "/companies/arca", nil).Body.String(), "Últimos convites") {
		t.Fatal("member saw owner history")
	}
	pageContains(t, f.page(user, "/app", nil), "Instalar e conectar")
	f.authenticate(t, user, appClient, loopback)
	pageContains(t, f.page(user, "/app", nil), "cliente autorizado", "primeira colaboração")
	status(t, f.page(user, "/logout-all", url.Values{}), 303)
	status(t, f.page(user, "/app", nil), 303)
}

func TestWebResendFailurePreservesChallenge(t *testing.T) {
	f := newFixture(t, nil)
	b := &browserTest{}
	mail := "example@example.com"
	status(t, f.send(b, mail), 200)
	old := f.mail.code(mail)
	f.s.mail, _ = testResend(t, &fakeResend{statuses: []int{401}})
	w := f.page(b, "/login/send", url.Values{"resend": {"1"}, "email": {mail}, "next": {"/app"}})
	status(t, w, 503)
	pageContains(t, w, "Não foi possível enviar", "/login/verify", "/app")
	status(t, f.verify(b, mail, old), 303)
}
func TestDownloadBundles(t *testing.T) {
	f := newFixture(t, nil)
	dir := t.TempDir()
	t.Setenv("APP_RELEASES_DIR", dir)
	get := func(path string) *httptest.ResponseRecorder { return f.request(nil, "GET", path, "", "", "") }
	status(t, get("/baixar/completo/megamind.ps1"), 404)
	status(t, get("/baixar/not-real/megamind.sh"), 404)
	if err := os.MkdirAll(filepath.Join(dir, "app", "1.2.3"), 0755); err != nil {
		t.Fatal(err)
	}
	latest := `{"version":"1.2.3","targets":{"windows-x86_64":{"sha256":"` + hash("windows") + `"},"macos-aarch64":{"sha256":"` + hash("mac") + `"}}}`
	for name, body := range map[string]string{"latest.json": latest, "1.2.3/herdr-app-windows-x86_64.tar.gz": "windows", "1.2.3/herdr-app-macos-aarch64.tar.gz": "mac", "1.2.3/install.sh": "script", "1.2.3/install.ps1": "script"} {
		if err := os.WriteFile(filepath.Join(dir, "app", name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	pageContains(t, get("/baixar"), "Instalar tudo no Windows", "Instalar tudo no Mac", "megamind-desktop.ps1", "/baixar/agente/", "mm.ps1")
	for _, ext := range []string{"ps1", "sh"} {
		for _, mode := range []string{"completo", "agente", "terminal"} {
			path := "/baixar/" + mode + "/megamind." + ext
			w := get(path + "?site=https://attacker.example")
			status(t, w, 200)
			pageContains(t, w, issuer, mode, bootstrapHash[ext], agentRelease)
			if !strings.Contains(w.Header().Get("Content-Disposition"), "attachment") || strings.Contains(w.Body.String(), "attacker") || strings.Contains(w.Body.String(), "@SITE@") {
				t.Fatal("bad bootstrap")
			}
			pkg := map[string]string{"ps1": "windows", "sh": "mac"}[ext]
			if strings.Contains(w.Body.String(), hash(pkg)) != (mode == "completo") || strings.Contains(w.Body.String(), "1.2.3/herdr-app-") != (mode == "completo") {
				t.Fatal("wrong desktop mode", mode, ext)
			}
			if w := f.request(nil, "HEAD", path, "", "", ""); w.Code != 200 || w.Body.Len() != 0 {
				t.Fatal("HEAD wrote script")
			}
		}
	}
	f.s.issuer = "https://control.test';echo X;#"
	status(t, get("/baixar/terminal/megamind.sh"), 503)
}

func TestInvitationMailAndSignedEvents(t *testing.T) {
	f := newFixture(t, nil)
	owner := f.signIn(t, founderEmail)
	seedGitHubCompany(f, "arca", owner, nil)
	addr := "member@example.org"
	fake := &fakeResend{}
	f.s.mail, _ = testResend(t, fake)
	status(t, f.request(nil, "POST", "/webhooks/resend", "", "", ""), 404)
	f.s.mailHookKey = randBytes(32)
	f.handler = f.s.handler()
	f.s.events = &eventSink{company: "arca", destination: "sink"}
	inv := f.s.makeInvite("arca", f.s.browser(&http.Request{Header: http.Header{"Cookie": {owner.session.String()}}}).ID, addr, "owner")
	if fake.calls.Load() != 0 || len(f.s.eventWork(context.Background())) != 1 {
		t.Fatal("invite should commit before mail")
	}
	hook := func(kind string, delta int64, valid bool) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"type":%q,"data":{"email_id":"49a3999c-0ce1-4ea6-ab68-afcd6dc2e794"}}`, kind)
		r := httptest.NewRequest("POST", issuer+"/webhooks/resend", strings.NewReader(body))
		ts := strconv.FormatInt(f.s.unix()+delta, 10)
		r.Header.Set("svix-id", "msg_test")
		r.Header.Set("svix-timestamp", ts)
		mac := hmac.New(sha256.New, f.s.mailHookKey)
		io.WriteString(mac, "msg_test."+ts+"."+body)
		if valid {
			r.Header.Set("svix-signature", "v1,wrong v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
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
	for _, job := range f.s.dueWork(context.Background()) {
		if job.id == "invite:"+inv.ID {
			job.run()
		}
	}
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
	if count(f.s.readDB, "SELECT count(*) FROM onboarding_events WHERE kind='email.delivered'") != 1 {
		t.Fatal("duplicate events")
	}
	status(t, hook("email.bounced", 0, true), 204)
	pageContains(t, f.page(owner, "/companies/arca", nil), "falha na entrega")
	f.s.deliverInvite(inv.ID)
	if fake.calls.Load() != 1 {
		t.Fatal("mail delivered twice")
	}
}
func TestEventRetryScopeAndSignature(t *testing.T) {
	f := newFixture(t, nil)
	key := randBytes(32)
	var id string
	calls := 0
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, key)
		io.WriteString(mac, r.Header.Get("Megamind-Timestamp")+".")
		mac.Write(body)
		if r.Header.Get("Megamind-Signature") != "v1="+hex.EncodeToString(mac.Sum(nil)) {
			t.Error("wrong signature")
		}
		var e onboardingEvent
		err := json.Unmarshal(body, &e)
		if err != nil || e.Company != "arca" || e.Type != "invite.accepted" || e.ID != r.Header.Get("Idempotency-Key") {
			t.Error("wrong payload")
		}
		calls++
		if calls == 1 {
			id = e.ID
			w.WriteHeader(503)
			return
		}
		if id != e.ID {
			t.Error("retry ID changed")
		}
		w.WriteHeader(204)
	}))
	defer receiver.Close()
	f.s.events = &eventSink{"arca", receiver.URL, "sink", key, receiver.Client()}
	f.s.write(func(tx *sql.Tx) {
		for _, org := range []string{"arca", "arca", "other"} {
			f.s.queueEvent(tx, org, "abc", "invite.accepted")
		}
	})
	run := func(n int) {
		jobs := f.s.eventWork(context.Background())
		if len(jobs) != n {
			t.Fatalf("got %d events, expected %d", len(jobs), n)
		}
		for _, job := range jobs {
			job.run()
		}
	}
	run(1)
	run(0)
	f.clock.Add(6)
	run(1)
	run(0)
	if count(f.s.readDB, "SELECT count(*) FROM onboarding_events WHERE status='sent' AND attempts=2") != 1 {
		t.Fatal("missing retry")
	}
}
