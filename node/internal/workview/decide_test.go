package workview

import (
	"strings"
	"testing"
)

// A yes needs the key of this computer, a no the same key twice, and only where the request is on the screen.
func TestDecide(t *testing.T) {
	v := &View{Company: &Company{All: &Overview{Company: "A", Approvals: []Approval{{ID: "p", Title: "Push", Command: "git push"}}}}}
	draw(v, 100, 40)
	for _, key := range []string{"a", "d", "d"} {
		if got := tap(v, key); got != Redraw {
			t.Fatalf("%s on the overview: %v", key, got)
		}
	}
	tap(v, "enter")
	if s := draw(v, 100, 40); !strings.Contains(s, "set up your fingerprint") || strings.Contains(s, "a approve") || tap(v, "a") != Redraw {
		t.Fatalf("without a key here:\n%s", s)
	}
	v.Signer = "K"
	if tap(v, "a") != Redraw {
		t.Fatal("approved with a key the server does not know")
	}
	v.All.ApprovalKey = "K"
	if s := draw(v, 100, 40); !strings.Contains(s, "a approve") || !strings.Contains(s, "fingerprint") {
		t.Fatalf("with a key here:\n%s", s)
	}
	if tap(v, "d") != Redraw || tap(v, "j") != Redraw || tap(v, "d") != Redraw || !strings.Contains(draw(v, 100, 40), "Press d again") {
		t.Fatal("d, another key, d is not twice")
	}
	if v.key("d") != decline || v.key("a") != approve {
		t.Fatal("d twice declines, a approves")
	}
	v.Busy = true
	if tap(v, "a") != Redraw || tap(v, "d") != Redraw || tap(v, "d") != Redraw {
		t.Fatal("a second answer while one is on its way")
	}
	v.Busy, v.Said = false, "Approved."
	v.drop("p")
	if s := draw(v, 100, 40); !strings.Contains(s, "Approved.") || v.Asked() != nil {
		t.Fatalf("after it:\n%s", s)
	}
	long := "git push" + strings.Repeat(" origin", 60)
	if s := ApprovalText(Approval{ID: "x", Command: long}, 0); strings.Contains(s, "You decide") || !strings.Contains(s, "┃ "+long+"\n") {
		t.Fatalf("printed:\n%s", s)
	}
}

// mm approve starts where the person decides: at the only request, or at the list.
func TestAppStartsAtWhatWaits(t *testing.T) {
	a, b := Approval{ID: "a", Title: "Publish", Command: "make publish"}, Approval{ID: "b", Title: "Delete"}
	for want, all := range map[string][]Approval{"make publish": {a}, "2 things wait for you": {a, b}} {
		c := &Company{All: &Overview{Company: "Omni", Approvals: all}}
		x := NewApp([]string{"omni"}, 0, func(int) (*Company, []Tab) { return c, []Tab{{"Home", NewHive(c)}, {"Work", NewWork(c)}} })
		x.Show(AtWhatWaits(*c.All))
		if s := x.Draw(80, 24); !strings.Contains(s, want) || !strings.Contains(s, "[2 Work]") {
			t.Errorf("no %q in\n%s", want, s)
		}
	}
}
