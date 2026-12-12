package paths

import (
	"path/filepath"
	"testing"
)

func TestResolveHonoursMegamindHome(t *testing.T) {
	root := filepath.Join(t.TempDir(), "p2", ".config", "megamind")
	t.Setenv("MEGAMIND_HOME", root)
	l, err := Resolve()
	if err != nil || l.Root != root || l.State != filepath.Join(root, "mm") {
		t.Fatalf("%+v %v", l, err)
	}
	if l.AgentHome() != filepath.Join(filepath.Dir(filepath.Dir(root))) {
		t.Fatalf("agent home %q", l.AgentHome())
	}
	t.Setenv("MEGAMIND_HOME", "relative/dir")
	if _, err := Resolve(); err == nil {
		t.Fatal("relative MEGAMIND_HOME accepted")
	}
	if New("/x/state").AgentHome() != "" {
		t.Fatal("non-standard root mapped to a home")
	}
}
