package workview

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// alone is an App of one page. What the page keeps is in the page.
func alone(v *View) *App {
	return &App{companies: []string{"omni", "arca"}, shared: v.Company, tabs: []Tab{{"Work", v}}}
}

func draw(v *View, width, height int) string { return alone(v).Draw(width, height) }

func tap(v *View, key string) Action { return alone(v).Key(key) }

func press(v *View, keys ...string) (last Action) {
	for _, k := range keys {
		last = tap(v, k)
		draw(v, 80, 20)
	}
	return last
}

func manyTasks(ids ...int) *Overview {
	o := &Overview{Company: "Omni", People: []Person{{ID: "l", Name: "Leo"}}, Projects: []Project{{Project: "shop", Runs: 1, Marks: []Mark{{By: "l"}}}, {Project: "site", Runs: 1}}}
	for _, i := range ids {
		o.Tasks = append(o.Tasks, Listed{Task: fmt.Sprint("t", i), Title: fmt.Sprint("Work ", i), State: "done", Project: "shop"})
	}
	return o
}

func upTo(n int) (all []int) {
	for i := range n {
		all = append(all, i)
	}
	return all
}

func chosen(t *testing.T, v *View, want string) {
	t.Helper()
	s := draw(v, 80, 20)
	at := strings.Index(s, "❯")
	if at < 0 && want == "" {
		return
	}
	if at < 0 || !strings.Contains(strings.Split(s[at:], "\r\n")[0], want+" ") {
		t.Errorf("%s is not chosen in\n%s", want, s)
	}
}

// A refresh that brings another order, or takes other rows away, leaves the
// person on the row they chose, also when they come back to it.
func TestChosenRowSurvives(t *testing.T) {
	v := &View{Company: &Company{All: manyTasks(upTo(40)...)}}
	draw(v, 80, 20)
	press(v, "down", "down", "down")
	chosen(t, v, "Work 3")
	other := upTo(40)
	slices.Reverse(other)
	v.All = manyTasks(other...)
	v.All.Approvals = []Approval{{ID: "p", Title: "Push"}}
	chosen(t, v, "Work 3")
	press(v, "enter")
	v.One = &Task{Task: "t3", Title: "Work 3"}
	v.All = manyTasks(5, 3, 4)
	press(v, "esc")
	chosen(t, v, "Work 3")
	v.All = manyTasks(5, 4) // it is gone: the one at its place
	chosen(t, v, "Work 4")
	v.All = &Overview{}
	press(v, "down", "up", "enter", "G", "g")
}

func TestKeysMove(t *testing.T) {
	v := &View{Company: &Company{All: manyTasks(upTo(40)...)}}
	draw(v, 80, 20)
	press(v, "G")
	chosen(t, v, "Work 39")
	press(v, "k", "up")
	chosen(t, v, "Work 37")
	press(v, "g")
	chosen(t, v, "Work 0")
	press(v, "pagedown", "pagedown")
	if s := draw(v, 80, 20); !strings.Contains(s, "❯") {
		t.Errorf("the chosen row did not come along:\n%s", s)
	}
	press(v, "pageup", "pageup", "pageup", "end", "home")
	chosen(t, v, "Work 0")
	before := v.offset
	press(v, "wheeldown")
	if v.offset != before+3 {
		t.Errorf("the wheel moved %d lines", v.offset-before)
	}
	press(v, "wheelup")

	// Below the last worker there is more to read, and the way back is the same.
	v = &View{Company: &Company{}, at: spot{place: place{kind: "task", task: "t"}}, One: &Task{Task: "t", Title: "T", Version: 1, Goal: strings.Repeat("goal\n", 60), Workers: []Worker{{ID: "a", Title: "First", Version: 1}, {ID: "b", Title: "Second", Version: 1}}}}
	draw(v, 80, 20)
	press(v, "down")
	chosen(t, v, "Second")
	press(v, slices.Repeat([]string{"j"}, 30)...)
	if v.offset != 30 {
		t.Errorf("30 keys down, %d lines", v.offset)
	}
	press(v, slices.Repeat([]string{"k"}, 40)...)
	chosen(t, v, "First")
	if v.offset != 0 {
		t.Errorf("not back at the start: %d", v.offset)
	}
}

func TestFind(t *testing.T) {
	v := &View{Company: &Company{All: manyTasks(upTo(40)...)}}
	v.All.Approvals = []Approval{{ID: "p", Title: "Push it", Project: "site"}}
	draw(v, 80, 20)
	press(v, "/", "W", "o", "r", "k", "space", "3", "x", "\x01", "backspace", "7")
	s := draw(v, 80, 20)
	for want, on := range map[string]bool{"Work 37": true, "Work 3 ": false, "Push it": false, "◆ 1 thing waits for you": true, "/ Work 37▏": true, "site": false} {
		if strings.Contains(s, want) != on {
			t.Errorf("%q: %v\n%s", want, !on, s)
		}
	}
	if press(v, "enter"); press(v, "enter") != Load || v.at.task != "t37" {
		t.Error("enter did not open what was found")
	}
	press(v, "esc")
	chosen(t, v, "Work 37")
	press(v, "esc")
	chosen(t, v, "Work 37") // in the whole list again
	if s := draw(v, 80, 20); strings.Contains(s, "/ Work") {
		t.Errorf("still looking\n%s", s)
	}
	if press(v, "/", "3", "7", "right", "x"); v.at.task != "t37" {
		t.Error("a letter in the task still looks for something")
	}
	press(v, "esc", "esc")
	press(v, "/", "l", "e", "o")
	if s := draw(v, 80, 20); !strings.Contains(s, "shop") || strings.Contains(s, "site") {
		t.Errorf("not the projects of Leo\n%s", s)
	}
	press(v, "q", "q")
	if s := draw(v, 80, 20); !strings.Contains(s, "Nothing here has “leoqq”.") {
		t.Error(s)
	}
	if press(v, "esc"); v.filter != "" || press(v, "q") != Quit {
		t.Error("esc does not clear, or q does not leave")
	}
}

// While looking, what is said is about what was found: who works elsewhere is not idle, and who has nothing here is not shown.
func TestFindSaysNothingFalse(t *testing.T) {
	v := &View{Company: &Company{All: &Overview{People: []Person{{"a", "Ana", 0}, {"b", "Bo", 1}}, Projects: []Project{
		{Project: "shop", Working: 1, Runs: 1, Marks: []Mark{{By: "a", Live: true}}}, {Project: "site", Runs: 1, Marks: []Mark{{By: "b"}}}}}}}
	press(v, "/", "s", "i", "t", "e")
	if s := draw(v, 80, 20); strings.Contains(s, "Nobody is working now") || strings.Contains(s, "Ana") || !strings.Contains(s, "Nobody works on what you look for now.") || !strings.Contains(s, "Bo") {
		t.Error(s)
	}
}
