//go:build testing

package megamind

import "testing"

func TestOmniAreasOverlap(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"server/", "server/a.go", true},
		{"server", "server/a.go", true},
		{"server/a.go", "server/a.go", true},
		{"server/a.go", "server/b.go", false},
		{"server/", "web/", false},
		{"serverx/a.go", "server/", false},
		{"web/**/*.ts", "web/src/app.ts", true},
		{"web/**/*.ts", "web/src/app.go", false},
		{"web/*.ts", "web/src/app.ts", false},
		{"web/*.ts", "web/app.ts", true},
		{"web/**/*.ts", "web/", true},
		{"web/src/", "web/**/*.ts", true},
		{"web/**/*.ts", "server/", false},
		{"web/**/*.ts", "web/**/*.go", false},
		{"web/**", "web/src/*.go", true},
		{"server/api.go#Handler", "server/api.go#Handler", true},
		{"server/api.go#Handler", "server/api.go#Other", false},
		{"server/api.go#Handler", "server/api.go", true},
		{"server/", "server/api.go#Handler", true},
		{"server/api.go#Handler", "web/", false},
		{"server/**/*.go", "server/api.go#Handler", true},
	}
	for _, c := range cases {
		if got := omniAreasOverlap(c.a, c.b); got != c.want {
			t.Errorf("overlap(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		if got := omniAreasOverlap(c.b, c.a); got != c.want {
			t.Errorf("overlap(%q, %q) = %v, want %v (symmetric)", c.b, c.a, got, c.want)
		}
	}
}

func TestOmniNormArea(t *testing.T) {
	for in, want := range map[string]string{
		"./server/": "server/", "server/a.go#X": "server/a.go#X",
		"/etc/passwd": "", "../x": "", "a#b#c": "", "#sym": "", `C:\x`: "",
	} {
		if got := omniNormArea(in); got != want {
			t.Errorf("norm(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOmniNearest(t *testing.T) {
	got := omniNearest("@partnr", []string{"@partner", "@omni-user", "#omni"}, 3)
	if len(got) == 0 || got[0] != "@partner" {
		t.Fatalf("nearest = %v", got)
	}
}
