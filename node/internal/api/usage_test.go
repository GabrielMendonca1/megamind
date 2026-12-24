package api

import (
	"context"
	"strings"
	"testing"

	"megamind/node/internal/agentlogin"
)

func TestUsageRequiresCurrentAccount(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	c, _, _, _ := start(t)
	ctx := context.Background()
	var data struct{ Providers []agentlogin.Provider }
	read := func(id string) error { return c.DoForAccount(ctx, id, "GET", "/v1/usage", nil, &data) }
	if read(acc) == nil {
		t.Fatal("signed out")
	}
	signInMappedSession(t, c, t.TempDir())
	if c.DoForAccount(ctx, "wrong", "GET", "/v1/outbox", nil, nil) == nil {
		t.Fatal("unbound outbox read")
	}
	if read("") == nil || read("wrong") == nil {
		t.Fatal("unbound read")
	}
	if err := read(acc); err != nil || len(data.Providers) != 2 || data.Providers[0].Accounts == nil {
		t.Fatalf("empty profile: %#v, %v", data, err)
	}
	if c.DoForAccount(ctx, "wrong", "POST", "/v1/usage/switch", map[string]string{"provider": "anthropic", "name": "missing"}, nil) == nil {
		t.Fatal("unbound write")
	}
}

func TestAgentProvidersBoundToCurrentAccount(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	c, _, _, _ := start(t)
	var result struct{ Providers []agentlogin.LinkedProvider }
	get := func(id string) error {
		return c.DoForAccount(context.Background(), id, "GET", "/v1/agent/providers", nil, &result)
	}
	if get(acc) == nil {
		t.Fatal("signed out")
	}
	signInMappedSession(t, c, t.TempDir())
	if get("") == nil || get("wrong") == nil {
		t.Fatal("unbound read")
	}
	if err := get(acc); err != nil || result.Providers == nil || len(result.Providers) != 0 {
		t.Fatalf("empty profile: %v", err)
	}
}

func TestAgentAccountsBoundToCurrentAccount(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	c, _, _, _ := start(t)
	signInMappedSession(t, c, t.TempDir())
	change := func(id, action string) string {
		err := c.DoForAccount(context.Background(), id, "POST", "/v1/agent/accounts", map[string]string{"action": action, "provider": "anthropic", "name": "missing"}, nil)
		if err == nil {
			t.Fatal("changed an account that does not exist")
		}
		return err.Error()
	}
	for _, tc := range []struct{ id, action, code string }{{"wrong", "remove", "account_changed"}, {acc, "remove", "not_found"}, {acc, "sync", "invalid_request"}} {
		if got := change(tc.id, tc.action); !strings.Contains(got, tc.code) {
			t.Fatalf("%s as %q: %s, want %s", tc.action, tc.id, got, tc.code)
		}
	}
}
