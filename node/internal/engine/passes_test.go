package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

func TestSpacePassJoinUniqueSlugLeaseAndLeave(t *testing.T) {
	var revoked atomic.Bool
	var hub *httptest.Server
	hub = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/arca/person/passes/exchange":
			var in map[string]string
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in["invite_token"] != "mm_invite_abc" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pass_id":      "pass_1",
				"bearer":       "mm_pass_" + strings.Repeat("a", 64),
				"role":         "guest",
				"company_slug": "arca",
				"company_name": "ARCA",
				"hub_origin":   hub.URL,
				"api_prefix":   "/api/arca",
				"space_id":     "sp_123",
				"space_name":   "Open-Core",
				"guest_name":   "João",
				"expires_at":   time.Now().Add(4 * time.Hour).UTC().Format(time.RFC3339Nano),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/arca/person/passes/self/revoke":
			if r.Header.Get("Authorization") == "Bearer mm_pass_"+strings.Repeat("a", 64) {
				revoked.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "revoked"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	layout := paths.New(t.TempDir())
	v := vault.NewFile(layout.VaultFile())
	e, err := New(Options{Layout: layout, Vault: v, HTTP: hub.Client()})
	if err != nil {
		t.Fatal(err)
	}
	// Pre-populate an existing company named "arca" on the active account to verify unique local slug disambiguation!
	e.mu.Lock()
	e.st.Active = "acc_1"
	e.st.Accounts["acc_1"] = &Account{
		Identity: remote.Identity{ID: "acc_1", Email: "owner@example.com"},
		SignedIn: true,
		Companies: []remote.Company{{
			Slug:      "arca",
			Name:      "ARCA",
			MCPURL:    hub.URL + "/api/arca/mcp",
			EventsURL: hub.URL + "/api/arca/events",
			APIPrefix: "/api/arca",
			Role:      "owner",
			State:     "active",
		}},
		Devices: map[string]*Device{},
		Prefs:   map[string]*Prefs{},
	}
	e.mu.Unlock()

	joinURL := hub.URL + "/api/arca/person/passes/exchange?token=mm_invite_abc"
	cv, err := e.JoinSpacePass(context.Background(), joinURL, "Joao-Mac")
	if err != nil {
		t.Fatalf("JoinSpacePass: %v", err)
	}
	if cv.Slug != "arca-guest" {
		t.Fatalf("slug = %q, want arca-guest (must not collide with existing arca company)", cv.Slug)
	}
	if cv.Role != "guest" || cv.AutoOpen != "off" || cv.Scope == nil || cv.Scope.SpaceID != "sp_123" {
		t.Fatalf("unexpected guest CompanyView: %+v", cv)
	}

	// Appears in Companies() alongside the account's own company.
	all := e.Companies()
	if len(all) != 2 {
		t.Fatalf("len(Companies) = %d, want 2", len(all))
	}
	// PersonLease resolves the guest pass using its OS-vault bearer.
	lease, err := e.PersonLease(context.Background(), "", cv.Slug)
	if err != nil {
		t.Fatalf("PersonLease(guest): %v", err)
	}
	if lease.Company.API() != hub.URL+"/api/arca" {
		t.Fatalf("lease API = %q", lease.Company.API())
	}
	lease.Close()

	// Leave revokes on hub and cleans vault + state.
	if err := e.LeaveSpacePass(context.Background(), cv.Slug); err != nil {
		t.Fatalf("LeaveSpacePass: %v", err)
	}
	if !revoked.Load() {
		t.Fatalf("expected hub self/revoke call")
	}
	if len(e.Companies()) != 1 {
		t.Fatalf("guest pass not removed after LeaveSpacePass")
	}
}
