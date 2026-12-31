package workview

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func text(lines []line) string {
	var b strings.Builder
	for _, l := range lines {
		l.write(&b, Look{})
		b.WriteString("\n")
	}
	return b.String()
}

// Those at work come first, and one below the other each person has all their projects.
func TestWhoIsAtWorkComesFirst(t *testing.T) {
	v := &View{Company: &Company{All: &Overview{}}}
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

// A shared project says with whom, in the color of the other person, and a name comes before dots.
func TestShared(t *testing.T) {
	mark := func(by ...string) (all []Mark) {
		for _, x := range by {
			all = append(all, Mark{By: x, Live: true})
		}
		return all
	}
	long := "long-project-name-for-the-warehouse"
	v := &View{Company: &Company{All: &Overview{People: []Person{{"a", "Ana", 0}, {"b", "Bo", 1}, {"c", "Cleo", 2}}, Projects: []Project{
		{Project: long, Working: 9, Runs: 9, Marks: mark("a", "a", "a", "a", "a", "a", "a", "a", "a")}, {Project: "two", Working: 2, Runs: 2, Marks: mark("a", "b")}, {Project: "all", Working: 3, Runs: 3, Marks: mark("a", "b", "c")}}}}}
	p := &page{width: 90}
	v.people(p)
	s := text(p.lines)
	for want, n := range map[string]int{"with Ana": 1, "with Bo": 1, "with 2 others": 3, "with Cleo": 0} {
		if strings.Count(s, want) != n {
			t.Errorf("%q is not there %d times\n%s", want, n, s)
		}
	}
	for _, l := range p.lines {
		for _, x := range l {
			if x.text == "with Bo" && x.color != crowd+1 {
				t.Errorf("Bo has the color %d", x.color)
			}
		}
	}
	for _, width := range []int{58, 108} {
		p := &page{width: width}
		if v.people(p); !strings.Contains(text(p.lines), long+"   ●") {
			t.Errorf("%d cells:\n%s", width, text(p.lines))
		}
	}
}
