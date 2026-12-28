package workview

import (
	"encoding/json"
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
		c := cluster{name: fmt.Sprintf("project-%d", i), note: say(soft, "9 runs")}
		for _, h := range r.Perm(people)[:1+r.Intn(min(3, people))] {
			links = append(links, link{from: h, to: i, live: r.Intn(2) == 0, dots: make([]bool, 1+r.Intn(30)), facts: []piece{say(soft, "9 runs")}})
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
				p.graph(heads, clusters, links)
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
	got := ""
	for _, x := range c.flow(0, walk(point{1, 0}, point{1, 1}, point{7, 1}, point{7, 3})).path {
		got += x.text + "."
	}
	if want := "│..─.─..─.─..│.│."; got != want { // the corners and the crossing stay as they are
		t.Errorf("what moves runs along %q, not %q", got, want)
	}
}

// People come over what they hold, so that few threads cross; what stays a
// tangle side by side gets a line for each project.
func TestFewThreadsCross(t *testing.T) {
	draw := func(links ...link) string {
		heads := []head{{name: "Ana", color: crowd}, {name: "Bo", color: crowd + 1}, {name: "Cleo", color: crowd + 2}}
		clusters := []cluster{}
		for i := range 6 {
			clusters = append(clusters, cluster{name: fmt.Sprintf("p%d", i), note: say(soft, "1 run")})
		}
		for i := range links {
			links[i].dots = make([]bool, 1)
		}
		lines, _ := broad(110, 1, heads, clusters, links)
		return text(lines)
	}
	s := draw(link{from: 0, to: 5}, link{from: 0, to: 2}, link{from: 1, to: 0}, link{from: 1, to: 3}, link{from: 2, to: 1}, link{from: 2, to: 4})
	if s == "" || strings.Count(strings.Split(s, "\n")[1], "┆") != 3 || strings.ContainsAny(s, "┼") {
		t.Errorf("threads that need not cross do:\n%s", s)
	}
	all := []link{}
	for h := range 3 {
		for i := range 6 {
			all = append(all, link{from: h, to: i})
		}
	}
	if s := draw(all...); s != "" {
		t.Errorf("a tangle:\n%s", s)
	}
	outer := []link{{from: 0, to: 3}, {from: 1, to: 3}, {from: 2, to: 3}}
	if s := draw(outer...); s == "" || strings.Contains(s, "┼") {
		t.Errorf("three people on one project:\n%s", s)
	}
}

// Those at work come first, and one below the other each person has all their projects.
func TestWhoIsAtWorkComesFirst(t *testing.T) {
	v := &View{All: &Overview{}}
	mark := `{"by":"%s","live":%t}`
	projects := []string{}
	for i := range 20 {
		projects = append(projects, fmt.Sprintf(`{"project":"p%d","runs":2,"working":%d,"marks":[`+mark+`,`+mark+`]}`, i, i/19, "a", false, "b", i == 19))
	}
	if err := json.Unmarshal([]byte(`{"people":[{"id":"a","name":"Ana"},{"id":"b","name":"Bo"}],"projects":[`+strings.Join(projects, ",")+`]}`), &v.All); err != nil {
		t.Fatal(err)
	}
	for width, columns := range map[int]int{60: 1, 200: 2} {
		p := &page{width: width}
		v.people(p)
		s := text(p.lines)
		first := strings.Split(s, "\n")
		if !strings.Contains(first[0], "● Bo on p19") || !strings.HasPrefix(first[2], "Bo") || !strings.HasPrefix(first[3], "├── p19") {
			t.Errorf("%d cells:\n%s", width, s)
		}
		if columns > 1 && strings.Contains(s, "• •") {
			t.Errorf("dots stand apart in a column only:\n%s", s)
		}
		if n := strings.Count(s, "p19"); n != 3 || strings.Contains(first[2], "Ana") != (columns == 2) {
			t.Errorf("%d cells, p19 %d times:\n%s", width, n, s)
		}
	}
}

func BenchmarkGraph(b *testing.B) {
	heads, clusters, links := someGraph(rand.New(rand.NewSource(1)), 8, 6)
	for b.Loop() {
		(&page{width: 200}).graph(heads, clusters, links)
	}
}
