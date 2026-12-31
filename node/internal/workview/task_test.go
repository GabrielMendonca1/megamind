package workview

import (
	"encoding/json"
	"strings"
	"testing"
)

// A report keeps every word, and its titles, lists, tables and commands stand apart.
func TestReport(t *testing.T) {
	p := &page{width: 60}
	p.report("ROOT CAUSE: invoice.py line 6. Run `make all` or python3 -m unittest to see total() fail.\nA) Wrong order: it rounds the sum and not each of the amounts\n- in src/pay/round.go, by openai/gpt-6.2-sol on team/w-3n/3n.\n" +
		"CASES: input | actual | why\n|---|---|---|\n1.005 | 1.00 | the nearest binary value is a little below the half cent\nself.assertEqual(total([]), 0)\n```\ngo test ./...\n```")
	want := `ROOT CAUSE: invoice.py line 6. Run make all or python3 -m
unittest to see total() fail.
A) Wrong order: it rounds the sum and not each of the
   amounts
• in src/pay/round.go, by openai/gpt-6.2-sol on
  team/w-3n/3n.
│ CASES: input | actual | why
│ |---|---|---|
│ 1.005 | 1.00 | the nearest binary value is a little below
│ the half cent
│ self.assertEqual(total([]), 0)
│ go test ./...
`
	got := ""
	for _, l := range strings.SplitAfter(text(p.lines), "\n") {
		got += strings.TrimRight(strings.TrimSuffix(l, "\n"), " ") + "\n"
	}
	if strings.TrimSpace(got) != strings.TrimSpace(want) {
		t.Errorf("got\n%s", got)
	}
	coded := ""
	for _, l := range p.lines {
		for _, x := range l {
			if x.color == code {
				coded += x.text + "|"
			}
		}
	}
	if coded != "invoice.py|make all|python3 -m|total()|src/pay/round.go|openai/gpt-6.2-sol|team/w-3n/3n|CASES: input | actual | why||---|---|---||1.005 | 1.00 | the nearest binary value is a little below|the half cent|self.assertEqual(total([]), 0)|go test ./...|" {
		t.Errorf("set apart: %s", coded)
	}
	p = &page{width: 60}
	if p.report("Go to the board and make it run. The test(s) and/or docs."); len(p.lines[0]) > 3 {
		t.Errorf("prose shown as code: %v", p.lines[0])
	}
}

// A task says who has which version, what each does now, and the cost of the budget.
func TestTask(t *testing.T) {
	v := newView(t)
	v.visit(place{kind: "task", task: "t"})
	if err := json.Unmarshal([]byte(`{"title":"T","state":"running","goal":"Right totals","version":3,"spent_usd":1,"budget_usd":4,"result":"","corrections":[{"n":1,"by":"ana","text":"First"},{"n":2,"by":"ana","text":"Then"}],"workers":[
{"id":"a","title":"Cause","state":"in review by openai/gpt-6","version":2,"run_list":[{"run":"work","cost_usd":0.5},{"run":"review","cost_usd":0.25,"live":true}]},
{"id":"b","title":"Fix","state":"waits: another worker changes this project now","version":0},
{"id":"c","title":"Push","state":"waits for a person to approve","version":1,"run_list":[{"run":"work"}]}]}`), &v.One); err != nil {
		t.Fatal(err)
	}
	s, at := draw(v, 100, 40), -1
	for _, want := range []string{"$1.00 of $4.00", "version 3, the newest: no worker has it yet", "version 2", "Cause", "● in review by gpt-6", "$0.75", "review, run 2", "version 1", "Push", "◆ waits for approval", "1 run",
		"not begun", "Fix", "waits for another worker", "What happened", "v1 Right totals", "v2 First (ana)", "v3 Then (ana)"} {
		next := strings.Index(s, want)
		if next <= at {
			t.Fatalf("%q is missing or not in its place in\n%s", want, s)
		}
		at = next
	}
}

// A worker's way says who worked, who reviewed, how often it was redone, where it is now and what each step cost.
func TestFlow(t *testing.T) {
	run := func(kind, model string, cost float64) Run { return Run{Run: kind, Model: model, Cost: cost} }
	work, review, again := run("work", "a/opus", 0.25), run("review", "o/sol", 0.5), run("work", "a/terra\x1b[2J\u202e", 1)
	now := again
	now.Live = true
	for _, tc := range []struct {
		w    Worker
		want string
	}{
		{Worker{State: "waits for its turn"}, ""},
		{Worker{State: "failed", Runs: []Run{work, work}}, "○ work   2 runs, $0.50   opus"},
		{Worker{State: "done", AcceptedBy: "o/sol", Runs: []Run{work, review, again, review, work, review}},
			"  ╭─── redone 2× ────╮\n  ▼                  │\n○ work ───────────► ○ review ───► ✓ accepted\n  3 runs, $1.50      3 runs, $1.50\n  opus, terra[2J     sol"},
		{Worker{State: "working", Runs: []Run{work, review, now}},
			"  ╭─── redone 1× ────╮\n  ▼                  │\n● work ───────────► ○ review\n  2 runs, $1.25      $0.50\n  opus, terra[2J     sol"},
		{Worker{State: "waits for a person to approve", Runs: []Run{work, review}}, "○ work ──────► ○ review ───► ◆ waits for approval\n  $0.25         $0.50\n  opus          sol"},
		{Worker{State: "waits: another worker changes this project now and for long", Runs: []Run{work, review}}, "○ work ──────► ○ review\n  $0.25         $0.50\n  opus          sol"}, // no room for the end: the state above has it
	} {
		p := &page{width: 58}
		p.flow(tc.w)
		if got := strings.TrimSuffix(text(p.lines), "\n"); got != tc.want {
			t.Errorf("%s: got\n%s\nwant\n%s", tc.w.State, got, tc.want)
		}
		for width := 58; width < 200; width++ {
			p := &page{width: width}
			p.flow(tc.w)
			for _, l := range p.lines {
				if l.width() > width {
					t.Errorf("%d cells in %d: %s", l.width(), width, text([]line{l}))
				}
			}
		}
	}
	v := newView(t)
	v.visit(place{kind: "task", task: "t"})
	v.One = &Task{Version: 1, Workers: []Worker{{Title: "Fix", State: "done", Version: 1, Runs: []Run{work, review, work, review}}, {Title: "Read", State: "done", Version: 1, Runs: []Run{work}}}}
	if s := draw(v, 100, 30); !strings.Contains(s, "$1.50   redone 1×") || !strings.Contains(s, "$0.25   1 run") {
		t.Error(s)
	}
}
