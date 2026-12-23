package account

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLoginPageUsesConfiguredIssuer(t *testing.T) {
	f := newFixture(t)
	f.s.URL = "https://megamind.prolitq.example"

	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, issuer+"/login", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "mm login https://megamind.prolitq.example") {
		t.Fatalf("login page missing the mm login command: %s", body)
	}
	if strings.Contains(body, "ogtecnologia.com.br") {
		t.Fatalf("login page leaked hardcoded default domain: %s", body)
	}
}

func TestWebAssets(t *testing.T) {
	f := newFixture(t)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, issuer+path, nil))
		return w
	}
	w := get("/login")
	pageContains(t, w, `name="color-scheme" content="light dark"`, `href="/assets/site.css?v=6"`, `href="/assets/fila.svg?v=2"`, `srcset="/assets/fila-branca.svg"`)
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "style-src 'self'") || !strings.Contains(csp, "img-src 'self'") || !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("unexpected page policy: %s", csp)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("login must not be cached")
	}
	for _, file := range []string{"site.css", "grain.png", "persistence.svg", "between.svg", "ascent.svg", "fila.svg", "fila-branca.svg", "choir.svg"} {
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
	// The browser can install the server as an app.
	pageContains(t, get("/login"), `rel="manifest" href="/assets/manifest.json"`)
	manifest := parse[struct {
		Name, Display string
		Icons         []struct{ Src string }
	}](t, get("/assets/manifest.json"))
	if manifest.Name != "Megamind" || manifest.Display != "standalone" || len(manifest.Icons) != 1 || get("/assets/"+manifest.Icons[0].Src).Code != 200 {
		t.Errorf("web app manifest: %+v", manifest)
	}
	for _, path := range []string{"/assets/", "/assets/login.html", "/assets/schema.sql"} {
		status(t, get(path), http.StatusNotFound)
	}
}

// The product has no page of ours in it: signed out, everything leads to the
// login, and no page links to the website or to a domain of ours.
func TestNoWebsiteInTheProduct(t *testing.T) {
	f := newFixture(t)
	owner := f.signIn(t, founderEmail)
	f.company(t, "acme", owner, nil)
	for path, want := range map[string]int{"/": 303, "/app": 303, "/companies/acme": 303, "/companies/acme/devices": 303, "/docs": 404, "/baixar": 404, "/install.sh": 200, "/mm/latest": 404, "/app-releases/app/latest.json": 404, "/api/collections/users/records": 403, "/_/": 404} {
		w := f.page(&browserTest{}, path, nil)
		if w.Code != want && !(want == 403 && w.Code == 404) {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
	missing := f.page(&browserTest{}, "/missing", nil)
	status(t, missing, http.StatusNotFound)
	pageContains(t, missing, "Página não encontrada", `href="#main"`, `id="main"`, `href="/"`)
	for _, path := range []string{"/login", "/app", "/companies/acme", "/companies/acme/devices", "/missing"} {
		notContains(t, f.page(owner, path, nil), "ogtecnologia", "arcatech", `href="/docs`, `href="/baixar`, "<script")
	}
}
