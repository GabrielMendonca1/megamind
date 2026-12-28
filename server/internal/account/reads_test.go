package account

import (
	"testing"
	"time"
)

// A page that only reads answers while somebody else writes: SQLite has one
// writer, and a long write must not stop the whole site.
func TestReadsDoNotWaitForTheWriter(t *testing.T) {
	f := newFixture(t)
	b := f.signIn(t, "ana@example.com")
	f.company(t, "acme", b, f.signIn(t, "bob@example.com"))
	tx, err := f.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec(tx, "UPDATE accounts SET name = name")
	for _, path := range []string{"/", "/login", "/app", "/companies/acme", "/api/me", "/api/me/companies", "/api/me/agents",
		"/api/companies/acme/members", "/api/companies/acme/invites", "/api/health", "/.well-known/jwks.json"} {
		done := make(chan int, 1)
		go func() { done <- f.request(b, "GET", path, "", "", "").Code }()
		select {
		case code := <-done:
			if code >= 500 {
				t.Errorf("GET %s: %d while another request writes", path, code)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("GET %s waits for the writer", path)
		}
	}
}
