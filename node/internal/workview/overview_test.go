package workview

import (
	"encoding/json"
	"fmt"
	"math/rand"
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
	v := &View{Company: &Company{}}
	if err := json.Unmarshal([]byte(raw), &v.All); err != nil {
		t.Fatal(err)
	}
	screen := func() []string {
		lines := strings.Split(draw(v, 60, 20), "\r\n")
		for i := range lines {
			lines[i] = strings.TrimSpace(lines[i])
		}
		return lines
	}
	want := []string{"◆ 2 things wait for you   Omni", "", "◆ 2 things wait for you", "❯ Merge the exact invoice totals into main   shop", "Push                                       site", "", "● Ana on p0, p1 and 3 more · Leo on p1"}
	if got := screen()[:len(want)]; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for range 3 {
		tap(v, "down")
	}
	s := strings.Join(screen(), "\n")
	if !strings.Contains(strings.Split(s, "\n")[0], "◆ 2 things wait for you") {
		t.Errorf("below, nothing says what waits\n%s", s)
	}
	if now, old := strings.Index(s, "●   Now"), strings.Index(s, "✓ ❯ Old"); now < 0 || old < now {
		t.Errorf("what runs is not first\n%s", s)
	}
	v = &View{Company: &Company{All: &Overview{Company: "Omni"}}}
	if s := screen()[0]; s != "Omni" {
		t.Error(s)
	}
	if err := json.Unmarshal([]byte(`{"projects":[{"project":"shop","working":1,"runs":1,"marks":[{"by":"gone","live":true}]}]}`), &v.All); err != nil { // the server does not name them
		t.Fatal(err)
	}
	if s := strings.Join(screen(), "\n"); !strings.Contains(s, "Somebody is working now.") {
		t.Error(s)
	}
}

// company is made up: who works on what, and how much, comes from r.
func company(t testing.TB, r *rand.Rand, people, projects int) *Overview {
	t.Helper()
	names := []string{"Gabriel", "Leo", "Daniel", "Ana Clara Monteiro", "Bo", "Fernanda", "日本", "Christina", "Marcelo", "Priscila", "X", "Zé"}
	places := []string{"megamind", "mainframe", "agent", "shop", "site", "long-project-name-for-the-warehouse", "billing", "docs", "mobile-app", "infra", "data-import", "website-2027", "support", "research", "payments", "translations", "search", "design-system", "ops", "archive"}
	all := &Overview{}
	r.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	for i, name := range names[:people] {
		all.People = append(all.People, Person{ID: name, Name: name, Color: i})
	}
	for _, place := range places[:projects] {
		marks, working := []string{}, 0
		for _, h := range r.Perm(people)[:1+r.Intn(min(3, people))] {
			on := r.Intn(2)
			working += on
			for i := range 1 + r.Intn(20) {
				marks = append(marks, fmt.Sprintf(`{"by":%q,"live":%t}`, names[h], i < on))
			}
		}
		x := Project{}
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"project":%q,"working":%d,"runs":%d,"marks":[%s]}`, place, working, len(marks), strings.Join(marks, ","))), &x); err != nil {
			t.Fatal(err)
		}
		all.Projects = append(all.Projects, x)
	}
	return all
}

// With any company from 60 columns on, neither the words nor the graph cut a name or a line.
func TestPeopleCutsNothing(t *testing.T) {
	for seed := range int64(60) {
		r := rand.New(rand.NewSource(seed))
		for _, people := range []int{1, 3, 8} {
			for _, projects := range []int{1, 6, 20} {
				all := company(t, r, people, projects)
				for _, width := range []int{58, 78, 108, 198} {
					p := &page{width: width}
					(&View{Company: &Company{All: all}}).people(p)
					s := text(p.lines)
					for _, l := range p.lines {
						if l.width() > width {
							s += fmt.Sprintf("… %d in %q\n", l.width(), text([]line{l}))
						}
					}
					for _, x := range all.Projects {
						for _, m := range x.Marks {
							if !strings.Contains(s, x.Project) || !strings.Contains(s, m.By) {
								t.Fatalf("no %s or %s in\n%s", x.Project, m.By, s)
							}
						}
					}
					for _, a := range all.People { // two names never read as one
						for _, b := range all.People {
							if strings.Contains(s, a.Name+b.Name) || strings.Contains(s, a.Name+" "+b.Name) {
								s += "… " + a.Name + b.Name
							}
						}
					}
					if strings.Contains(s, "…") {
						t.Fatalf("seed %d, %d people, %d projects, %d cells:\n%s", seed, people, projects, width, s)
					}
				}
			}
		}
	}
}
