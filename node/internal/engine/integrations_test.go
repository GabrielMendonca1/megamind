package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"megamind/node/internal/remote"
)

// The list and the end of each agent are the server's; ending one leaves the
// others, and nobody sees another account's.
func TestAgentsListAndDisconnect(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	site.Agents = map[string][]map[string]any{
		accA: {{"id": "one", "name": "Claude", "domain": "claude.ai", "alias": "duet", "companies": []string{"Lumen"}, "personal": true}, {"id": "two", "name": "Muse", "domain": "muse.example", "companies": []string{}}},
		accB: {{"id": "three", "name": "Dots"}},
	}
	h := newHarness(t, site, accA)
	ctx := context.Background()
	if _, err := h.e.Agents(ctx); err == nil {
		t.Fatal("listed while signed out")
	}
	h.login()
	names := func() (out []string) {
		t.Helper()
		list, err := h.e.Agents(ctx)
		if err != nil || !strings.HasSuffix(list.Address, "/mcp") {
			t.Fatalf("%+v %v", list, err)
		}
		for _, a := range list.Agents {
			out = append(out, a.Name)
		}
		return
	}
	if got := names(); !slices.Equal(got, []string{"Claude", "Muse"}) {
		t.Fatalf("%v", got)
	}
	if err := h.e.AgentDisconnect(ctx, "", "one"); err != nil {
		t.Fatal(err)
	}
	if err := h.e.AgentDisconnect(ctx, "", "three"); remote.HTTPStatus(err) != http.StatusNotFound {
		t.Fatalf("another account's agent: %v", err)
	}
	if got := names(); !slices.Equal(got, []string{"Muse"}) {
		t.Fatalf("%v", got)
	}
	site.Agents = nil // an older server
	if _, err := h.e.Agents(ctx); remote.HTTPStatus(err) != http.StatusNotFound {
		t.Fatalf("%v", err)
	}
}

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
