package main

import (
	"strings"
	"testing"
)

func TestTeamLegacyReviewAction(t *testing.T) {
	env := newLegacyEnv(t)
	team := func(b *browserTest) string { return env.f.page(b, "/companies/omni", nil).Body.String() }
	const action = `href="/companies/omni/legacy-links"`
	if !strings.Contains(team(env.founder), action) || strings.Contains(team(env.target), action) {
		t.Fatal("review action did not match reviewer role")
	}
	t.Setenv("CONTROL_LEGACY_LINK_REVIEW", "")
	if strings.Contains(team(env.founder), action) {
		t.Fatal("disabled action shown")
	}
}
