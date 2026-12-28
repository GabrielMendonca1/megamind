package workview

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func someGraph(r *rand.Rand, people, projects int) (heads []head, clusters []cluster, links []link) {
	names := []string{"Gabriel", "Leo", "日本", "Ana Clara", "Bo", "Christina", "Mariana", "Zé"}
	for i := range people {
		heads = append(heads, head{name: names[i], color: crowd + color(i), live: i%2 == 0})
	}
	for i := range projects {
		c := cluster{name: fmt.Sprintf("project-%d", i), notes: []piece{say(soft, "9 runs"), say(soft, "2 sessions")}}
		for _, h := range r.Perm(people)[:1+r.Intn(min(3, people))] {
			for range 1 + r.Intn(30) {
				c.dots = append(c.dots, dot{from: h})
			}
			links = append(links, link{h, i, r.Intn(2) == 0})
		}
		clusters = append(clusters, c)
	}
	return heads, clusters, links
}

func text(lines []line) string {
	var b strings.Builder
	for _, l := range lines {
		l.write(&b, Look{})
		b.WriteString("\n")
	}
	return b.String()
}

// At every size the graph stays inside the window and no name is cut.
func TestGraphFits(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, people := range []int{1, 3, 8} {
		for _, projects := range []int{1, 6, 20} {
			for _, width := range []int{60, 80, 110, 200} {
				p := &page{width: width}
				heads, clusters, links := someGraph(r, people, projects)
				p.graph(1, heads, clusters, links)
				s := text(p.lines)
				for _, l := range p.lines {
					if l.width() > width {
						t.Errorf("%d people, %d projects, %d cells: too wide\n%s", people, projects, width, s)
					}
				}
				names := []string{}
				for _, c := range clusters {
					names = append(names, c.name)
				}
				for _, l := range links {
					names = append(names, heads[l.from].name)
				}
				for _, name := range names {
					if !strings.Contains(s, name) {
						t.Errorf("%d people, %d projects, %d cells: no %s in\n%s", people, projects, width, name, s)
					}
				}
			}
		}
	}
}

// Side by side, each thread can be followed from its person down to its dots:
// it never shares a cell with another one, it only crosses.
func TestThreadsStayApart(t *testing.T) {
	c := &canvas{width: 9, crossed: map[point]bool{}}
	c.thread(0, crowd, true, walk(point{1, 0}, point{1, 1}, point{7, 1}, point{7, 3}))
	c.thread(1, crowd+1, false, walk(point{4, 0}, point{4, 3}))
	if got, want := text(c.lines()), " │  ┆    \n ╰──┆──╮ \n    ┆  │ \n    ┆  │ \n"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	c.drop(true, 4, 0, walk(point{1, 0}, point{1, 1}, point{7, 1}, point{7, 3}))
	if got := text(c.lines()); !strings.Contains(got, "━") {
		t.Errorf("nothing moves in\n%s", got)
	}
}

// People come over what they hold, so that few threads cross; what stays a
// tangle side by side gets a line for each project.
func TestFewThreadsCross(t *testing.T) {
	draw := func(links ...link) string {
		heads := []head{{name: "Ana", color: crowd}, {name: "Bo", color: crowd + 1}, {name: "Cleo", color: crowd + 2}}
		clusters := []cluster{}
		for i := range 6 {
			c := cluster{name: fmt.Sprintf("p%d", i), notes: []piece{say(soft, "1 run")}}
			for _, l := range links {
				if l.to == i {
					c.dots = append(c.dots, dot{from: l.from})
				}
			}
			clusters = append(clusters, c)
		}
		return text(broad(110, 0, 1, heads, clusters, links))
	}
	s := draw(link{0, 5, false}, link{0, 2, false}, link{1, 0, false}, link{1, 3, false}, link{2, 1, false}, link{2, 4, false})
	if s == "" || strings.Count(strings.Split(s, "\n")[1], "┆") != 3 || strings.ContainsAny(s, "┼") {
		t.Errorf("threads that need not cross do:\n%s", s)
	}
	all := []link{}
	for h := range 3 {
		for i := range 6 {
			all = append(all, link{h, i, false})
		}
	}
	if s := draw(all...); s != "" {
		t.Errorf("a tangle:\n%s", s)
	}
}

func BenchmarkGraph(b *testing.B) {
	heads, clusters, links := someGraph(rand.New(rand.NewSource(1)), 8, 6)
	for b.Loop() {
		(&page{width: 200}).graph(1, heads, clusters, links)
	}
}
