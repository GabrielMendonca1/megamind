package api

import (
	"context"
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
