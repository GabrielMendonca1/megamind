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
