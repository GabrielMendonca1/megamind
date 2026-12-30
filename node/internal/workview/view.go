// Package workview is what mm work shows: who works on what in a company, one
// task with its workers, one worker's report. It draws what the server
// recorded and changes nothing.
package workview

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type place struct {
	kind                           string // "", "network", "hive", "task", "worker", "approval" or "help"
	task, worker, approval, signal string
}

// spot is a place and the row chosen in it. A refresh may move that row.
type spot struct {
	place
	pick int
	on   place
	node node // chosen in the network
}

// View is what the person looks at. Its owner loads Company and Task() and
// sets All, One, Err and Look; Key changes it and Draw shows it.
type View struct {
	Companies    []string
	Company      int
	All          *Overview
	One          *Task
	AllAt, OneAt time.Time // when they came
	Err          error     // why there is nothing newer: a Trouble
	Look         Look
	Signer       string // the code of the key this computer would approve with
	Said         string // what came of the last yes or no
	Deciding     bool   // it is on its way

	Signal, Draft          string // a correction, pinned to the signal the person chose
	editing                bool
	stopping               bool
	at                     spot
	back                   []spot
	rows                   []place
	offset, height, chosen int    // the first line in the window, how many it has, the one of the chosen row
	follow, pull           bool   // the window goes to the row the person chose, or the row comes along with the window
	filter                 string // of the overview
	typing, moves          bool
	sure, printed          bool // d was pressed once; no keys to press
	beat                   int
	net                    drawn
}

// Trouble says what happened, and the one thing to do.
type Trouble struct{ What, Do string }

func (t Trouble) Error() string { return t.What + " " + t.Do }

// Beat moves what is alive one step on, for the next Draw, and says if there is
// anything: what is not up to date does not move.
func (v *View) Beat() bool { v.beat++; return v.moves && v.Err == nil }

// Task is the task to load, or "" for the overview.
func (v *View) Task() string { return v.at.task }

// Open starts at a task, or at the overview.
func (v *View) Open(task string) { v.at.place = place{kind: pick(task == "", "", "task"), task: task} }

// Ask starts at what waits for the person: at the request itself when it is the
// only one, else at the overview, which has them first.
func (v *View) Ask(all Overview) {
	v.All, v.AllAt = &all, time.Now()
	if len(all.Approvals) == 1 {
		v.open(place{kind: "approval", approval: all.Approvals[0].ID})
	}
}

// Action is what to do after a key. Load is for another place: load it, then draw.
type Action int

const Redraw, Load, Quit, Approve, Decline, Correct, Stop Action = 0, 1, 2, 3, 4, 5, 6

// find takes a key for what the person looks for, and says if it was one.
func (v *View) find(key string) bool {
	switch text := []rune(v.filter); {
	case key == "enter", key == "esc":
		v.typing, v.filter = false, pick(key == "esc", "", v.filter)
		return true
	case key == "backspace":
		v.typing, v.filter = len(text) > 0, string(text[:max(0, len(text)-1)])
	case key == "space", utf8.RuneCountInString(key) == 1 && unicode.IsPrint([]rune(key)[0]):
		v.filter += pick(key == "space", " ", key)
	default:
		return false
	}
	v.at, v.offset = spot{}, 0
	return true
}

// Key takes one key: a letter, or up, down, left, right, enter, esc, space, tab,
// backspace, home, end, pageup, pagedown, wheelup, wheeldown and quit. "light" and
// "dark" say what the terminal is.
func (v *View) Key(key string) Action {
	if text, pasted := strings.CutPrefix(key, "paste:"); pasted {
		text = strings.Join(strings.Fields(clean(text)), " ")
		if v.editing {
			v.Draft += text
		} else if v.typing {
			v.filter += text
			v.at, v.offset = spot{}, 0
		}
		return Redraw
	}
	if v.at.kind == "hive" {
		if act, used := v.hiveKeys(key); used {
			return act
		}
	}
	if v.typing && v.find(key) {
		return Redraw
	}
	sure := v.sure
	v.sure = false
	if ask := v.Asked(); ask != nil && !v.Deciding && (key == "a" || key == "d") {
		v.Said = ""
		if key == "a" && v.signs() {
			return Approve
		} else if key == "d" && sure {
			return Decline
		}
		v.sure = key == "d"
		return Redraw
	}
	if n, ok := map[string]int{"pageup": 2 - v.height, "pagedown": v.height - 2, "space": v.height - 2, "wheelup": -3, "wheeldown": 3, "home": -1 << 30, "g": -1 << 30, "end": 1 << 30, "G": 1 << 30}[key]; ok {
		if v.at.kind == "network" && n*n < 1<<40 { // it turns pages
			n = pick(n > 0, v.height, -v.height)
		}
		if v.offset, v.follow, v.pull = max(0, v.offset+n), false, true; n*n > 1<<40 {
			v.choose(pick(n > 0, len(v.rows)-1, 0))
		}
		return Redraw
	}
	if v.at.kind == "network" && v.walk(key) {
		return Redraw
	}
	switch key {
	case "n":
		if v.at.kind == "" {
			v.open(place{kind: "network"})
		}
	case "light", "dark":
		v.Look.Light = key == "light"
	case "q", "quit":
		return Quit
	case "up", "k", "down", "j":
		v.step(pick(key == "up" || key == "k", -1, 1))
	case "/":
		v.typing = v.at.kind == "" && v.All != nil
	case "?":
		if v.at.kind == "help" {
			return v.Key("esc")
		}
		v.open(place{kind: "help", task: v.at.task})
	case "tab":
		if n := len(v.Companies); n > 1 {
			kind := pick(v.at.kind == "network", "network", "")
			if v.at.kind == "hive" || len(v.back) > 0 && v.back[0].kind == "hive" {
				kind = "hive"
			}
			*v = View{Companies: v.Companies, Company: (v.Company + 1) % n, Look: v.Look, Signer: v.Signer, at: spot{place: place{kind: kind}}}
			return Load
		}
	case "enter", "right", "l":
		if v.at.pick < len(v.rows) {
			v.open(v.rows[v.at.pick])
			return Load
		}
	case "esc", "left", "h", "backspace":
		if n := len(v.back) - 1; v.at.kind == "" && v.filter != "" {
			v.filter = ""
		} else if n >= 0 {
			v.at, v.back, v.offset, v.follow = v.back[n], v.back[:n], 0, true
			return Load
		} else if key == "esc" {
			return Quit
		}
	}
	return Redraw
}

// Asked is the request on the screen, or nil.
func (v *View) Asked() *Approval {
	if v.at.kind == "approval" && v.All != nil {
		for i := range v.All.Approvals {
			if v.All.Approvals[i].ID == v.at.approval {
				return &v.All.Approvals[i]
			}
		}
	}
	return nil
}

// Drop takes out a request that was decided.
func (v *View) Drop(id string) {
	v.All.Approvals = slices.DeleteFunc(v.All.Approvals, func(a Approval) bool { return a.ID == id })
}

func (v *View) signs() bool { return v.Signer != "" && v.Signer == v.All.ApprovalKey }

func (v *View) open(to place) {
	v.Said = ""
	v.One = pick(to.task == v.at.task, v.One, nil)
	v.back = append(v.back, v.at)
	v.at, v.offset, v.follow, v.typing = spot{place: to}, 0, false, false
}

func (v *View) choose(row int) {
	if row >= 0 && row < len(v.rows) {
		v.at.pick, v.at.on = row, v.rows[row]
	}
}

// step goes to the next row, and on through the text when there is none.
func (v *View) step(n int) {
	last, below := len(v.rows)-1, v.chosen >= v.offset+v.height
	v.follow = last >= 0 && (n < 0 && v.at.pick > 0 && v.chosen >= v.offset || n > 0 && (below || v.at.pick < last))
	if !v.follow {
		v.offset += n
	} else if n < 0 || !below { // else show it first
		v.choose(v.at.pick + n)
	}
}

func (v *View) page(width int) (*page, []string) {
	p, trail := &page{width: width, height: v.height, pick: v.at.pick, beat: pick(v.Err == nil, v.beat, 0)}, []string{slices.Concat(v.Companies, []string{"mm work"})[v.Company]}
	if v.All != nil {
		trail[0] = v.All.Company
	}
	switch {
	case v.at.kind == "" && v.All != nil:
		v.overview(p)
	case v.at.kind == "hive" && v.All != nil:
		trail = append(trail, "Hive")
		v.hive(p)
	case v.at.kind == "hive-work" && v.All != nil:
		trail = append(trail, "Hive work")
		p.prose(soft, "No direct link. Choose from the hive’s recent work in this project.")
		p.list(v.hiveWork(v.signal(v.at.signal)))
	case v.at.kind == "network" && v.All != nil:
		trail = append(trail, "Network")
		v.network(p)
	case v.at.kind == "approval" && v.All != nil:
		trail = append(trail, v.approval(p))
	case v.at.kind == "task" && v.One != nil:
		trail = append(trail, v.One.Title)
		v.task(p)
	case v.at.kind == "worker" && v.One != nil:
		trail = append(trail, v.One.Title, v.worker(p))
	case v.at.kind == "help":
		trail = append(trail, "Keys")
		extra := "/                        find tasks and projects\nn                        the network: who works with whom, and back\n"
		if len(v.back) > 0 && v.back[0].kind == "hive" {
			extra = "c                        correct this signal\ns                        stop the hive and its work\na   d                    review a landing first\n"
		}
		p.prose(ink, "↑ ↓  j k                 choose, or read on\nenter → l                open\nesc ← h                  back\nspace  page keys  wheel  a page, or a few lines\n"+
			"g   G                    the start, the end\na   d                    approve, decline (where it asks)\n"+extra+"tab                      the next company\nq                        leave\n\n"+
			"● works now   ○ • before   ◆ waits for you\n✓ done   ✗ failed   – stopped\n\nTo mark text with the mouse, hold alt or shift.")
	case v.Err == nil:
		p.prose(soft, "Asking the server for the work. This takes a moment.")
	}
	return p, trail
}

// trouble stands above everything while there is nothing newer, with the age of what is below.
func (v *View) trouble(width int) []line {
	if v.Err == nil {
		return nil
	}
	p, t := &page{width: width}, Trouble{What: v.Err.Error()}
	errors.As(v.Err, &t)
	p.hang(ink, t.What, strong(bad, "✗ "), pad(2))
	p.hang(ink, t.Do, pad(2), pad(2))
	since, there := pick(v.at.task == "", v.AllAt, v.OneAt), pick(v.at.task == "", v.All != nil, v.One != nil)
	if d := time.Since(since); there {
		age := pick(d < 2*time.Hour, plural(int(d.Minutes()), "minute"), plural(int(d.Hours()), "hour"))
		p.add(strong(ink, "  What you see is "+pick(d < time.Minute, "less than a minute", age)+" old."))
	}
	p.add()
	return p.lines
}

// ApprovalText is one request, whole. In a pipe width is 0: no line is broken.
func ApprovalText(a Approval, width int) string {
	return (&View{Companies: []string{"For you"}, All: &Overview{Company: "For you", Approvals: []Approval{a}}, at: spot{place: place{kind: "approval", approval: a.ID}}, printed: true}).Print(pick(width > 0, width, 1<<20))
}

// Print is the whole place, once, for a pipe.
func (v *View) Print(width int) string {
	p, trail := v.page(width)
	var b strings.Builder
	for _, l := range append([]line{{say(ink, clean(strings.Join(trail, " › ")))}, nil}, p.lines...) {
		l.write(&b, v.Look)
		b.WriteString("\n")
	}
	return regexp.MustCompile(` +\n`).ReplaceAllString(b.String(), "\n")
}

// Draw is a screen of exactly height lines, each as wide as the window.
func (v *View) Draw(width, height int) string {
	inner := max(20, width-2)
	wrong := v.trouble(inner)
	v.height = max(1, height-4-len(wrong))
	p, trail := v.page(inner)
	v.height = max(1, v.height-len(p.foot))
	choose := func(row int) {
		if len(p.rows) > 0 && row != v.at.pick {
			v.at.pick = row
			p, trail = v.page(inner)
		}
	}
	row := slices.Index(p.rows, v.at.on) // wherever it is now
	choose(pick(row >= 0, row, min(v.at.pick, len(p.rows)-1)))
	if v.follow && len(p.rows) > 0 {
		v.offset = pick(v.at.pick == 0 && p.chosen < v.height, 0, max(p.chosen-v.height+2, min(v.offset, p.chosen-1)))
	}
	if from, to := p.show[0], p.show[1]; v.follow && to > 0 {
		v.offset = pick(p.paged, from, pick(to <= v.height, 0, max(to-v.height, min(v.offset, from))))
	}
	if v.offset = max(0, min(v.offset, len(p.lines)-v.height)); p.paged {
		v.offset -= v.offset % v.height
	}
	in := func(at int) bool { return at >= v.offset && at < v.offset+v.height }
	if first := slices.IndexFunc(p.at, in); v.pull && first >= 0 && !in(p.chosen) {
		choose(first)
	}
	v.rows, v.chosen, v.pull, v.moves = p.rows, p.chosen, false, p.moves
	v.choose(v.at.pick)

	where, waits, last := line{}, piece{}, len(trail)-1
	for _, name := range trail[:last] {
		where = append(where, say(soft, cut(clean(name), max(12, inner/5))+" › "))
	}
	if where = append(where, strong(ink, clean(trail[last]))); v.All != nil && len(v.All.Approvals) == 0 {
		waits = say(soft, "nothing waits for you")
	} else if v.All != nil && v.at.kind != "approval" && (v.offset > 0 || v.at.kind != "" || v.filter != "") {
		waits = v.waits() // it stays in sight
	}
	if v.at.kind == "hive" {
		waits = piece{}
	}
	size := textWidth(waits.text)
	screen := append([]line{where.cut(inner-size-2).to(inner-size, waits), nil}, wrong...)
	screen = append(append(screen, append(p.lines, make([]line, v.height)...)[v.offset:v.offset+v.height]...), p.foot...)
	screen = screen[:min(len(screen), max(height-2, 0))]
	pages := ""
	if n := len(p.lines) / v.height; p.paged {
		pages = fmt.Sprintf("page %d of %d", v.offset/v.height+1, n)
	}
	var b strings.Builder
	for i, l := range append(screen, nil, v.footer(inner, len(p.lines)-v.offset-v.height, pages)) {
		b.WriteString(pick(i > 0, "\r\n", ""))
		append(line{pad(1)}, l.cut(inner).to(inner+1)...).write(&b, v.Look)
	}
	return b.String()
}

// footer has the keys that do something here. In a small window ? tells the others.
func (v *View) footer(width, below int, pages string) line {
	if v.at.kind == "hive" {
		return v.hiveFooter(width)
	}
	net := v.at.kind == "network"
	keys, more, rows, find := line{}, say(soft, pick(pages != "", pages, pick(below > 0, fmt.Sprintf("↓ %d more", below), ""))), len(v.rows) > 0, v.typing || v.at.kind == "" && v.filter != ""
	if find {
		keys = line{strong(live, "/ "), say(ink, v.filter+pick(v.typing, "▏", " ")), pad(2)}
	}
	for _, k := range [][2]string{{pick(width >= 70 && !v.typing, pick(net, "↑↓←→", "↑↓"), ""), pick(rows || net, "choose", "scroll")}, {pick(pages != "" && below > 0 && (width >= 90 || len(v.Companies) < 2), "space", ""), "next page"}, {pick(rows || v.typing, "enter", ""), pick(v.typing, "keep", "open")},
		{pick(rows && v.at.kind == "" && !find, "/", ""), "find"}, {pick((v.at.kind == "" || net) && v.All != nil && !v.typing, "n", ""), pick(net, "list", "network")}, {pick(width >= 70 && len(v.Companies) > 1 && !v.typing, "tab", ""), "company"},
		{pick(v.Asked() != nil && v.signs() && !v.Deciding, "a", ""), "approve"}, {pick(v.Asked() != nil && !v.Deciding, "d", ""), "decline"},
		{pick(v.typing, "", "?"), "keys"}, {"esc", pick(find, "clear", pick(net && v.chosenCluster() != nil, "all", pick(len(v.back) > 0, "back", "leave")))}} {
		if k[0] != "" {
			keys = append(keys, say(ink, k[0]), say(soft, " "+k[1]), pad(3))
		}
	}
	return keys.cut(width-textWidth(more.text)).to(width-textWidth(more.text), more)
}

func (v *View) overview(p *page) {
	if len(v.All.Projects)+len(v.All.Tasks)+len(v.All.Approvals) == 0 {
		p.prose(ink, "Nobody worked on anything in the last 7 days.")
		p.prose(soft, "Hand work to your Agent and it shows here.")
		return
	}
	mine, tasks := []entry{}, []entry{}
	for _, a := range v.All.Approvals {
		if v.finds(a.Title, a.Project) {
			mine = append(mine, entry{to: place{kind: "approval", approval: a.ID}, name: clean(a.Title), facts: []piece{say(soft, clean(a.Project)), say(soft, clean(a.Computer))}})
		}
	}
	for _, t := range v.All.Tasks {
		mark := stateMark(t.State)
		e := entry{to: place{kind: "task", task: t.Task}, lead: line{mark, pad(1)}, name: clean(t.Title)}
		for i, f := range []string{t.State, t.Project, t.At, t.By, dollars(t.Spent), plural(t.Workers, "worker")} {
			e.facts = append(e.facts, say(pick(i == 0 && mark.color != good, mark.color, soft), clean(f)))
		}
		if v.finds(t.Title, t.Project, t.By, t.State) {
			tasks = append(tasks, e)
		}
	}
	slices.SortStableFunc(tasks, func(a, b entry) int { return pick(b.lead[0].color == live, 1, 0) - pick(a.lead[0].color == live, 1, 0) }) // what goes on now
	if len(mine) > 0 {
		p.add(pick(v.filter == "", v.waits(), strong(you, "◆ For you"))) // how many in all is above
		p.list(mine)
	}
	if v.people(p); len(tasks) > 0 || v.filter == "" {
		p.heading("Tasks")
		p.list(tasks)
	} else if len(p.lines) == 0 {
		p.prose(ink, "Nothing here has “"+v.filter+"”.")
	}
	if len(v.All.Tasks) == 0 && v.filter == "" {
		p.prose(soft, "None in the last 7 days.")
	}
}

// finds says if what the person looks for is in one of the texts.
func (v *View) finds(texts ...string) bool {
	return strings.Contains(strings.ToLower(strings.Join(texts, "\n")), strings.ToLower(strings.TrimSpace(v.filter)))
}

// waits says how much the person has to decide.
func (v *View) waits() piece {
	return strong(you, "◆ "+plural(len(v.All.Approvals), "thing")+pick(len(v.All.Approvals) == 1, " waits", " wait")+" for you")
}

// people is the graph, below the same in words: who is on what now.
func (v *View) people(p *page) {
	by, works, busy := map[string]Person{}, map[string]int{}, false
	who, all, words := slices.Clone(v.All.People), []person{}, []string{}
	for _, u := range who {
		by[u.ID] = u
	}
	projects := slices.DeleteFunc(slices.Clone(v.All.Projects), func(x Project) bool {
		names := x.Project
		for _, m := range x.Marks {
			names += "\n" + by[m.By].Name
		}
		return !v.finds(names)
	})
	if len(projects) == 0 && v.filter != "" {
		return
	} else if len(p.lines) > 0 {
		p.add()
	}
	for _, x := range projects {
		for _, m := range x.Marks {
			works[m.By], busy = pick(m.Live, 1, works[m.By]), busy || m.Live
		}
	}
	slices.SortStableFunc(who, func(a, b Person) int { return works[b.ID] - works[a.ID] }) // those at work first
	for _, u := range who {
		c := crowd + color(u.Color%people) // the same one every time
		x, on := person{title: piece{text: clean(u.Name), color: c, bold: works[u.ID] > 0, dim: works[u.ID] == 0}}, []string{}
		for _, at := range projects {
			e, working, others := entry{name: clean(at.Project)}, 0, map[string]piece{}
			for _, m := range at.Marks {
				if m.By == u.ID {
					working += pick(m.Live, 1, 0)
					e.dots = append(e.dots, piece{text: pick(m.Live, "●", "•"), color: c, bold: m.Live})
				} else if o, ok := by[m.By]; ok {
					others[o.ID] = say(crowd+color(o.Color%people), "with "+clean(o.Name))
				}
			}
			with := say(soft, pick(len(others) > 0, fmt.Sprintf("with %d others", len(others)), ""))
			for _, o := range others {
				with = pick(len(others) == 1, o, with)
			}
			count := pick(at.Runs+at.Sessions == len(at.Marks), plural(len(e.dots), pick(at.Sessions == 0, "run", pick(at.Runs == 0, "session", "time"))), "") // the server sends no more than 60 marks
			if e.facts = []piece{say(soft, count), with}; working > 0 {
				e.live, e.facts, on = true, []piece{say(live, fmt.Sprintf("%d working", working)), with, say(soft, count)}, append(on, e.name)
			}
			if len(e.dots) > 0 {
				x.holds = append(x.holds, e)
			}
		}
		slices.SortStableFunc(x.holds, func(a, b entry) int { return pick(b.live, 1, 0) - pick(a.live, 1, 0) })
		if n := len(on); n > 3 {
			on = append(on[:2:2], fmt.Sprintf("%d more", n-2))
		}
		if last := len(on) - 1; last >= 0 {
			words = append(words, x.title.text+" on "+strings.Join(on[:last], ", ")+pick(last > 0, " and ", "")+on[last])
		}
		all = append(all, pick(len(x.holds) > 0, []person{x}, nil)...) // not who has nothing here
	}
	if len(words) > 0 {
		p.hang(ink, strings.Join(words, " · "), strong(live, "● "), pad(2))
	} else {
		p.prose(ink, pick(busy, "Somebody is working now.", pick(v.filter == "", "Nobody is working now. ", "Nobody works on what you look for now. ")+pick(len(projects) > 0, "Below is the last 7 days.", "Nobody did in the last 7 days.")))
	}
	p.add()
	p.graph(all)
}

// Overview is GET /person/work.
type Overview struct {
	Hive        *Hive
	Device      string // this computer there
	ApprovalKey string `json:"approval_key"` // the code of the key it approves with
	Company     string
	People      []Person
	Projects    []Project
	Tasks       []Listed
	Approvals   []Approval
	Links       []Link // nil: the server is older and does not say
	Sources     []Source
}

// Listed is a task in the overview.
type Listed struct {
	Hive                                bool
	Task, Title, By, Project, State, At string
	Workers                             int
	Spent                               float64 `json:"spent_usd"`
}

type Person struct {
	ID, Name string
	Color    int
}

type Project struct {
	Project                 string
	Working, Runs, Sessions int
	Marks                   []Mark
}

// Mark is one run or session of a person in a project.
type Mark struct {
	By   string
	Live bool
}

type Approval struct {
	Act, Branch                                                             string
	Web, Live, Outside                                                      bool
	ID, Digest, Title, Why, Project, Computer, Command, Commit, Files, Diff string
	Reviewed                                                                string `json:"reviewed_by"`
	Cut                                                                     bool
}

// Task is GET /person/work?task=.
type Task struct {
	NoBudget                                              bool   `json:"no_budget"`
	GitHubBranch                                          string `json:"github_branch"`
	Task, Title, Goal, Project, By, State, Result, Branch string
	Version                                               int
	Spent                                                 float64 `json:"spent_usd"`
	Budget                                                float64 `json:"budget_usd"`
	FrozenBy                                              string  `json:"project_frozen_by"`
	Workers                                               []Worker
	Corrections                                           []struct{ By, Text string }
}

type Worker struct {
	ID, Title, State, Access, Model, Result string
	Version                                 int
	AcceptedBy                              string `json:"accepted_by"`
	Runs                                    []Run  `json:"run_list"`
}

type Run struct {
	Run, Model string
	Cost       float64 `json:"cost_usd"`
	Live       bool
}
