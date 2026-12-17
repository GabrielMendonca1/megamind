package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLoginPageUsesConfiguredIssuer(t *testing.T) {
	f := newFixture(t, nil)
	f.s.issuer = "https://megamind.prolitq.example"

	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "https://megamind.prolitq.example/install.sh") {
		t.Fatalf("login page missing configured issuer install.sh: %s", body)
	}
	if !strings.Contains(body, "mm login --site https://megamind.prolitq.example") {
		t.Fatalf("login page missing self-hosted mm login hint: %s", body)
	}
	if strings.Contains(body, "ogtecnologia.com.br") {
		t.Fatalf("login page leaked hardcoded default domain: %s", body)
	}
}

func TestWebAssets(t *testing.T) {
	f := newFixture(t, nil)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	w := get("/login")
	pageContains(t, w, `name="color-scheme" content="light dark"`, `href="/assets/site.css?v=5"`, `href="/assets/fila.svg?v=2"`, `srcset="/assets/fila-branca.svg"`)
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "style-src 'self'") || !strings.Contains(csp, "img-src 'self'") || !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("unexpected page policy: %s", csp)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("login must not be cached")
	}
	for _, file := range []string{"site.css", "grain.png", "spectrum.png", "persistence.svg", "between.svg", "ascent.svg", "fila.svg", "fila-branca.svg", "choir.svg", "sundial.svg", "arca.svg", "omni.svg"} {
		w := get("/assets/" + file)
		status(t, w, http.StatusOK)
		mime := "image/svg+xml"
		if strings.HasSuffix(file, ".png") {
			mime = "image/png"
		} else if strings.HasSuffix(file, ".css") {
			mime = "text/css"
		}
		if !strings.HasPrefix(w.Header().Get("Content-Type"), mime) || w.Body.Len() == 0 || len(w.Result().Cookies()) != 0 {
			t.Errorf("invalid public asset: %s", file)
		}
	}
	for _, path := range []string{"/assets/", "/assets/login.html", "/assets/setup/megamind.sh"} {
		status(t, get(path), http.StatusNotFound)
	}
}

func TestPublicWebLinksAndMissingPage(t *testing.T) {
	f := newFixture(t, nil)
	for _, path := range []string{"/", "/baixar", "/docs"} {
		w := f.page(&browserTest{}, path, nil)
		status(t, w, http.StatusOK)
		pageContains(t, w, `href="#main"`, `id="main"`, `rel="canonical" href="`+issuer+path+`"`, `content="`+issuer+`/assets/spectrum.png"`)
	}
	cover := f.page(&browserTest{}, "/", nil)
	pageContains(t, cover, `popovertarget="about"`, `id="about" popover`, `href="/baixar">Baixar o Megamind`, `href="/app">Entrar na equipe`, `href="/docs"`)
	missing := f.page(&browserTest{}, "/missing", nil)
	status(t, missing, http.StatusNotFound)
	pageContains(t, missing, "Página não encontrada", `href="/"`)
}
