package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// The Duet is connected where a live owner grant exists (no expiry, or a
// legacy date still ahead); disconnecting revokes every owner grant and the account link.
func TestDuetStatusAndDisconnect(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen", "arca-test"}
	site.PersonalDuet = map[string]bool{accA: true}
	var mu sync.Mutex
	grants := map[string][]map[string]any{
		"lumen": {
			{"id": "g-owner", "scopes": []string{"owner"}, "expires_at": "", "revoked_at": ""},
			{"id": "g-old", "scopes": []string{"owner"}, "expires_at": "2999-01-01 00:00:00.000Z", "revoked_at": ""},
			{"id": "g-expired", "scopes": []string{"owner"}, "expires_at": "2020-01-01 00:00:00.000Z", "revoked_at": ""},
			{"id": "g-gone", "scopes": []string{"owner"}, "revoked_at": "2026-01-01 00:00:00.000Z"},
			{"id": "g-read", "scopes": []string{"read"}, "revoked_at": ""},
		},
		"arca-test": {
			{"id": "g-read2", "scopes": []string{"read", "speak"}, "revoked_at": ""},
			{"id": "g-expired2", "scopes": []string{"owner"}, "expires_at": "2020-01-01 00:00:00.000Z", "revoked_at": ""},
		},
	}
	var deleted []string
	site.ProxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slug := "lumen"
		if strings.Contains(r.URL.Path, "local-arca") {
			slug = "arca-test"
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/me/operator-grants"):
			writeTestJSON(w, map[string]any{"items": grants[slug]})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/me/operator-grants/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			deleted = append(deleted, slug+"/"+id)
			for _, g := range grants[slug] {
				if g["id"] == id {
					g["revoked_at"] = "2026-12-16 00:00:00.000Z"
				}
			}
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	})
	h := newHarness(t, site, accA)
	h.login()
	ctx := context.Background()
	st := h.e.DuetStatus(ctx)
	if len(st.Companies) != 2 || st.Account != "connected" || st.Connector == "" {
		t.Fatalf("status %+v", st)
	}
	byName := map[string]string{}
	for _, c := range st.Companies {
		byName[c.Company] = c.State
	}
	if byName["lumen"] != "connected" || byName["arca-test"] != "not_connected" {
		t.Fatalf("companies %+v", st.Companies)
	}
	after, err := h.e.DuetDisconnect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := strings.Join(deleted, ",")
	mu.Unlock()
	if got != "lumen/g-owner,lumen/g-old" {
		t.Fatalf("revoked %q", got)
	}
	if after.Account != "not_connected" {
		t.Fatalf("account after %q", after.Account)
	}
	for _, c := range after.Companies {
		if c.State != "not_connected" {
			t.Fatalf("after %+v", after.Companies)
		}
	}
	// A site without the route: account unknown, disconnect still works.
	site.PersonalDuet = nil
	if st := h.e.DuetStatus(ctx); st.Account != "unknown" {
		t.Fatalf("old site account %q", st.Account)
	}
	if _, err := h.e.DuetDisconnect(ctx); err != nil {
		t.Fatal(err)
	}
}

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
