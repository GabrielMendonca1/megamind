package workview

import (
	"errors"
	"math/rand"
	"strings"
	"testing"
)

// From beat to beat only the lit threads change, one of each person at a time.
func TestBeat(t *testing.T) {
	light := strings.NewReplacer("┣", "├", "┗", "╰", "━", "─")
	for _, size := range [][3]int{{3, 6, 110}, {8, 20, 60}, {8, 20, 200}, {1, 20, 200}} {
		v := &View{All: company(t, rand.New(rand.NewSource(3)), size[0], size[1])}
		base, moved := v.Draw(size[2], 60), 0
		for range 100 {
			if !v.Beat() {
				t.Fatalf("%v: nothing is alive", size)
			}
			s := v.Draw(size[2], 60)
			if light.Replace(s) != base {
				t.Fatalf("%v: more than threads change:\n%s", size, s)
			}
			heavy := strings.Count(s, "┣━━ ") + strings.Count(s, "┗━━ ")
			if moved += heavy; heavy > max(size[0], 4) || heavy*2 != strings.Count(s, "━") {
				t.Fatalf("%v: %d threads move", size, heavy)
			}
		}
		if moved == 0 {
			t.Errorf("%v: nothing moves", size)
		}
		if v.Err = errors.New("gone"); v.Beat() || strings.Contains(v.Draw(size[2], 60), "━") {
			t.Error("old work moves")
		}
	}
	still := &View{All: &Overview{People: []Person{{ID: "a", Name: "Ana"}}, Projects: []Project{{Project: "shop", Runs: 1, Marks: []Mark{{By: "a"}}}}}}
	if still.Draw(80, 24); still.Beat() {
		t.Error("nobody works and something moves")
	}
}

func BenchmarkDraw(b *testing.B) {
	v := &View{All: company(b, rand.New(rand.NewSource(3)), 8, 20)}
	for b.Loop() {
		v.Beat()
		v.Draw(200, 60)
	}
}
