package workview

import (
	"encoding/json"
	"strings"
	"testing"
)

const overview = `{"company":"Omni","people":[{"id":"a","name":"Ana","color":0},{"id":"b","name":"日本\u001b[2J","color":9}],
"projects":[{"project":"shop","working":1,"runs":30,"marks":[{"by":"a","live":true},{"by":"b"}]},{"project":"site","runs":1,"marks":[{"by":"b"}]}],
"tasks":[{"task":"t1","title":"Totals\u202e\u0007 of a very long title that does not fit in a small window at all","by":"Ana","project":"shop","state":"running","workers":2,"spent_usd":1.5,"at":"1m ago"},{"task":"t2","title":"Second","state":"done"}],
"approvals":[{"id":"p","title":"Push","command":"git push\u001b]0;x\u0007","diff":"+new\n-old"}]}`

const oneTask = `{"task":"t1","title":"Totals","goal":"Right totals","state":"running","version":2,"workers":[
{"id":"w1","title":"Cause","state":"done","access":"read","model":"a/b","version":2,"result":"What changed: nothing","run_list":[{"run":"work","model":"a/b","cost_usd":0.5}]},
{"id":"w2","title":"Fix","state":"working","access":"change","model":"b","version":1,"run_list":[{"run":"work","model":"b","live":true}]}]}`

func newView(t *testing.T) *View {
	t.Helper()
	v := &View{Companies: []string{"omni", "arca"}}
	if err := json.Unmarshal([]byte(overview), &v.All); err != nil {
		t.Fatal(err)
	}
	return v
}

// Every line has the width of the window, and nothing others wrote moves the cursor.
func TestDrawFits(t *testing.T) {
	v := newView(t)
	for _, size := range [][2]int{{24, 8}, {40, 12}, {80, 24}, {200, 60}} {
		s := v.Draw(size[0], size[1])
		if strings.ContainsAny(s, "\x1b\x07\u202e") {
			t.Fatalf("control characters at %v: %q", size, s)
		}
		lines := strings.Split(s, "\r\n")
		if len(lines) != size[1] {
			t.Errorf("%v: %d lines", size, len(lines))
		}
		for _, l := range lines[:len(lines)-1] {
			if textWidth(l) != size[0] {
				t.Errorf("%v: %d cells in %q", size, textWidth(l), l)
			}
		}
	}
}

func TestKeysWalk(t *testing.T) {
	v := newView(t)
	draw := func(want ...string) {
		t.Helper()
		s := v.Draw(100, 40)
		for _, w := range want {
			if !strings.Contains(s, w) {
				t.Fatalf("no %q in\n%s", w, s)
			}
		}
	}
	draw("1 thing waits for you", "❯ Push", "1 working", "1 person at work on 1 project")
	if v.Key("enter") != Load {
		t.Fatal("enter did not open the approval")
	}
	draw("git push", "+ new", "by nobody")
	v.Key("esc")
	draw()
	v.Key("down")
	draw("❯ ● Totals")
	if v.Key("enter") != Load || v.Task() != "t1" {
		t.Fatal("enter did not open the task")
	}
	draw("Loading")
	if err := json.Unmarshal([]byte(oneTask), &v.One); err != nil {
		t.Fatal(err)
	}
	draw("version 2, the newest", "○┄┄┄ ❯ Cause", "● working")
	v.Key("enter")
	draw("What changed: nothing", "only reads")
	v.Key("esc")
	v.Key("esc")
	draw("❯ ● Totals") // back where it was
	if v.Key("tab") != Load || v.Company != 1 || v.All != nil {
		t.Error("tab did not go to the other company")
	}
	if v.Key("esc") != Quit {
		t.Error("esc does not close the overview")
	}
}

func TestWrap(t *testing.T) {
	for _, tc := range []struct{ in, want string }{{"one two three", "one two|three"}, {"abcdefghijkl", "abcdefgh|ijkl"}, {"a\n\nb", "a||b"}, {"日本日本日", "日本日本|日"}} {
		if got := strings.Join(wrap(tc.in, 8), "|"); got != tc.want {
			t.Errorf("%q: %q", tc.in, got)
		}
	}
}
