package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"megamind/node/internal/engine"
)

// GET /v1/companies exposes directory_state next to enrolled/sync_error, and
// POST /v1/sync succeeds while a company waits on the directory: the
// blocked company is a state, not a failure of the sync.
func TestCompaniesExposeDirectoryState(t *testing.T) {
	c, e, site, _ := start(t)
	ctx := context.Background()
	site.Names["arca-test"] = "ARCA"
	site.Members[acc] = []string{"arca-test", "lumen"}
	site.SetSyncState("lumen", "ready")
	site.SetSyncState("arca-test", "link_required")
	site.SetHubUnknown(acc, "arca-test", true)
	if err := c.Do(ctx, http.MethodPost, "/v1/account/login", map[string]any{"open_browser": true}, nil); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if st := e.Status(); st.Login.State == "done" && st.SignedIn {
			if st.Login.Warning != "" {
				t.Fatalf("a link_required company must not be a sign-in warning: %q", st.Login.Warning)
			}
			break
		} else if st.Login.State == "failed" || time.Now().After(deadline) {
			t.Fatalf("login %+v", st.Login)
		}
	}
	var raw []map[string]any
	if err := c.Do(ctx, http.MethodPost, "/v1/sync", nil, &raw); err != nil {
		t.Fatalf("POST /v1/sync with a blocked company: %v", err)
	}
	if err := c.Do(ctx, http.MethodGet, "/v1/companies", nil, &raw); err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]any{}
	for _, r := range raw {
		got[r["slug"].(string)] = r
	}
	if a := got["arca-test"]; a["directory_state"] != "link_required" || a["enrolled"] != false || a["sync_error"] != nil {
		t.Fatalf("arca-test row: %v", a)
	}
	if l := got["lumen"]; l["directory_state"] != "ready" || l["enrolled"] != true {
		t.Fatalf("lumen row: %v", l)
	}
	if site.Count("exchange") != 1 {
		t.Fatalf("exchanges: %d, want only lumen's", site.Count("exchange"))
	}

	// An older site omits sync_state: the field is omitted, the rest as before.
	site.SetSyncState("lumen", "")
	if err := c.Do(ctx, http.MethodPost, "/v1/sync", nil, nil); err != nil {
		t.Fatal(err)
	}
	var list []engine.CompanyView
	if err := c.Do(ctx, http.MethodGet, "/v1/companies", nil, &list); err != nil {
		t.Fatal(err)
	}
	for _, v := range list {
		if v.Slug == "lumen" {
			b, _ := json.Marshal(v)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			if _, ok := m["directory_state"]; ok || !v.Enrolled {
				t.Fatalf("older site row: %s", b)
			}
		}
	}
}
