package mcp

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"
)

// The alias table: old names only (never a current one), each onto a
// current tool, and the same target as the hub's table where both serve the
// old name (server/internal/megamind/mcp_tools.go omniMCPAliases).
func TestAliasTable(t *testing.T) {
	hub, err := os.ReadFile("../../../server/internal/megamind/mcp_tools.go")
	if err != nil {
		t.Fatal(err)
	}
	hubTargets := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\t"(\w+)":\s+omniMCPTo\("(\w+)"`).FindAllStringSubmatch(string(hub), -1) {
		hubTargets[m[1]] = m[2]
	}
	if len(hubTargets) < 10 {
		t.Fatalf("hub table not found: %v", hubTargets)
	}
	samples := map[string]map[string]any{"task": {"op": "claim"}, "await": {"ids": []string{"x"}}, "acknowledge": {"cursor": "c"}}
	for name, a := range aliases {
		if definition(name) != nil {
			t.Errorf("%s is a current tool name, not an alias", name)
		}
		args := map[string]json.RawMessage{}
		for k, v := range samples[name] {
			args[k] = raw(v)
		}
		lc, r := a.to(args)
		if r.Result != nil || lc.local != nil {
			continue // removed, or a local route with no current tool
		}
		if definition(lc.name) == nil {
			t.Errorf("%s maps to %s, not a catalog tool", name, lc.name)
		}
		if want, ok := hubTargets[name]; ok && want != lc.name {
			t.Errorf("%s: mm maps to %s, the hub to %s", name, lc.name, want)
		}
	}
}
