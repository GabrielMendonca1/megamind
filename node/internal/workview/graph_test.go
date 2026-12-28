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
