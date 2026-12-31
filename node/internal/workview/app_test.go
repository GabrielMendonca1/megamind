package workview

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// notes is a page with a text field and rows, as small as one can be.
type notes struct {
	Frame
	text    string
	writing bool
	loads   int
	answer  error
	act     Action
}

func (n *notes) Load() Work {
	n.loads++
	mine := n.loads
	return func(context.Context) (func(), error) { return func() { n.text = strings.Repeat("x", mine) }, n.answer }
}
func (n *notes) Draw(p *page) {
	p.prose(ink, "text "+n.text)
	p.list([]entry{{to: place{id: "one"}, name: "one"}, {to: place{id: "two"}, name: "two"}, {to: place{id: "three"}, name: "three"}})
}
func (n *notes) Typing() bool          { return n.writing }
func (n *notes) Footer(width int) line { return keys(width, [2]string{"w", "write"}) }
func (n *notes) Key(key string) Action {
	if n.writing {
		n.text, _ = typed(n.text, key)
		return Redraw
	} else if key == "x" {
		return n.act
	}
	return nil
}

func fullCompany() *Company {
	return &Company{V2: true, Signer: "K", All: &Overview{Company: "Omni", ApprovalKey: "K", People: []Person{{ID: "a", Name: "Ana"}, {ID: "b", Name: "Bo"}, {ID: "c", Name: "Cleo"}},
		Projects:  []Project{{Project: "shop", Marks: []Mark{{"a", true}, {"b", true}, {"c", false}}}, {Project: "site", Marks: []Mark{{"a", true}}}},
		Approvals: []Approval{{ID: "p", Title: "Push the prices", Project: "shop", Command: "git push"}},
		Hive: &Hive{On: true, There: true, Computer: "vm", Device: "v", LookMinutes: 15, Model: "anthropic/x", Reviewer: "openai-codex/y", Computers: []HiveComputer{{ID: "m", Label: "Mac", Here: true}, {ID: "v", Label: "vm"}},
			State: &HiveState{LookedAt: time.Now().Add(-4 * time.Minute).Format(time.RFC3339), Accounts: []HiveAccount{{Name: "github", Connected: true}, {Name: "claude", Connected: true, Week: &Use{Used: 40}}, {Name: "chatgpt", Connected: true, Week: &Use{Used: 81}}},
				Projects: struct {
					On           bool
					Here, Failed int
				}{true, 3, 0}},
			Signals: []Signal{{Key: "s1", Kind: "board", State: "working", Project: "shop"}, {Key: "s2", Kind: "github_issue", State: "waiting", Project: "site", Text: "Old ones too?\x1b[2J"}}}}}
}

func fullApp(c *Company, more ...Tab) *App {
	home := NewHome(c, func(context.Context) *Limit { return nil }, func(context.Context) *Wrong { return nil })
	return NewApp([]string{"omni", "arca"}, 0, func(i int) (*Company, []Tab) {
		if i > 0 {
			c = &Company{All: &Overview{Company: "Arca"}}
		}
		return c, append([]Tab{{"Home", home}, {"Work", NewWork(c)}, {"Hive", NewHive(c)}}, more...)
	})
}

func shows(t *testing.T, a *App, want ...string) string {
	t.Helper()
	s := a.Draw(100, 30)
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("no %q in\n%s", w, s)
		}
	}
	return s
}

func do(a *App, keys ...string) (last Action) {
	for _, k := range keys {
		last = a.Key(k)
		a.Draw(100, 30)
	}
	return last
}

// Home has first what waits, and each line opens its page; esc comes back from there.
func TestHome(t *testing.T) {
	a := fullApp(fullCompany())
	s, at := shows(t, a), -1
	for _, want := range []string{"[1 Home]", "◆ 2 things wait for you", "Omni", "❯ Push the prices", "approve", "Old ones too?", "answer", "Working now", "Ana", "shop, site", "Bo", "On", "1 thing in work", "ChatGPT on vm", "81% of the week"} {
		next := strings.Index(s, want)
		if next <= at {
			t.Fatalf("%q is missing or not in its place in\n%s", want, s)
		}
		at = next
	}
	if strings.Contains(s, "Cleo") || strings.ContainsRune(s, 0x1b) {
		t.Error(s)
	}
	do(a, "enter")
	shows(t, a, "[2 Work]", "git push", "a approve")
	do(a, "esc")
	shows(t, a, "[1 Home]")
	do(a, "down", "enter")
	shows(t, a, "[3 Hive]", "❯ GitHub issue", "c answer")
	do(a, "esc")
	shows(t, a, "[1 Home]", "◆ ❯ Old ones")
	do(a, "down", "down")
	shows(t, a, "● ❯ Bo")
}

// What is wrong with this computer is said once, with the way to mend it, also when nothing came from a server.
func TestHomeSaysWhatIsWrong(t *testing.T) {
	c := &Company{Key: func() string { return "" }, Get: func(context.Context, string, any) error { return errors.New("nobody there") }}
	page := NewHome(c, func(context.Context) *Limit { return nil }, func(context.Context) *Wrong {
		return &Wrong{Trouble{"Not signed in.", "Sign in under Accounts."}, "Accounts", "Sign in"}
	})
	a := NewApp([]string{""}, 0, func(int) (*Company, []Tab) { return c, []Tab{{"Home", page}, {"Accounts", &notes{}}} })
	a.Load(t.Context())()()
	if s := shows(t, a, "✗ Not signed in.", "❯ Sign in"); strings.Contains(s, "nobody there") || strings.Contains(s, "Asking") {
		t.Error(s)
	}
	do(a, "enter")
	shows(t, a, "[2 Accounts]")
}

// Numbers and tab work everywhere but in a text, and a page is as the person left it.
func TestPagesKeepTheirPlace(t *testing.T) {
	n := &notes{}
	a := fullApp(fullCompany(), Tab{"Notes", n})
	do(a, "4", "down", "1")
	shows(t, a, "[1 Home]")
	do(a, "4")
	shows(t, a, "[4 Notes]", "❯ two", "w write")
	n.writing = true
	if do(a, "1", "q", "tab", "space", "?", "paste:a\nb"); n.text != "1q ?a b" {
		t.Errorf("%q", n.text)
	}
	shows(t, a, "[4 Notes]", "Omni")
	if n.writing = false; do(a, "q") != Quit || do(a, "quit") != Quit {
		t.Error("q does not leave")
	}
	do(a, "2", "?")
	shows(t, a, "the network", "the next company", "1 – 4")
	do(a, "?", "tab")
	shows(t, a, "[2 Work]", "Arca")
	if s := a.Draw(60, 20); strings.Contains(s, "Home") || !strings.Contains(s, " 1 [2 Work] 3  4 ") {
		t.Errorf("a small window:\n%s", s)
	}
}

// The last question counts, an error leaves what was there, and a page loads when its time has come.
func TestLoads(t *testing.T) {
	n := &notes{Frame: Frame{Every: time.Hour}}
	a := fullApp(fullCompany(), Tab{"Notes", n})
	a.Show(Open{Tab: "Notes"})
	if !a.Due() {
		t.Fatal("a new page does not load")
	}
	old := a.Load(t.Context())
	late := old()
	a.Load(t.Context())()()
	if late(); n.text != "xx" || a.Due() {
		t.Errorf("text %q, due %v", n.text, a.Due())
	}
	n.answer = Trouble{"The server does not answer.", "Check your network."}
	a.Load(t.Context())()()
	n.At = n.At.Add(-3 * time.Minute)
	shows(t, a, "✗ The server does not answer.", "3 minutes old", "text xxx")
}

// A slow change says that it is on its way, is not begun twice, and then the page loads again.
func TestAside(t *testing.T) {
	n, done := &notes{Frame: Frame{Every: time.Hour}}, 0
	n.act = Aside{"Sending…", func(context.Context) (func(), error) { return func() { done++ }, errors.New("it said no") }}
	a := fullApp(fullCompany(), Tab{"Notes", n})
	a.Show(Open{Tab: "Notes"})
	a.Load(t.Context())()()
	x, ok := a.Key("x").(Aside)
	if !ok {
		t.Fatal("no Aside")
	}
	end := a.Do(t.Context(), x)()
	shows(t, a, "Sending…")
	if a.Key("x") != Redraw {
		t.Error("begun twice")
	}
	a.Key("1") // the answer is for the page that asked
	if end(); done != 1 {
		t.Error("not applied")
	}
	if s := shows(t, a, "[1 Home]"); strings.Contains(s, "it said no") {
		t.Error(s)
	}
	a.Show(Open{Tab: "Notes"})
	if shows(t, a, "it said no"); !a.Due() {
		t.Error("does not load again")
	}
	a.Key("down")
	if s := shows(t, a); strings.Contains(s, "it said no") {
		t.Error("said for ever")
	}
}

// Another account while mm is open: the page stays, and so does the company if it is still there.
func TestSetCompanies(t *testing.T) {
	a := fullApp(fullCompany())
	do(a, "3", "tab")
	pages := func(int) (*Company, []Tab) {
		c := &Company{All: &Overview{}}
		return c, []Tab{{"Home", NewHive(c)}, {"Work", NewWork(c)}, {"Hive", NewHive(c)}}
	}
	a.SetCompanies([]string{"new", "arca"}, 0, pages)
	shows(t, a, "[3 Hive]", "arca")
	a.SetCompanies([]string{"new"}, 0, pages)
	shows(t, a, "[3 Hive]", "new")
}

// The setup shows while a step is missing, and says where to do it.
func TestHiveSetup(t *testing.T) {
	c := fullCompany()
	h := c.All.Hive
	a := fullApp(c, Tab{"Accounts", &notes{}}, Tab{"Settings", &notes{}})
	do(a, "3")
	if s := shows(t, a, "● On", "vm is connected", "Looked 4 minutes ago"); strings.Contains(s, "Set it up") {
		t.Errorf("all is there\n%s", s)
	}
	h.State.Accounts[2].Connected = false
	shows(t, a, "Set it up", "✓   GitHub", "✓   Claude", "○   ChatGPT", "checks the work")
	do(a, "g", "down", "down", "down", "enter")
	shows(t, a, "[3 Hive]", "Do this on vm: open mm there, page Accounts.")
	h.Computers[1].Here = true
	do(a, "enter")
	shows(t, a, "[4 Accounts]")

	c.All.Hive = &Hive{LookMinutes: 15, Model: "anthropic/x", Reviewer: "openai-codex/y", Computers: []HiveComputer{{ID: "m", Label: "Mac", Here: true, State: h.State}}}
	a.Show(Open{Tab: "Hive"})
	shows(t, a, "○ Off", "A computer", "✓   GitHub", "✓   Your fingerprint", "Turn it on")
	do(a, "g", "enter")
	shows(t, a, "[5 Settings]")
	c.All.Hive, c.V2 = &Hive{On: true, There: true}, false // of a server that is older
	a.Show(Open{Tab: "Hive"})
	if s := shows(t, a, "Ask its owner to update it."); strings.Contains(s, "Set it up") {
		t.Error(s)
	}
}
