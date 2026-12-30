package workview

import (
	"strings"
	"testing"
)

// A yes needs the key of this computer, a no the same key twice, and only where the request is on the screen.
func TestDecide(t *testing.T) {
	v := &View{Companies: []string{"a"}, All: &Overview{Company: "A", Approvals: []Approval{{ID: "p", Title: "Push", Command: "git push"}}}}
	v.Draw(100, 40)
	for _, key := range []string{"a", "d", "d"} {
		if got := v.Key(key); got != Redraw {
			t.Fatalf("%s on the overview: %v", key, got)
		}
	}
	v.Key("enter")
	if s := v.Draw(100, 40); !strings.Contains(s, "mm approve setup") || strings.Contains(s, "a approve") || v.Key("a") != Redraw {
		t.Fatalf("without a key here:\n%s", s)
	}
	v.Signer = "K"
	if v.Key("a") != Redraw {
		t.Fatal("approved with a key the server does not know")
	}
	v.All.ApprovalKey = "K"
	if s := v.Draw(100, 40); !strings.Contains(s, "a approve") || !strings.Contains(s, "fingerprint") {
		t.Fatalf("with a key here:\n%s", s)
	}
	if v.Key("d") != Redraw || v.Key("j") != Redraw || v.Key("d") != Redraw || !strings.Contains(v.Draw(100, 40), "Press d again") {
		t.Fatal("d, another key, d is not twice")
	}
	if v.Key("d") != Decline || v.Key("a") != Approve {
		t.Fatal("d twice declines, a approves")
	}
	v.Deciding = true
	if v.Key("a") != Redraw || v.Key("d") != Redraw || v.Key("d") != Redraw {
		t.Fatal("a second answer while one is on its way")
	}
	v.Deciding, v.Said = false, "Approved."
	v.Drop("p")
	if s := v.Draw(100, 40); !strings.Contains(s, "Approved.") || v.Asked() != nil {
		t.Fatalf("after it:\n%s", s)
	}
	long := "git push" + strings.Repeat(" origin", 60)
	if s := ApprovalText(Approval{ID: "x", Command: long}, 0); strings.Contains(s, "You decide") || !strings.Contains(s, "┃ "+long+"\n") {
		t.Fatalf("printed:\n%s", s)
	}
}

// mm approve starts where the person decides: at the only request, or at the list.
func TestAskStartsAtWhatWaits(t *testing.T) {
	a, b := Approval{ID: "a", Title: "Publish"}, Approval{ID: "b", Title: "Delete"}
	v := &View{Companies: []string{"omni"}}
	if v.Ask(Overview{Approvals: []Approval{a}}); v.Asked() == nil || v.Asked().ID != "a" || v.Task() != "" {
		t.Error("not at the request")
	}
	if v = (&View{Companies: []string{"omni"}}); true {
		v.Ask(Overview{Approvals: []Approval{a, b}})
	}
	if v.Asked() != nil || !strings.Contains(v.Draw(80, 20), "2 things wait for you") {
		t.Error("not at the list")
	}
}
