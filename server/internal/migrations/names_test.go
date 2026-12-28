package migrations

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// PocketBase runs a migration once per name, for ever, and in the order of
// the names. So each is registered under the name of its file, and a number
// that companies ran before (retired) is not used again.
func TestMigrationsHaveNamesOfTheirOwn(t *testing.T) {
	retired := map[string]bool{"0002": true, "0003": true, "0004": true}
	name := regexp.MustCompile(`^(\d{4})_[a-z0-9_]+\.go$`)
	registered := regexp.MustCompile(`(?s)\bm\.Register\(.*?"([\w.]+\.go)"\)`)
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		source, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(source), "m.Register(") {
			continue
		}
		number := name.FindStringSubmatch(f.Name())
		if number == nil {
			t.Errorf("%s: want four digits, a dash below and what it does", f.Name())
			continue
		}
		if other := seen[number[1]]; other != "" || retired[number[1]] {
			t.Errorf("%s: number %s was used already %s", f.Name(), number[1], other)
		}
		seen[number[1]] = f.Name()
		if got := registered.FindStringSubmatch(string(source)); got == nil || got[1] != f.Name() {
			t.Errorf("%s: registered as %v", f.Name(), got)
		}
	}
	if len(seen) == 0 {
		t.Fatal("no migration found")
	}
}
