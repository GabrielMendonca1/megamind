package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// web/site is a copy of the server's pages; a change there must reach the
// broker too (web/sync.sh).
func TestWebMatchesSite(t *testing.T) {
	site := filepath.Join("..", "server", "internal", "account", "web")
	if _, err := os.Stat(site); err != nil {
		t.Skip("server/ not present")
	}
	err := filepath.Walk(filepath.Join("web", "site"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(filepath.Join("web", "site"), path)
		mine, _ := os.ReadFile(path)
		theirs, err := os.ReadFile(filepath.Join(site, rel))
		if err != nil || !bytes.Equal(mine, theirs) {
			t.Errorf("broker/web/site/%s differs from the server's %s: run broker/web/sync.sh", rel, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func companiesFixture(state string) companiesView {
	v := companiesView{
		pageFrame: pageFrame{Title: "Vincular empresas", Heading: "Vincular empresas", Nonce: randomSecret(), Site: "https://megamind.example"},
		ID:        randomSecret(), CSRF: randomSecret(), Client: "Claude Duet", Redirect: "claude.ai", Action: "/megamind/oauth/companies",
		Until: time.Date(2026, 12, 17, 14, 32, 0, 0, brt).Format("15:04"),
		Companies: []pageCompany{
			{ID: "omni", Label: "Omni", Initials: "OM"},
			{ID: "arca", Label: "ARCA", Initials: "AR"},
			{ID: accountLinkID, Label: accountLabel, Initials: "MM", Account: true},
		},
	}
	switch state {
	case "linked":
		v.Companies[0].Linked, v.Companies[0].Identity = true, "gabriel"
		v.Companies[2].Linked, v.Companies[2].Identity = true, "gabriel@example.com"
		v.Email, v.Ready = "gabriel@example.com", true
	case "failed":
		v.Companies[0].Linked, v.Companies[0].Identity = true, "gabriel"
		v.Failed, v.FailedLabel, v.Ready = true, "ARCA", true
	}
	return v
}

func renderTo(t *testing.T, name string, data any, nonce string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	renderPage(rec, 200, name, nonce, data)
	if dir := os.Getenv("BROKER_PAGE_DUMP"); dir != "" {
		_ = os.WriteFile(filepath.Join(dir, strings.ReplaceAll(t.Name(), "/", "-")+".html"), rec.Body.Bytes(), 0o644)
	}
	return rec
}

// checkPage: the stylesheet carries the CSP nonce, nothing runs, nothing loads
// from outside, and the artwork is inline.
func checkPage(t *testing.T, rec *httptest.ResponseRecorder, nonce string) string {
	t.Helper()
	body := rec.Body.String()
	csp := rec.Header().Get("Content-Security-Policy")
	if csp != "default-src 'none'; style-src 'nonce-"+nonce+"'; img-src data:; frame-ancestors 'none'; base-uri 'none'" {
		t.Fatalf("CSP: %q", csp)
	}
	if rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("content type %q", rec.Header().Get("Content-Type"))
	}
	if strings.Count(body, "<style") != 1 || !strings.Contains(body, `<style nonce="`+nonce+`">`) {
		t.Fatal("the stylesheet must be the single inline style under the nonce")
	}
	for _, banned := range []string{"<script", "<link rel=\"stylesheet\"", "style=\"", "<iframe", "@import", "ZgotmplZ"} {
		if strings.Contains(body, banned) {
			t.Fatalf("page contains %q", banned)
		}
	}
	for _, m := range regexp.MustCompile(`(?:src|srcset)="([^"]*)"`).FindAllStringSubmatch(body, -1) {
		if !strings.HasPrefix(m[1], "data:image/") {
			t.Fatalf("external resource %q", m[1])
		}
	}
	if !strings.Contains(body, `url(data:image/png;base64,`) || strings.Contains(body, "url(grain.png)") {
		t.Fatal("the grain texture must be inline")
	}
	for _, part := range []string{`class="outline mega"`, `class="outline mind"`, `class="ticket vinculo"`, `<dl class="facts">`, `<html lang="pt-BR">`} {
		if !strings.Contains(body, part) {
			t.Fatalf("page without %s", part)
		}
	}
	return body
}

func TestCompaniesPageRender(t *testing.T) {
	for _, state := range []string{"unlinked", "linked", "failed"} {
		t.Run(state, func(t *testing.T) {
			v := companiesFixture(state)
			body := checkPage(t, renderTo(t, "brokerCompanies", v, v.Nonce), v.Nonce)
			// The same fields and form names as before.
			for _, part := range []string{
				`<form class="vinculo" method="post" action="/megamind/oauth/companies">`,
				`name="flow" value="` + v.ID + `"`, `name="csrf" value="` + v.CSRF + `"`,
				`name="action" value="cancel"`, "Confirmar vínculo", "Claude Duet", "<code>claude.ai</code>", "14:32",
			} {
				if !strings.Contains(body, part) {
					t.Fatalf("%s: missing %q", state, part)
				}
			}
			confirm := regexp.MustCompile(`name="action" value="confirm"( disabled)?>`).FindStringSubmatch(body)
			if confirm == nil || (confirm[1] == "") != v.Ready {
				t.Fatalf("%s: confirm button enabled must follow Ready=%v: %v", state, v.Ready, confirm)
			}
			for _, c := range v.Companies {
				button := `name="company" value="` + c.ID + `"`
				if strings.Contains(body, button) == c.Linked {
					t.Fatalf("%s: %s link button must show only when unlinked", state, c.ID)
				}
			}
			switch state {
			case "unlinked":
				if strings.Count(body, "Não vinculada") != 3 || !strings.Contains(body, "Vincule ao menos uma empresa") || strings.Contains(body, `role="alert"`) {
					t.Fatal("unlinked state")
				}
			case "linked":
				for _, part := range []string{"Vinculada como gabriel<", "Vinculada como gabriel@example.com", "Pronto. Confirme", "<dd>gabriel@example.com</dd>"} {
					if !strings.Contains(body, part) {
						t.Fatalf("linked state without %q", part)
					}
				}
			case "failed":
				if !strings.Contains(body, `<p role="alert">ARCA não foi vinculada.`) || !strings.Contains(body, "Tente novamente") {
					t.Fatal("failed state")
				}
			}
		})
	}
}

func TestBrowserErrorPage(t *testing.T) {
	b := &broker{config: config{siteIssuer: "https://megamind.example"}}
	cases := []struct {
		status        int
		code, reason  string
		heading, text string
	}{
		{400, "invalid_request", "companies_get:expired_flow", "Este link de vínculo expirou", "15 minutos"},
		{400, "invalid_request", "hub_callback:state_not_found", "Este link de vínculo expirou", "conecte o Megamind de novo"},
		{400, "invalid_request", "account_callback:cookie_mismatch", "Continue no mesmo navegador", "mesma janela"},
		{400, "invalid_request", "companies_post:csrf_mismatch", "Esta página de vínculo ficou desatualizada", "Voltar"},
		{400, "invalid_client", "authorize:client_not_found_or_expired", "Adicione o conector de novo", "remova o conector"},
		{429, "temporarily_unavailable", "authorize:flow_limit", "Muitas tentativas agora", "Espere um minuto"},
		{500, "server_error", "companies_post:save_flow", "O vínculo não foi concluído", "nada foi vinculado"},
		{400, "invalid_request", "authorize:bad_pkce_method", "Pedido de conexão inválido", "avise o administrador"},
	}
	for _, c := range cases {
		t.Run(c.reason, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/oauth/companies", nil)
			req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
			rec := httptest.NewRecorder()
			b.browserError(rec, req, c.status, c.code, c.reason)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}
			nonce := regexp.MustCompile(`'nonce-([^']+)'`).FindStringSubmatch(rec.Header().Get("Content-Security-Policy"))
			if nonce == nil {
				t.Fatalf("CSP without nonce: %q", rec.Header().Get("Content-Security-Policy"))
			}
			if dir := os.Getenv("BROKER_PAGE_DUMP"); dir != "" {
				_ = os.WriteFile(filepath.Join(dir, "error-"+strings.ReplaceAll(c.reason, ":", "-")+".html"), rec.Body.Bytes(), 0o644)
			}
			body := checkPage(t, rec, nonce[1])
			if !strings.Contains(body, "<h1>"+c.heading+"</h1>") || !strings.Contains(body, c.text) || !strings.Contains(body, "<code>"+c.code+"</code>") {
				t.Fatalf("page for %s: %s", c.reason, body[strings.Index(body, "<main"):])
			}

			// Without a browser Accept, the JSON error stays as it was.
			req.Header.Del("Accept")
			rec = httptest.NewRecorder()
			b.browserError(rec, req, c.status, c.code, c.reason)
			var out map[string]string
			if rec.Code != c.status || rec.Header().Get("Content-Type") != "application/json" || json.Unmarshal(rec.Body.Bytes(), &out) != nil || len(out) != 1 || out["error"] != c.code {
				t.Fatalf("JSON error changed: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
			}
		})
	}
}

// Through the handler: the browser gets the page with its own CSP (the
// handler's default CSP is replaced, not merged), the anti-framing headers stay.
func TestBrowserPagesThroughHandler(t *testing.T) {
	b := newTestBroker(t)
	req := httptest.NewRequest("GET", "/oauth/companies?flow="+randomSecret(), nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	b.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d headers %v", rec.Code, rec.Header())
	}
	if csp := rec.Header().Values("Content-Security-Policy"); len(csp) != 1 || !strings.Contains(csp[0], "frame-ancestors 'none'") || !strings.Contains(csp[0], "style-src 'nonce-") {
		t.Fatalf("CSP %v", csp)
	}
	if !strings.Contains(rec.Body.String(), "Este link de vínculo expirou") {
		t.Fatal("expired link page")
	}
}

func newTestBroker(t *testing.T) *broker {
	t.Helper()
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	t.Setenv("BROKER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_DB", t.TempDir()+"/broker.sqlite")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newBroker(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.db.Close() })
	return b
}
