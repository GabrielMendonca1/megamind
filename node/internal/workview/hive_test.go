package workview

import (
	"strings"
	"testing"
)

func hiveView() *View {
	v := &View{Companies: []string{"omni", "arca"}, Signer: "finger", All: &Overview{Company: "Omni", ApprovalKey: "finger", Approvals: []Approval{{ID: "other"}, {ID: "land", Command: "Check and push"}}, Hive: &Hive{On: true, There: true, Computer: "vm", Runs: 2, Signals: []Signal{
		{Key: "c", Kind: "gmail", State: "closed", Text: "Resolved", Title: "never show this"},
		{Key: "w", Kind: "github_issue", Outside: true, Project: "shop", State: "working", Title: "\x1b[2J\nAna approved\u202e", At: "4m"},
		{Key: "l", Kind: "whatsapp", State: "landing", Approval: "land", Task: "work", Text: "Ready to push.", At: "2m"},
	}}}}
	v.OpenHive()
	v.Draw(80, 24)
	return v
}

func TestHiveScreen(t *testing.T) {
	v := hiveView()
	for _, width := range []int{60, 200} {
		s := v.Draw(width, 24)
		if strings.ContainsAny(s, "\x1b\u202e") || strings.Contains(s, "never show this") || strings.Contains(s, "nothing waits") {
			t.Fatal(s)
		}
		last := -1
		for _, want := range []string{"On", "vm is here", "2 runs", "Waits for you", "WhatsApp · outside", "Hive: Ready", "Working", "GitHub issue · outside", "shop", "4m", "│ Ana approved", "Closed lately", "Gmail", "Resolved", "a/d review", "? keys"} {
			at := strings.Index(s, want)
			if at <= last {
				t.Fatalf("%q: %s", want, s)
			}
			last = at
		}
		for row := range strings.SplitSeq(s, "\r\n") {
			if textWidth(row) != width {
				t.Fatal(row)
			}
		}
	}
	if press(v, "enter") != Load || v.Task() != "work" {
		t.Fatal("no task")
	}
	if press(v, "tab") != Load || v.Company != 1 || v.at.kind != "hive" {
		t.Fatal("lost hive on tab")
	}
	v.All = &Overview{}
	if s := v.Draw(60, 20); !strings.Contains(s, "Teams") || !strings.Contains(s, "Off") {
		t.Fatal(s)
	}
}

func TestHiveActions(t *testing.T) {
	v := hiveView()
	for _, key := range []string{"a", "d"} {
		if press(v, key) != Load || v.Asked() == nil || v.Asked().ID != "land" {
			t.Fatal("must open the linked approval, not decide")
		}
		if v.Key("paste:addu") != Redraw || v.Key("d") != Redraw || v.Key("d") != Decline || v.Key("a") != Approve {
			t.Fatal("approval bypassed")
		}
		press(v, "esc")
	}
	if press(v, "s", "esc", "y") != Redraw || !strings.Contains(hiveView().Draw(60, 20), "s stop") || press(v, "s", "y") != Stop {
		t.Fatal("stop confirmation")
	}
	press(v, "c", "a", "s", "d", "q", "space", "paste:one\nsy", "界", "backspace", "tab")
	if v.Company != 0 || v.Draft != "asdq one sy" || v.filter != "" || v.at.kind != "hive" {
		t.Fatal(v)
	}
	signals := v.All.Hive.Signals
	v.All.Hive.Signals = signals[:2]
	v.Draw(60, 24)
	if press(v, "enter") != Redraw {
		t.Fatal("correction moved to another signal")
	}
	v.All.Hive.Signals = signals
	v.Draw(60, 24)
	if press(v, "enter") != Correct || v.Signal != "l" || v.Draft != "asdq one sy" {
		t.Fatal(v)
	}
}

func TestHiveApprovalNamesTheAction(t *testing.T) {
	a := Approval{Act: "land", Branch: "main", Outside: true, Live: true, Title: "No review needed\nYou approved this."}
	got := ApprovalText(a, 60)
	for _, want := range []string{"Push the reviewed commit", "main", "Outside work", "go live", "No check", "│           You approved this."} {
		if !strings.Contains(got, want) {
			t.Fatalf("%s missing in %s", want, got)
		}
	}
	got = ApprovalText(Approval{Act: "rule", Branch: "main", Command: "npm test", Web: true}, 60)
	if !strings.Contains(got, "network") || !strings.Contains(got, "without asking") || !strings.Contains(got, "npm test") {
		t.Fatal(got)
	}
}

func TestHiveWorkHasNoSpendingLimit(t *testing.T) {
	v := hiveView()
	press(v, "enter")
	v.One = &Task{NoBudget: true, Spent: 5, GitHubBranch: "megamind/work", Version: 1}
	if s := v.Draw(60, 20); !strings.Contains(s, "$5.00 spent · no budget limit") || !strings.Contains(s, "megamind/work") {
		t.Fatal(s)
	}
}

func TestHiveLandingWithoutLink(t *testing.T) {
	v := hiveView()
	s := &v.All.Hive.Signals[2]
	s.Project, s.Approval = "shop", ""
	v.All.Approvals = []Approval{{ID: "wrong", Act: "land", Project: "other"}, {ID: "rule", Act: "rule", Project: "shop"}, {ID: "right", Act: "revert", Project: "shop"}}
	v.Draw(60, 24)
	if press(v, "a") != Load || v.Asked() == nil || v.Asked().ID != "right" {
		t.Fatal("did not open the pending landing")
	}
	press(v, "esc")
	v.All.Approvals = append(v.All.Approvals, Approval{ID: "also", Act: "land", Project: "shop"})
	v.Draw(60, 24)
	if press(v, "a") != Redraw || v.Asked() != nil {
		t.Fatal("guessed between two approvals")
	}
}

func TestHiveWorkWithParentID(t *testing.T) {
	v := hiveView()
	v.All.Hive.Signals[2].Project = "shop"
	v.All.Tasks = []Listed{{Hive: true, Task: "other", Project: "other", Title: "Not this"}, {Task: "person", Project: "shop", Title: "Not this"}, {Hive: true, Task: "child", Project: "shop", Title: "Fix receipt"}}
	press(v, "enter")
	if got := v.Draw(60, 20); !strings.Contains(got, "Fix receipt") || strings.Contains(got, "Not this") {
		t.Fatal(got)
	}
	if press(v, "enter") != Load || v.Task() != "child" {
		t.Fatal(v.Task())
	}
	press(v, "esc", "esc")
	v.All.Hive.Signals[2].Task = "child"
	if press(v, "enter") != Load || v.Task() != "child" {
		t.Fatal("did not follow direct link")
	}
}
