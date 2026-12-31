package workview

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

func (w Worker) does() string { return pick(w.Access == "change", "changes files", "only reads") }

// now is the state in few words, for a column. The screen of the worker has all of them.
func (w Worker) now() string {
	by, ok := strings.CutPrefix(w.State, "in review by ")
	return pick(ok, "in review by "+model(by), strings.NewReplacer("for a person to approve", "for approval", ": another worker changes this project now", " for another worker").Replace(clean(w.State)))
}

// back is how often there was more work after a review: it was refused, or the task changed.
func (w Worker) back() string {
	n := 0
	for i, r := range w.Runs[min(1, len(w.Runs)):] {
		n += pick(r.Run != "review" && w.Runs[i].Run == "review", 1, 0)
	}
	return pick(n == 0, "", fmt.Sprintf("redone %d×", n))
}

func model(s string) string { return clean(s[strings.LastIndex(s, "/")+1:]) }

func (v *View) task(p *page) {
	t, mark := v.One, stateMark(v.One.State)
	p.add(strong(mark.color, mark.text+" "+clean(t.State)), say(soft, "   "+clean(t.Project)+"   by "+clean(t.By)))
	if t.FrozenBy != "" {
		p.add(strong(bad, "✗ The project is frozen by "+clean(t.FrozenBy)+"."), say(soft, " Nothing in it can be approved."))
	}
	if t.NoBudget {
		p.add(strong(ink, dollars(t.Spent)), say(soft, " spent · no budget limit"))
	} else {
		size := max(10, min(40, p.width-24))
		full := max(0, min(size, int(t.Spent/max(t.Budget, 0.01)*float64(size)+0.5)))
		p.add(strong(ink, dollars(t.Spent)), say(soft, " of "+dollars(t.Budget)+"  "), say(pick(t.Spent < t.Budget, live, bad), strings.Repeat("━", full)), say(rule, strings.Repeat("─", size-full)))
	}
	if t.GitHubBranch != "" {
		p.quote(code, t.GitHubBranch, bar, say(soft, "GitHub: "))
	}
	p.add()

	versions := []person{} // each worker hangs on the one it has, the newest first
	for n := max(1, t.Version); n >= 0; n-- {
		x := person{title: strong(soft, fmt.Sprintf("version %d", n))}
		for _, w := range t.Workers {
			mark, cost, run := stateMark(w.State), 0.0, plural(len(w.Runs), "run")
			e := entry{to: place{kind: "worker", task: t.Task, worker: w.ID}, name: clean(w.Title)}
			for i, r := range w.Runs {
				if cost += r.Cost; r.Live {
					e.live, run = true, fmt.Sprintf("%s, run %d", clean(r.Run), i+1)
				}
			}
			e.facts = []piece{say(mark.color, mark.text+" "+w.now()), say(soft, dollars(cost)), say(soft, cmp.Or(w.back(), run)), say(soft, model(w.Model)), say(soft, w.does())}
			if w.Version == n {
				x.holds = append(x.holds, e)
			}
		}
		if n == t.Version {
			x.title = strong(live, x.title.text+", the newest"+pick(len(x.holds) == 0, ": no worker has it yet", ""))
		}
		x.title.text = pick(n == 0, "not begun", x.title.text)
		if len(x.holds) > 0 || n == t.Version {
			slices.SortStableFunc(x.holds, func(a, b entry) int { return pick(b.live, 1, 0) - pick(a.live, 1, 0) })
			versions = append(versions, x)
		}
	}
	p.graph(versions)

	p.heading("What happened")
	next := say(rule, "│  ")
	p.marked(t.Goal, strong(live, "v1 "), next)
	for i, c := range t.Corrections {
		p.add(next)
		p.marked(c.Text+" ("+c.By+")", strong(live, fmt.Sprintf("v%-2d", i+2)), next)
	}
	if t.Result+t.Branch != "" {
		p.add(next)
		p.marked(strings.TrimSpace(t.Result+pick(t.Branch != "", "\n\nOn the branch `"+t.Branch+"`", "")), strong(mark.color, mark.text+"  "), pad(3))
	}
}

func (v *View) worker(p *page) string {
	at := slices.IndexFunc(v.One.Workers, func(w Worker) bool { return w.ID == v.at.worker })
	if at < 0 {
		p.prose(ink, "This worker is not in the task any more.")
		return "Worker"
	}
	w := v.One.Workers[at]
	mark := stateMark(w.State)
	p.add(strong(mark.color, mark.text+" "+clean(w.State)), say(soft, "   "+w.does()))
	p.add(say(soft, pick(w.Version > 0, fmt.Sprintf("has version %d of %d", w.Version, max(w.Version, v.One.Version)), "not begun")))
	p.add()
	p.flow(w)
	p.heading("Report")
	p.report(cmp.Or(w.Result, "Nothing yet."))
	return w.Title
}

// flow is the way of the work: to a review, back from it, and where it ends. Under each step are the sum of its runs
// and its models. No line needs the one above it: a terminal may give these signs two cells.
func (p *page) flow(w Worker) {
	back, models, steps, now := w.back(), [2][]string{1: {model(w.AcceptedBy)}}, [2][3]piece{}, false // who accepted it is one of the review
	at := max(14, textWidth(back)+7)
	for i, name := range []string{"work", "review"} {
		runs, cost, lit := 0, 0.0, false
		for _, r := range w.Runs {
			if (r.Run == "review") == (i == 1) {
				runs, cost, lit, models[i] = runs+1, cost+r.Cost, lit || r.Live, append(models[i], model(r.Model))
			}
		}
		slices.Sort(models[i])
		names := strings.Join(slices.DeleteFunc(slices.Compact(models[i]), func(s string) bool { return s == "" }), ", ")
		sum := pick(runs > 1, plural(runs, "run")+", ", "") + pick(runs > 0, dollars(cost), "")
		now, steps[i] = now || lit, [3]piece{{text: pick(lit, "● ", "○ ") + name, color: pick(lit, live, ink), bold: lit}, say(soft, sum), say(soft, cut(names, max(9, p.width/2-6)))}
	}
	work, review := steps[0], steps[1]
	if review[1].text+review[2].text == "" { // nobody reviewed it
		p.lines = append(p.lines, pick(len(w.Runs) > 0, []line{{work[0], pad(3), work[1], pad(3), work[2]}}, nil)...)
		return
	}
	at = max(at, textWidth(work[1].text)+5, textWidth(work[2].text)+5)
	if c, free := pick(work[0].bold, live, soft), at-textWidth(back)-3; back != "" {
		p.add(pad(2), say(c, "╭"+strings.Repeat("─", free/2)+" "+back+" "+strings.Repeat("─", free-free/2)+"╮"))
		p.add(line{pad(2), say(c, "▼")}.to(at+2, say(c, "│"))...)
	}
	way, mark := line{work[0], say(soft, " "+strings.Repeat("─", at-8)+"► "), review[0]}, stateMark(w.State)
	end := line{say(soft, " ───► "), say(mark.color, mark.text+" "+pick(w.State == "done" && w.AcceptedBy != "", "accepted", w.now()))}
	p.add(append(way, pick(!now && way.width()+end.width() <= p.width, end, nil)...)...) // else the state above says it
	for i := 1; i < 3; i++ {
		p.add(line{pad(2), work[i]}.to(at+2, review[i])...)
	}
}

// apart is what stands out in a text: `code`, commands, calls, paths and names of files.
var apart = regexp.MustCompile("`[^`]+`" +
	`|\b(?:python3?|node|go|git|npm|npx|pnpm|yarn|cargo|docker|pip3?|pytest|curl|bash|make)(?: (?:test|build|vet|run|install|log|diff|show|status|push|pull|fetch|merge|rebase|commit|checkout|add|exec)\b)?(?: -{1,2}[\w=.-]+(?: [\w./:=-]*\w)?)+` +
	`|\b(?:go|git|npm|pnpm|yarn|cargo|docker) (?:test|build|vet|log|diff|status|push|pull|fetch|rebase|commit|checkout|install)\b` +
	`|\b[\w.]+\(\)|\b\w+(?:\.\w+)+\([^()\s]*\)|\b[a-z]\w*\.[A-Z]\w+` +
	`|(?:[~.]|[\w.@+-]+)?(?:/[\w.@+-]*\w){2,}/?|(?:[\w.@+-]+/)+[\w@+-]+(?:\.[\w-]*\w)+|\b[\w-]+\.(?:go|py|js|mjs|ts|tsx|css|html|md|json|yml|yaml|toml|sh|sql|txt)\b`)

var (
	item  = regexp.MustCompile(`^\s*([-*•]|\d{1,2}[.)]|[A-Za-z]\)|\(\w\))\s+`)
	call  = regexp.MustCompile(`^(?:[\w.]+\(.*\)|(?:from|import) [\w.]+( import .*)?)$`) // a line that is only code
	label = regexp.MustCompile(`^[A-Z][\w' -]{2,26}:( |$)`)
)

// report shows what a worker wrote: titles, lists, tables and commands apart from the prose.
func (p *page) report(s string) {
	fenced, lines, bar := false, strings.Split(clean(s), "\n"), say(rule, "│ ")
	for _, l := range lines {
		l = strings.TrimRight(l, " ")
		text, mark := strings.TrimLeft(l, " "), item.FindStringSubmatch(l)
		switch {
		case strings.HasPrefix(text, "```"):
			fenced = !fenced
		case fenced, strings.HasPrefix(text, "$ "), call.MatchString(text), mark == nil && len(l)-len(text) > 1, strings.Count(l, "|") > 1:
			p.hang(code, l, bar, bar)
		case mark != nil:
			sign := say(soft, pick(strings.Contains("-*•", mark[1]), "•", mark[1])+" ")
			p.marked(l[len(mark[0]):], sign, pad(textWidth(sign.text)))
		case strings.HasPrefix(l, "#"), strings.HasSuffix(l, ":") && len(l) < 60:
			p.add(strong(ink, cut(strings.TrimLeft(l, "# "), p.width)))
		default:
			p.marked(l, piece{}, piece{})
		}
	}
}

// marked wraps a text behind a first piece; its label, paths and commands stand out.
func (p *page) marked(s string, first, next piece) {
	for s := range strings.SplitSeq(clean(s), "\n") {
		title := label.FindString(s)
		for i, row := range wrap(s, min(p.width, 100)-textWidth(first.text)) {
			at := pick(i == 0, min(len(title), len(row)), 0)
			l := line{first, strong(ink, row[:at])}
			for _, m := range apart.FindAllStringIndex(row, -1) {
				if m[0] >= at {
					l = append(l, say(ink, row[at:m[0]]), say(code, strings.Trim(row[m[0]:m[1]], "`")))
					at = m[1]
				}
			}
			p.add(append(l, say(ink, row[at:]))...)
			first = next
		}
	}
}

func (v *View) approval(p *page) string {
	a := v.Asked()
	p.said = true
	if a == nil {
		p.prose(ink, cmp.Or(v.Said, "Nothing to decide here any more: it was decided or closed."))
		return "Waits for you"
	}
	if a.Act == "" {
		p.add(strong(ink, "This would run"))
		p.quote(code, a.Command, say(you, "  ┃ "), piece{})
	} else {
		p.add(strong(ink, cmp.Or(map[string]string{"land": "Push the reviewed commit", "revert": "Undo a push", "rule": "Set the project's check"}[a.Act], "Hive request")))
		p.quote(code, a.Branch, bar, say(soft, "branch    "))
		if a.Outside {
			p.prose(you, "Outside work. A person must approve the push.")
		}
		if a.Live {
			p.prose(bad, "A push can go live.")
		} else if a.Act == "rule" {
			p.prose(you, "Reviewed work that isn't outside can land without asking.")
		}
		if a.Web {
			p.prose(bad, "The check can use the network.")
		}
		if a.Command == "" {
			p.prose(bad, "No check. Nothing will test this change before the push.")
		} else {
			p.quote(code, a.Command, say(you, "  ┃ "), say(soft, "check     "))
		}
	}
	p.add()
	p.quote(ink, a.Title, bar, say(soft, "what      "))
	p.quote(ink, cmp.Or(a.Computer, "a computer without a name")+", in "+cmp.Or(a.Project, "no project"), bar, say(soft, "on        "))
	if a.Act != "rule" {
		p.quote(ink, cmp.Or(a.Commit, "none"), bar, say(soft, "commit    "))
		p.quote(ink, "by "+cmp.Or(a.Reviewed, "nobody"), pick(a.Reviewed == "", say(bad, "  ✗ "), say(good, "  ✓ ")), say(soft, "reviewed  "))
	}
	p.quote(ink, cmp.Or(strings.ReplaceAll(a.Why, "\r\n", "\n"), "not said"), bar, say(soft, "why       "))
	p.add()
	if !v.printed {
		v.decide(p)
	}
	if a.Act == "rule" {
		return unmask(a.Title)
	}
	p.heading("Files")
	p.quote(ink, cmp.Or(a.Files, "not said"), bar, piece{})
	p.heading("Changes")
	p.diff(cmp.Or(strings.ReplaceAll(a.Diff, "\r\n", "\n"), "None came with it."))
	p.prose(bad, pick(a.Cut, "\n✗ This is not all of it: the changes were too long to send.", ""))
	return unmask(a.Title)
}

// decide is the line of the answer: a yes needs a finger on this computer, a no the same key twice.
func (v *View) decide(p *page) {
	how := "Nothing runs before that. To approve here, set up your fingerprint once under Settings; or use the browser."
	switch {
	case v.Busy:
		how = "Asking…"
	case v.sure:
		how = "Press d again to decline it for good."
	case v.signs():
		how = "Press a and confirm with your fingerprint or password. Nothing runs before that."
	}
	p.hang(soft, how, strong(you, "  ◆ You decide  "), pad(4))
	if v.Said != "" && !v.Busy {
		p.hang(ink, v.Said, strong(bad, "  ✗ "), pad(4))
	}
}

var bar = say(rule, "  │ ")

// quote shows the words of others whole and behind a bar, or a ↳ where a line of
// theirs goes on. At the left of it only the program writes, so no text can pass
// for a part of the screen.
func (p *page) quote(c color, s string, mark, label piece) {
	next := pad(textWidth(label.text))
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		first := mark
		for _, row := range wrap(unmask(l), p.width-4-textWidth(label.text)) {
			p.add(first, label, say(c, row))
			first, label = say(rule, "  ↳ "), next
		}
		mark = pick(next.text != "", bar, mark)
	}
}

// unmask shows what clean would take out, and what looks like something else:
// who approves has to see it. Two marks on one letter are writing, more are not.
func unmask(s string) string {
	marks, out := 0, ""
	for _, r := range s {
		marks = pick(unicode.Is(unicode.M, r), marks+1, 0)
		hides := marks > 2 || !unicode.IsPrint(r) || r == 0x2800 || unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
		out += pick(r == '\t', "    ", pick(hides, fmt.Sprintf("[%U]", r), string(r)))
	}
	return out
}

var hunk = regexp.MustCompile(`^@@ -\d+(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(.*)`)

// spelled is a name as people write it: git writes é as "\303\251".
func spelled(name string) string {
	s, err := strconv.Unquote(name)
	return unmask(pick(err == nil && strings.HasPrefix(name, `"`), strings.ToValidUTF8(s, "?"), name))
}

// diff counts the lines of each part, as git gives them, so that a line of a file
// that looks like the name of the next one stays a line.
func (p *page) diff(s string) {
	title, was, old, added, start := "", "", 0, 0, len(p.lines)
	name := func(s string) {
		if s = strings.TrimSpace(s); s != title {
			if len(p.lines) > start {
				p.add()
			}
			title = s
			p.quote(code, s, say(rule, "  ╭ "), piece{})
		}
	}
	path := func(s, side string) string { return strings.TrimPrefix(spelled(strings.Split(s, "\t")[0]), side) }
	for l := range strings.SplitSeq(strings.Trim(s, "\n"), "\n") {
		sign, m, top := l[:min(1, len(l))], hunk.FindStringSubmatch(l), old == 0 && added == 0 // git says what file it is, or what the next part is
		is := func(start string) bool { return top && strings.HasPrefix(l, start) }
		switch {
		case strings.HasPrefix(l, "diff --git "): // no line of a file starts like this: theirs have a sign
			title, old, added = "", 0, 0
			if half := 11 + (len(l)-11)/2; path(l[11:half], "a/") == path(l[min(half+1, len(l)):], "b/") {
				name(path(l[11:half], "a/"))
			} else { // it has another name now
				name(path(l[strings.LastIndex(l, " ")+1:], "b/"))
			}
		case m != nil:
			old, _ = strconv.Atoi(cmp.Or(m[1], "1"))
			added, _ = strconv.Atoi(cmp.Or(m[3], "1"))
			if m[2] > "1" { // else it is the start of the file
				p.quote(soft, "from line "+m[2]+strings.Replace(m[4], " ", ", in ", 1), bar, piece{})
			}
		case is("--- "):
			was = l[4:]
		case is("+++ /dev/null"):
			name(path(was, "a/"))
		case is("+++ "):
			name(path(l[4:], "b/"))
		case is("index "), is("similarity "), is("old mode "):
		case sign == "\\":
			p.quote(soft, "no new line at the end of the file", bar, pad(2))
		case sign == "+", sign == "-", sign == " ", l == "" && !top:
			c := map[string]color{"+": good, "-": bad}[sign]
			old, added = old-pick(sign == "+", 0, 1), added-pick(sign == "-", 0, 1)
			p.quote(cmp.Or(c, soft), l[len(sign):], bar, say(cmp.Or(c, soft), cmp.Or(sign, " ")+" "))
		default:
			old, added = 0, 0
			p.quote(ink, l, bar, piece{})
		}
	}
}
