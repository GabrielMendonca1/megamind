package remote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// mm names its version to the site and hubs, and hears their minimum.
func TestVersionHeaders(t *testing.T) {
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = r.Header.Get("Megamind-Mm-Version")
		w.Header().Set("Megamind-Min-Mm", "0.4.0")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	ClientVersion = "0.3.9"
	var heard string
	OnMinVersion(func(v string) { heard = v })
	t.Cleanup(func() { ClientVersion = ""; minVersion.Store(nil) })
	if err := do(context.Background(), srv.Client(), request{url: srv.URL}); err != nil {
		t.Fatal(err)
	}
	if sent != "0.3.9" || heard != "0.4.0" {
		t.Fatalf("sent %q heard %q", sent, heard)
	}
}
