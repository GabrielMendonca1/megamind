// Package workview is what mm work shows: who works on what in a company, one
// task with its workers, one worker's report. It draws what the server
// recorded and changes nothing.
package workview

import (
	"cmp"
	"fmt"
	"strings"
)

// Overview is GET /person/work.
type Overview struct {
	Device      string `json:"device"`       // this computer there
	ApprovalKey string `json:"approval_key"` // the code of the key it approves with
	Company     string `json:"company"`
	People      []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Color int    `json:"color"`
	} `json:"people"`
	Projects []struct {
		Project  string `json:"project"`
		Working  int    `json:"working"`
		Runs     int    `json:"runs"`
		Sessions int    `json:"sessions"`
		Marks    []struct {
			By   string `json:"by"`
			Live bool   `json:"live"`
		} `json:"marks"`
	} `json:"projects"`
	Quiet int `json:"quiet"`
	Tasks []struct {
		Task    string  `json:"task"`
		Title   string  `json:"title"`
		By      string  `json:"by"`
		Project string  `json:"project"`
		State   string  `json:"state"`
		Workers int     `json:"workers"`
		Spent   float64 `json:"spent_usd"`
		At      string  `json:"at"`
	} `json:"tasks"`
	Approvals []Approval `json:"approvals"`
}

type Approval struct {
	Digest   string `json:"digest"`
	ID       string `json:"id"`
	Title    string `json:"title"`
	Why      string `json:"why"`
	Project  string `json:"project"`
	Computer string `json:"computer"`
	Command  string `json:"command"`
	Commit   string `json:"commit"`
	Reviewed string `json:"reviewed_by"`
	Files    string `json:"files"`
	Diff     string `json:"diff"`
	Cut      bool   `json:"cut"`
}

// Task is GET /person/work?task=.
type Task struct {
	Task        string   `json:"task"`
	Title       string   `json:"title"`
	Goal        string   `json:"goal"`
	Project     string   `json:"project"`
	By          string   `json:"by"`
	State       string   `json:"state"`
	Version     int      `json:"version"`
	Spent       float64  `json:"spent_usd"`
	Budget      float64  `json:"budget_usd"`
	Workers     []Worker `json:"workers"`
	Result      string   `json:"result"`
	Branch      string   `json:"branch"`
	FrozenBy    string   `json:"project_frozen_by"`
	Corrections []struct {
		N    int    `json:"n"`
		By   string `json:"by"`
		Text string `json:"text"`
	} `json:"corrections"`
}

type Worker struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	State      string `json:"state"`
	Access     string `json:"access"`
	Model      string `json:"model"`
	Version    int    `json:"version"`
	AcceptedBy string `json:"accepted_by"`
	Result     string `json:"result"`
	Runs       []struct {
		Run   string  `json:"run"`
		Model string  `json:"model"`
		Cost  float64 `json:"cost_usd"`
		Live  bool    `json:"live"`
	} `json:"run_list"`
}

type place struct {
	kind         string // "", "task", "worker" or "approval"
	task, worker string
	approval     string
	pick         int // the row chosen there
}

// View is what the person looks at. Its owner loads Company and Task() and
// sets All, One and Err; Key changes it and Draw shows it.
type View struct {
	Companies []string
	Company   int
	All       *Overview
	One       *Task
	Err       error

	at     place
	back   []place
	rows   []place
	offset int
	free   bool // the person scrolled: the window does not follow the row
	height int
}

// Task is the task to load, or "" for the overview.
func (v *View) Task() string { return v.at.task }

// Open starts at a task instead of the overview.
func (v *View) Open(task string) {
	if task != "" {
		v.at = place{kind: "task", task: task}
	}
}

type Action int

const (
	None Action = iota
	Redraw
	Load // another place: load it, then draw
	Quit
)

// Key takes one key: up, down, left, right, enter, esc, space, pageup,
// pagedown, tab, or a letter.
func (v *View) Key(key string) Action {
	step := func(n int) Action {
		if len(v.rows) == 0 {
			v.offset, v.free = v.offset+n, true
		} else {
			v.at.pick, v.free = max(0, min(len(v.rows)-1, v.at.pick+n)), false
		}
		return Redraw
	}
	switch key {
	case "q":
		return Quit
	case "up", "k":
		return step(-1)
	case "down", "j":
		return step(1)
	case "pageup":
		v.offset, v.free = v.offset-v.height+2, true
	case "pagedown", "space":
		v.offset, v.free = v.offset+v.height-2, true
	case "tab":
		if len(v.Companies) < 2 {
			return None
		}
		*v = View{Companies: v.Companies, Company: (v.Company + 1) % len(v.Companies)}
		return Load
	case "enter", "right", "l":
		if v.at.pick >= len(v.rows) {
			return None
		}
		next := v.rows[v.at.pick]
		v.back = append(v.back, v.at)
		if next.task != v.at.task {
			v.One = nil
		}
		v.at, v.offset, v.free = next, 0, false
		return Load
	case "esc", "left", "h":
		if len(v.back) == 0 {
			if key == "esc" {
				return Quit
			}
			return None
		}
		v.at, v.back = v.back[len(v.back)-1], v.back[:len(v.back)-1]
		v.offset, v.free = 0, false
		return Load
	default:
		return None
	}
	return Redraw
}

var peopleColors = []color{blue, 0xE8772E, green, 0xE84A93, 0xA98BFF, 0xC99A12, 0x5FAE3C, red}

func personColor(i int) color { return peopleColors[i%len(peopleColors)] }

func plural(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

func stateColor(state string) color {
	switch state {
	case "done":
		return green
	case "failed":
		return red
	case "cancelled", "paused":
		return muted
	}
	return orange
}

// page is the text of one place before it is cut to the window.
type page struct {
	width, pick, chosen int
	lines               []line
	rows                []place
}

func (p *page) add(l ...piece) { p.lines = append(p.lines, l) }

func (p *page) heading(s string) {
	p.add()
	p.add(strong(say(plain, "%s", s)))
}

func (p *page) prose(c color, s string) {
	for _, l := range wrap(clean(s), p.width) {
		p.add(say(c, "%s", l))
	}
}

func (p *page) row(to place, c color, left, right string) {
	mark, name := say(plain, "  "), say(plain, "%s", clean(left))
	if len(p.rows) == p.pick {
		p.chosen = len(p.lines)
		mark, name = strong(say(blue, "❯ ")), strong(say(blue, "%s", name.text))
	}
	p.rows = append(p.rows, to)
	right = cut(clean(right), max(8, p.width*6/10))
	name.text = cut(name.text, max(8, p.width-5-textWidth(right)))
	gap := max(1, p.width-4-textWidth(name.text)-textWidth(right))
	p.add(mark, say(c, "● "), name, say(muted, "%s%s", strings.Repeat(" ", gap), right))
}

func (v *View) overview(p *page) {
	all, color := v.All, map[string]color{}
	heads, clusters, links := []head{}, []cluster{}, []link{}
	for _, u := range all.People {
		color[u.ID] = personColor(u.Color)
		heads = append(heads, head{clean(u.Name), color[u.ID]})
	}
	shown, others := fit(p.width, len(all.Projects)), []string{}
	for i, x := range all.Projects {
		if i >= shown {
			others = append(others, x.Project)
			continue
		}
		note := []string{}
		if x.Working > 0 {
			note = append(note, fmt.Sprintf("%d working", x.Working))
		}
		if x.Runs > 0 {
			note = append(note, plural(x.Runs, "run"))
		}
		if x.Sessions > 0 {
			note = append(note, plural(x.Sessions, "session"))
		}
		c, live := cluster{name: clean(x.Project), note: strings.Join(note, " · ")}, map[string]bool{}
		for _, m := range x.Marks {
			c.dots = append(c.dots, dot{color[m.By], m.Live})
			live[m.By] = live[m.By] || m.Live
		}
		for from, u := range all.People {
			if on, ok := live[u.ID]; ok {
				links = append(links, link{from, i, color[u.ID], on})
			}
		}
		clusters = append(clusters, c)
	}
	if len(clusters) == 0 {
		p.prose(muted, "Nobody worked on a project in the last 7 days.")
	}
	p.lines = append(p.lines, graph(p.width, heads, clusters, links)...)
	if len(others) > 0 {
		p.add()
		p.prose(muted, "Also active: "+strings.Join(others, ", "))
	}
	if len(all.Approvals) > 0 {
		p.heading(fmt.Sprintf("Waiting for you (%d)", len(all.Approvals)))
		for _, a := range all.Approvals {
			p.row(place{kind: "approval", approval: a.ID}, orange, a.Title, a.Project)
		}
	}
	p.heading("Tasks")
	if len(all.Tasks) == 0 {
		p.prose(muted, "None in the last 7 days. Hand work to your Agent and it shows here.")
	}
	for _, t := range all.Tasks {
		p.row(place{kind: "task", task: t.Task}, stateColor(t.State), t.Title, fmt.Sprintf("%s · %s · %s · %s · $%.2f · %s", t.Project, t.By, t.State, plural(t.Workers, "worker"), t.Spent, t.At))
	}
}

func (v *View) approval(p *page) string {
	for _, a := range v.All.Approvals {
		if a.ID != v.at.approval {
			continue
		}
		p.prose(plain, a.Why)
		p.heading("Command")
		p.prose(orange, a.Command)
		p.add()
		p.prose(muted, fmt.Sprintf("Would run on %s at %s · %s", a.Computer, cut(a.Commit, 13), cmp.Or(a.Reviewed, "nobody")+" reviewed it"))
		if a.Files != "" {
			p.heading("Files")
			p.prose(plain, a.Files)
		}
		if a.Diff != "" {
			p.heading(map[bool]string{true: "Changes (cut: there is more)", false: "Changes"}[a.Cut])
			for _, l := range strings.Split(a.Diff, "\n") {
				c := muted
				if strings.HasPrefix(l, "+") {
					c = green
				} else if strings.HasPrefix(l, "-") {
					c = red
				}
				p.prose(c, l)
			}
		}
		return "Waiting for you: " + a.Title
	}
	p.prose(muted, "This was decided or closed.")
	return "Waiting for you"
}

func workerDots(w Worker) (dots []dot, cost float64) {
	for _, r := range w.Runs {
		c := blue
		if r.Run == "review" {
			c = green
		}
		dots, cost = append(dots, dot{c, r.Live}), cost+r.Cost
	}
	return dots, cost
}

func (v *View) task(p *page) {
	t := v.One
	p.prose(muted, t.Goal)
	p.add()
	state := line{strong(say(stateColor(t.State), "%s", t.State)), say(muted, " · %s · by %s · $%.2f of $%.2f", t.Project, clean(t.By), t.Spent, t.Budget)}
	if t.FrozenBy != "" {
		state = append(state, say(red, " · frozen by %s", clean(t.FrozenBy)))
	}
	p.add(state...)
	p.add()
	clusters, links := []cluster{}, []link{}
	for i, w := range t.Workers[:fit(p.width, len(t.Workers))] {
		dots, _ := workerDots(w)
		note, c := w.State, muted
		if w.Version > 0 {
			note += fmt.Sprintf(" · has v%d", w.Version)
		}
		if w.Version == t.Version {
			c = orange
		}
		clusters = append(clusters, cluster{clean(w.Title), clean(note), dots})
		links = append(links, link{0, i, c, w.Version == t.Version})
	}
	p.lines = append(p.lines, graph(p.width, []head{{fmt.Sprintf("version %d", t.Version), orange}}, clusters, links)...)
	p.add()
	p.add(say(blue, "• "), say(muted, "work   "), say(green, "• "), say(muted, "review by another model   "), say(orange, "━ "), say(muted, "has this version"))
	p.heading("Workers")
	for _, w := range t.Workers {
		_, cost := workerDots(w)
		p.row(place{kind: "worker", task: t.Task, worker: w.ID}, stateColor(w.State), w.Title, fmt.Sprintf("%s · %s · %s · $%.2f", w.Access, w.Model[strings.LastIndex(w.Model, "/")+1:], w.State, cost))
	}
	if t.Result != "" {
		p.heading("Result")
		p.prose(plain, t.Result)
	}
	if t.Branch != "" {
		p.add()
		p.prose(muted, "Branch "+t.Branch)
	}
	if len(t.Corrections) > 0 {
		p.heading("Corrections")
		for _, c := range t.Corrections {
			p.prose(plain, fmt.Sprintf("v%d %s: %s", c.N+1, c.By, c.Text))
		}
	}
}

func (v *View) worker(p *page) string {
	for _, w := range v.One.Workers {
		if w.ID != v.at.worker {
			continue
		}
		what := w.State + " · only reads"
		if w.Access == "change" {
			what = w.State + " · changes the project"
		}
		if w.AcceptedBy != "" {
			what += " · accepted by " + w.AcceptedBy
		}
		p.prose(muted, what)
		p.heading("Runs")
		dots, _ := workerDots(w)
		for i, r := range w.Runs {
			mark := "• "
			if r.Live {
				mark = "● "
			}
			p.add(say(dots[i].color, mark), say(plain, "%s", r.Run), say(muted, " · %s · $%.2f", clean(r.Model), r.Cost))
		}
		p.heading("Report")
		if w.Result == "" {
			p.prose(muted, "Nothing yet.")
		} else {
			p.prose(plain, w.Result)
		}
		return w.Title
	}
	return "Worker"
}

func (v *View) page(width int) (*page, string) {
	p, title := &page{width: width, pick: v.at.pick}, "Work"
	if v.All != nil {
		title += " · " + v.All.Company
	} else if len(v.Companies) > 0 {
		title += " · " + v.Companies[v.Company]
	}
	switch {
	case v.at.kind == "" && v.All != nil:
		v.overview(p)
	case v.at.kind == "approval" && v.All != nil:
		title = v.approval(p)
	case v.at.kind == "task" && v.One != nil:
		title = v.One.Title
		v.task(p)
	case v.at.kind == "worker" && v.One != nil:
		title = v.worker(p)
	case v.Err == nil:
		p.prose(muted, "Loading…")
	}
	if v.Err != nil {
		p.add()
		p.prose(red, "Not up to date: "+v.Err.Error())
	}
	return p, clean(strings.ReplaceAll(title, "\n", " "))
}

// ApprovalText is one request, whole, for a pipe or a plain terminal.
func ApprovalText(a Approval) string {
	return (&View{All: &Overview{Approvals: []Approval{a}}, at: place{kind: "approval", approval: a.ID}}).Print(100, false)
}

// Print is the whole place, once, for a pipe.
func (v *View) Print(width int, colors bool) string {
	p, title := v.page(width)
	var b strings.Builder
	b.WriteString(title + "\n\n")
	for _, l := range p.lines {
		var one strings.Builder
		l.write(&one, colors)
		b.WriteString(strings.TrimRight(one.String(), " ") + "\n")
	}
	return b.String()
}

// Draw is a screen of exactly height lines, none wider than width.
func (v *View) Draw(width, height int, colors bool) string {
	inner := max(20, width-4)
	p, title := v.page(inner)
	v.rows, v.height = p.rows, max(3, height-3)
	if v.at.pick >= len(p.rows) {
		v.at.pick = max(0, len(p.rows)-1)
	}
	if !v.free && len(p.rows) > 0 {
		v.offset = 0
		if p.chosen > v.height-2 {
			v.offset = p.chosen - v.height + 2
		}
	}
	v.offset = max(0, min(v.offset, len(p.lines)-v.height))

	var b strings.Builder
	edge := func(l, name, r string) {
		if name != "" {
			name = " " + cut(name, inner-4) + " "
		}
		line{say(blue, l+"─"), strong(say(blue, "%s", name)), say(blue, "%s%s", strings.Repeat("─", max(0, inner+1-textWidth(name))), r)}.write(&b, colors)
		b.WriteString("\r\n")
	}
	edge("╭", title, "╮")
	for i := range v.height {
		l := line{}
		if at := v.offset + i; at < len(p.lines) {
			l = p.lines[at].cut(inner)
		}
		l = append(append(line{say(blue, "│ ")}, l...), say(plain, strings.Repeat(" ", max(0, inner-l.width()))), say(blue, " │"))
		l.write(&b, colors)
		b.WriteString("\r\n")
	}
	more := ""
	if n := len(p.lines) - v.offset - v.height; n > 0 {
		more = fmt.Sprintf("%d more", n)
	}
	edge("╰", more, "╯")
	help := "↑↓ scroll"
	if len(p.rows) > 0 {
		help = "↑↓ choose · enter open"
	}
	if len(v.Companies) > 1 {
		help += " · tab company"
	}
	help += " · space page · esc " + map[bool]string{true: "back", false: "close"}[len(v.back) > 0]
	line{say(muted, "  %s", cut(help, inner))}.write(&b, colors)
	return b.String()
}
