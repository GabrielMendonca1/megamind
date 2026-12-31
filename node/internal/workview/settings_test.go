package workview

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/agentlogin"
)

// open is one page in an App, already loaded. step presses keys and does what they are for, except to leave the screen.
type opened struct {
	*App
	t       *testing.T
	outside int
}

func openPage(t *testing.T, c *Company, p Page) *opened {
	o := &opened{App: NewApp([]string{"omni"}, 0, func(int) (*Company, []Tab) { return c, []Tab{{"Page", p}} }), t: t}
	o.settle()
	return o
}

func (o *opened) settle() string {
	if o.Due() {
		if work := o.Load(o.t.Context()); work != nil {
			work()()
		}
	}
	return o.Draw(80, 40)
}

func (o *opened) step(keys ...string) (screen string) {
	for _, k := range keys {
		switch act := o.Key(k).(type) {
		case Aside:
			o.Do(o.t.Context(), act)()()
		case InTerminal:
			o.outside++
			o.Ran(nil)
		}
		screen = o.settle()
	}
	return screen
}

func hasAll(t *testing.T, screen string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(screen, w) {
			t.Fatalf("no %q in\n%s", w, screen)
		}
	}
}

func hiveCompany(h *Hive, key string) *Company {
	c := &Company{V2: true, Key: func() string { return "K" }}
	c.Get = func(_ context.Context, _ string, into any) error {
		x := *h
		*into.(*Overview) = Overview{Company: "Omni", ApprovalKey: key, Hive: &x, Spent: &Spent{Today: 1.2, Week: 9.8, HiveWeek: 3}}
		return nil
	}
	return c
}

func settingsOf(t *testing.T, h *Hive, key string) (*opened, *[]HiveSet, *[]map[string]any) {
	set, told := &[]HiveSet{}, &[]map[string]any{}
	c := hiveCompany(h, key)
	c.Tell = func(_ context.Context, body map[string]any) error { *told = append(*told, body); return nil }
	return openPage(t, c, NewSettings(c, SettingsDoor{
		Look: func(context.Context) (Mine, error) { return Mine{Version: "1.0"}, nil },
		Finger: func(context.Context, io.Reader, io.Writer) error {
			return nil
		},
		Set: func(_ context.Context, _ Overview, to HiveSet) error { *set = append(*set, to); return nil },
	})), set, told
}

var vm, mac = HiveComputer{ID: "vm", Label: "omni-vm", State: &HiveState{Accounts: []HiveAccount{{Name: "claude", Connected: true}, {Name: "chatgpt"}}}}, HiveComputer{ID: "mac", Label: "Mac", Here: true}

// One key never turns on what costs money: every way there ends at a page that says what will happen, and its first answer is no.
func TestTurnOnTheHive(t *testing.T) {
	h := &Hive{LookMinutes: 15, Computers: []HiveComputer{mac, vm}}
	o, set, _ := settingsOf(t, h, "K")
	screen := o.step("enter")
	hasAll(t, screen, "On which computer", "Mac  (this computer)")
	hasAll(t, o.step("j", "enter"), "Which model does the work?")
	screen = o.step("j", "enter") // the model that is offered to check: then it cannot check itself
	if hasAll(t, screen, "Which model checks the work?"); strings.Contains(screen, "gpt-6.3-astra") {
		t.Error(screen)
	}
	hasAll(t, o.step("enter"), "Turn on the hive of Omni?", "On omni-vm, with openai-codex/gpt-6.3-astra", "no limit in", "ChatGPT is not connected on omni-vm")
	if o.step("enter"); len(*set) != 0 {
		t.Fatal("no is not no")
	}
	o.step("enter", "j", "enter", "j", "enter", "enter", "j", "enter")
	if want := (HiveSet{"vm", "openai-codex/gpt-6.3-astra", "anthropic/claude-opus-5-6", 15, true}); len(*set) != 1 || (*set)[0] != want {
		t.Fatalf("%+v", *set)
	}
}

// The setup of the page Hive leads to the right line, and to the questions when nothing is on yet.
func TestSetupOpensTheRightPlace(t *testing.T) {
	h := &Hive{LookMinutes: 15, Model: "anthropic/a", Reviewer: "openai-codex/b", Computers: []HiveComputer{mac, vm}}
	c := hiveCompany(h, "K")
	settings := NewSettings(c, SettingsDoor{Look: func(context.Context) (Mine, error) { return Mine{}, nil }})
	o := &opened{t: t, App: NewApp([]string{"omni"}, 0, func(int) (*Company, []Tab) { return c, []Tab{{"Hive", NewHive(c)}, {"Settings", settings}} })}
	o.settle()
	screen := ""
	for !strings.Contains(screen, "❯ Turn it on") {
		screen = o.step("down")
	}
	hasAll(t, o.step("enter"), "On which computer does the hive work?")
	hasAll(t, o.step("esc", "esc"), "❯ Turn it on")
}

func TestChangeTheHive(t *testing.T) {
	h := &Hive{On: true, There: true, Computer: "omni-vm", Device: "vm", Model: "anthropic/a", Reviewer: "openai-codex/b", LookMinutes: 30, Computers: []HiveComputer{mac, vm}}
	o, set, told := settingsOf(t, h, "K")
	hasAll(t, o.step("j", "enter", "enter"), "Change the hive of Omni?", "On Mac", "It stops on omni-vm")
	o.step("esc")
	o.step("G", "g", "j", "j", "j", "enter", "enter", "j", "enter") // the reviewer, on the computer where it is
	if len(*set) != 1 || (*set)[0].Device != "vm" || (*set)[0].Model != "anthropic/a" || (*set)[0].LookMinutes != 30 {
		t.Fatalf("%+v", *set)
	}
	// Its computer is away, and another one has the same name: the person says which.
	h.Computers = []HiveComputer{mac, {ID: "vm2", Label: "omni-vm"}}
	o.again()
	hasAll(t, o.step("enter"), "On which computer")
	o.step("esc")
	// How often it looks costs nothing, and needs no finger.
	o.step("j", "enter", "g", "j", "j", "enter")
	if len(*told) != 1 || (*told)[0]["look_minutes"] != 60 {
		t.Fatalf("%v", *told)
	}
}

func (o *opened) again() { _, f := o.open(); f.again = true; o.settle() }

// Without a key nothing is sent: the page says how to make one, also in the browser.
func TestSettingsWithoutAKey(t *testing.T) {
	h := &Hive{On: true, Computer: "omni-vm", Device: "vm", Model: "anthropic/a", Reviewer: "openai-codex/b", LookMinutes: 15, Computers: []HiveComputer{vm}}
	o, set, told := settingsOf(t, h, "another key")
	hasAll(t, o.settle(), "approve setup", "Teams page", "not set up")
	hasAll(t, o.step("j", "j", "enter"), "with your fingerprint", "browser")
	if o.step("enter"); o.outside != 1 || len(*set) != 0 {
		t.Fatal(o.outside, *set)
	}
	o.step("G", "g", "j", "j", "j", "j", "j", "enter") // the hive may not write to me
	if len(*told) != 1 || (*told)[0]["quiet"] != true {
		t.Fatalf("%v", *told)
	}
	// A member changes nothing of the hive, and is not shown it.
	h.LookMinutes, h.Computers = 0, nil
	o.again()
	if s := o.settle(); strings.Contains(s, "Checked by") || !strings.Contains(s, "The hive writes to me") {
		t.Error(s)
	}
}

func quotaOf(t *testing.T, logins *[]agentlogin.Quota, h *Hive) (*opened, *[]agentlogin.Change) {
	done, c := &[]agentlogin.Change{}, hiveCompany(h, "")
	return openPage(t, c, NewQuota(c, QuotaDoor{
		Look: func(context.Context) ([]agentlogin.Quota, error) { return *logins, nil },
		Check: func(_, name string) error {
			return pick(name == "taken", errors.New("Another login has this name."), nil)
		},
		Change: func(_ context.Context, all ...agentlogin.Change) error { *done = append(*done, all...); return nil },
	})), done
}

func TestQuota(t *testing.T) {
	soon := time.Now().Add(90 * time.Minute).UnixMilli()
	logins := []agentlogin.Quota{
		{Provider: "anthropic", Name: "home", Kind: "oauth", Session: &agentlogin.Window{Used: 25, Resets: soon}, Weekly: &agentlogin.Window{Used: 100}},
		{Provider: "anthropic", Active: true, Kind: "oauth", Reason: "expired"},
		{Provider: "google", Name: "one", Kind: "api_key", Reason: "api_quota_unknown"},
		{Provider: "google", Name: "two", Kind: "api_key", Active: true, Reason: "api_quota_unknown"}}
	h := &Hive{On: true, Computer: "omni-vm", Device: "vm", LookMinutes: 15, State: &HiveState{Accounts: []HiveAccount{{Name: "claude", Connected: true, Week: &Use{Used: 71}}, {Name: "chatgpt"}, {Name: "github", Connected: true}}}}
	o, done := quotaOf(t, &logins, h)
	screen := o.settle()
	hasAll(t, screen, "resets in 1 h", " 25%", "100%", "login without a name   in use", "every use is paid", "On omni-vm", " 71%", "ChatGPT   not connected", "$1.20 today", "$9.80 in 7 days", "the hive $3.00")
	if strings.Contains(screen, "GitHub") {
		t.Error("GitHub has no quota")
	}
	// The login in use has no name: another one would be the end of it, so it gets one first.
	hasAll(t, o.step("enter"), "Name the Claude login that is in use now")
	hasAll(t, o.step("paste:taken", "enter"), "Another login has this name.")
	o.step("backspace", "backspace", "backspace", "backspace", "backspace", "o", "l", "d", "enter")
	if want := (agentlogin.Change{Action: "save", Provider: "anthropic", Name: "old"}); len(*done) != 2 || (*done)[0] != want || (*done)[1] != (agentlogin.Change{Action: "use", Provider: "anthropic", Name: "home"}) {
		t.Fatalf("%+v", *done)
	}
	// An API key costs money: the first answer is no.
	*done = nil
	hasAll(t, o.step("G", "up", "enter"), "Use one for Google?", "every use is paid")
	if o.step("enter"); len(*done) != 0 {
		t.Fatal("one key was enough")
	}
	if o.step("enter", "j", "enter"); len(*done) != 1 || (*done)[0].Name != "one" {
		t.Fatalf("%+v", *done)
	}
	// A member sees what they may see, and not the hive's accounts.
	h.LookMinutes, h.State = 0, nil
	o.again()
	if s := o.settle(); strings.Contains(s, "omni-vm") || !strings.Contains(s, "Spent in Omni") {
		t.Error(s)
	}
}

// A long list is searched by typing, also with the letters and numbers that are keys elsewhere.
func TestQuestionFinds(t *testing.T) {
	took := -2
	x := &asker{}
	names := []string{"Customers", "Family", "Quick 1", "Omni team\x1b]0;evil\x07", "School", "Suppliers"}
	x.put(question{title: "Which chat?", names: names, then: func(at int, _ string) Action { took = at; return Redraw }})
	o := openPage(t, &Company{}, &asking{x})
	if s := o.step("q", "u", "i", "c", "k", "space", "1"); strings.Contains(s, "Family") || !strings.Contains(s, "❯ Quick 1") {
		t.Fatal(s)
	}
	hasAll(t, o.step("j"), "Nothing here has")
	if s := o.step("esc"); !strings.Contains(s, "Family") || strings.Contains(s, "\x1b]0") {
		t.Fatalf("%q", s)
	}
	if o.step("down", "down", "down", "enter"); took != 3 {
		t.Fatal(took)
	}
}

type asking struct{ *asker }

func (a *asking) Load() Work            { return nil }
func (a *asking) Footer(width int) line { return nil }
func (a *asking) Key(k string) Action   { act, _ := a.answer(k); return act }
func (a *asking) Draw(p *page) {
	if a.ask != nil {
		a.ask.draw(p)
	}
}

// Other settings never look the same on the screen that asks for the finger.
func TestConfirmSaysWhichComputer(t *testing.T) {
	screens := map[string]HiveSet{}
	for _, steps := range [][]string{{"enter", "enter", "enter", "enter"}, {"enter", "j", "enter", "enter", "enter"}} {
		h := &Hive{LookMinutes: 15, Computers: []HiveComputer{{ID: "a", Label: "omni-vm"}, {ID: "b", Label: "omni-vm"}}}
		o, set, _ := settingsOf(t, h, "K")
		s := o.step(steps...)
		hasAll(t, s, "Turn on the hive of Omni?")
		o.step("j", "enter")
		if old, ok := screens[s]; ok {
			t.Errorf("the same screen signs %+v and %+v:\n%s", old, (*set)[0], s)
		}
		screens[s] = (*set)[0]
	}
}

func TestConfirmSaysWhoseModel(t *testing.T) {
	screens := map[string]HiveSet{}
	for _, m := range []string{"anthropic/claude-opus-5-6", "openrouter/anthropic/claude-opus-5-6"} {
		h := &Hive{On: true, There: true, Computer: "vm", Device: "vm", Model: m, Reviewer: "openai-codex/b", LookMinutes: 15, Computers: []HiveComputer{mac, {ID: "vm", Label: "vm"}}}
		o, set, _ := settingsOf(t, h, "K")
		s := o.step("j", "enter", "enter")
		hasAll(t, s, "Change the hive of Omni?")
		o.step("j", "enter")
		if old, ok := screens[s]; ok {
			t.Errorf("the same screen signs %+v and %+v:\n%s", old, (*set)[0], s)
		}
		screens[s] = (*set)[0]
	}
}
