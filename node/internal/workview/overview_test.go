package workview

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// In a small window the first lines say what waits and who is on what, and what
// waits stays in sight below too.
func TestOverviewAtAGlance(t *testing.T) {
	marks, projects := []string{}, []string{}
	for i := range 5 {
		marks = append(marks, fmt.Sprintf(`{"project":"p%d","working":1,"runs":1,"marks":[{"by":"a","live":true},{"by":"b","live":%v}]}`, i, i == 1))
	}
	projects = append(projects, marks...)
	raw := `{"company":"Omni","people":[{"id":"a","name":"Ana"},{"id":"b","name":"Leo"}],"projects":[` + strings.Join(projects, ",") + `],
"tasks":[{"task":"t1","title":"Old","state":"done"},{"task":"t2","title":"Now","state":"running"}],
"approvals":[{"id":"1","title":"Merge the exact invoice totals into main","project":"shop"},{"id":"2","title":"Push","project":"site"}]}`
	v := &View{}
	if err := json.Unmarshal([]byte(raw), &v.All); err != nil {
		t.Fatal(err)
	}
	screen := func() []string {
		lines := strings.Split(v.Draw(60, 20), "\r\n")
		for i := range lines {
			lines[i] = strings.TrimSpace(lines[i])
		}
		return lines
	}
	want := []string{"Omni", "", "◆ 2 things wait for you", "❯ Merge the exact invoice totals into main   shop", "Push                                       site", "", "● Ana on p0, p1 and 3 more   Leo on p1"}
	if got := screen()[:len(want)]; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for range 3 {
		v.Key("down")
	}
	s := strings.Join(screen(), "\n")
	if !strings.HasPrefix(s, "Omni") || !strings.Contains(strings.Split(s, "\n")[0], "◆ 2 things wait for you") {
		t.Errorf("below, nothing says what waits\n%s", s)
	}
	if now, old := strings.Index(s, "● Now"), strings.Index(s, "✓ Old"); now < 0 || old < now {
		t.Errorf("what runs is not first\n%s", s)
	}
	v = &View{All: &Overview{Company: "Omni"}}
	if s := screen()[0]; !strings.HasSuffix(s, "nothing waits for you") {
		t.Error(s)
	}
	if err := json.Unmarshal([]byte(`{"projects":[{"project":"shop","working":1,"runs":1,"marks":[{"by":"gone","live":true}]}]}`), &v.All); err != nil { // the server does not name them
		t.Fatal(err)
	}
	if s := strings.Join(screen(), "\n"); !strings.Contains(s, "Somebody is working now.") {
		t.Error(s)
	}
}
