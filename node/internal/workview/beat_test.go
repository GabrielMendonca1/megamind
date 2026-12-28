package workview

import (
	"errors"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var written = regexp.MustCompile(`\x1b\[(\d+);(\d+)H(.)`)

// Only cells of lit threads change from beat to beat, in their place, and Rest
// gives back what Draw gave.
func TestBeat(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	for _, size := range [][3]int{{3, 6, 110}, {8, 20, 60}, {8, 20, 200}, {1, 20, 200}} {
		v := &View{All: company(t, r, size[0], size[1])}
		v.Draw(size[2], 24)
		v.scroll(2)
		base := strings.Split(v.Draw(size[2], 24), "\r\n")
		screen, moved := map[string]string{}, 0
		apply := func(s string) {
			if rest := written.ReplaceAllString(s, ""); rest != "" {
				t.Fatalf("writes more than cells: %q", rest)
			}
			for _, m := range written.FindAllStringSubmatch(s, -1) {
				y, _ := strconv.Atoi(m[1])
				x, _ := strconv.Atoi(m[2])
				was, width := "", 0
				for _, c := range base[y-1] {
					if width == x-1 {
						was = string(c)
					}
					width += cells(c)
				}
				switch {
				case m[3] == was:
					delete(screen, m[1]+";"+m[2])
				case was == "│" && m[3] == "┃", was == "─" && m[3] == "━":
					screen[m[1]+";"+m[2]] = m[3]
				default:
					t.Fatalf("%v: %q over %q at line %d, column %d of\n%s", size, m[3], was, y, x, strings.Join(base, "\n"))
				}
			}
		}
		for range 300 {
			s := v.Beat()
			moved += len(s)
			if apply(s); len(screen) > 3*len(v.flows) {
				t.Fatalf("%d cells move on %d threads", len(screen), len(v.flows))
			}
		}
		if moved == 0 {
			t.Errorf("%v: nothing moves", size)
		}
		if apply(v.Rest()); len(screen) > 0 {
			t.Errorf("%v: %d cells do not rest", size, len(screen))
		}
		if v.Err = errors.New("gone"); v.Beat() != "" {
			t.Error("old work moves")
		}
	}
	still := &View{All: &Overview{People: []Person{{ID: "a", Name: "Ana"}}, Projects: []Project{{Project: "shop", Runs: 1}}}}
	still.All.Projects[0].Marks = append(still.All.Projects[0].Marks, struct {
		By            string
		Live, Session bool
	}{By: "a"})
	still.Draw(80, 24)
	for range 50 {
		if s := still.Beat(); s != "" {
			t.Fatalf("nobody works and %q moves", s)
		}
	}
}
