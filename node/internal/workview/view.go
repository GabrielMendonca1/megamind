// Package workview is what mm shows on the whole screen: its pages, and how they are drawn. page_api.go says what a page is.
package workview

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// place is something to open, and what a row stands for. id is for the pages that need nothing else.
type place struct {
	kind                           string // of the work: "", "network", "hive", "task", "worker" or "approval"
	id                             string
	task, worker, approval, signal string
}

type spot struct {
	place
	node  node // chosen in the network
	guest bool // another page opened it: esc goes back there
}

// Company is what the pages of one company know together, and how they ask its server.
type Company struct {
	Slug   string
	All    *Overview
	AllAt  time.Time // when it came
	V2     bool      // the server knows the words of docs/design/mm-app.md (hive_v2)
	Signer string    // the code of the key this computer would approve with, "" for none

	Key    func() string                                          // reads Signer again: a person may set it up while mm is open
	Get    func(ctx context.Context, task string, into any) error // the overview, or a task
	Decide func(ctx context.Context, all Overview, a Approval, yes bool) (said string, err error)
	Tell   func(ctx context.Context, body map[string]any) error // POST /person/hive
}

// Load is the Work of every page that shows the overview.
func (c *Company) Load() Work {
	return func(ctx context.Context) (func(), error) {
		all := new(Overview) // a new one: what an answer leaves out is not what was there before
		if err := c.Get(ctx, "", all); err != nil {
			return nil, err
		}
		signer := c.Key()
		return func() { c.All, c.AllAt, c.Signer = all, time.Now(), signer }, nil
	}
}

// View is the work of a company and its hive: the pages Work and Hive are two of them.
type View struct {
	Frame
	*Company
	One   *Task
	OneAt time.Time

	Signal, Draft string // a correction, pinned to the signal the person chose
	editing       bool
	stopping      bool
	at            spot
	back          []struct {
		spot
		window
	}
	filter        string // of the overview
	typing        bool
	sure, printed bool // d was pressed once; no keys to press
	net           drawn
}

// Trouble says what happened, and the one thing to do.
type Trouble struct{ What, Do string }

func (t Trouble) Error() string { return t.What + " " + t.Do }

// NewWork is the page Work.
func NewWork(c *Company) *View {
	return &View{Company: c, Frame: Frame{Help: "/\tfind tasks and projects\nn\tthe network: who works with whom, and back\na d\tapprove, decline (where it asks)\n"}}
}

// Load asks for the overview, or for the task on the screen.
func (v *View) Load() Work {
	task := v.at.task
	if task == "" {
		return v.Company.Load()
	}
	return func(ctx context.Context) (func(), error) {
		one := new(Task)
		if err := v.Get(ctx, task, one); err != nil {
			return nil, err
		}
		return func() {
			if v.at.task == task {
				v.One, v.OneAt = one, time.Now()
			}
		}, nil
	}
}

func (v *View) frame() *Frame {
	v.At = pick(v.at.task == "", v.AllAt, v.OneAt)
	return &v.Frame
}

func (v *View) Typing() bool { return v.typing || v.editing || v.stopping }

// Key does what a key is for: see verbs.
func (v *View) Key(key string) Action {
	switch act := v.key(key); act {
	case approve, decline: // exactly what is on the screen now
		all, a, yes := *v.All, *v.Asked(), act == approve
		return Aside{"Asking…", func(ctx context.Context) (func(), error) {
			said, err := v.Decide(ctx, all, a, yes)
			return func() {
				if on := v.Asked(); err == nil {
					v.drop(a.ID)
				} else if said = err.Error(); on == nil {
					return // the person went on: the list says what came of it
				} else if on.ID != a.ID {
					return
				}
				v.Said = said
			}, nil
		}}
	case correct, stop:
		body, said := map[string]any{"stop": true}, "Hive stopped."
		if act == correct {
			body, said = map[string]any{"signal": v.Signal, "say": strings.TrimSpace(v.Draft)}, "Sent to the hive."
		}
		return Aside{"Sending…", func(ctx context.Context) (func(), error) {
			err := v.Tell(ctx, body)
			return func() { v.Said = pick(err == nil, said, "") }, err
		}}
	default:
		return act
	}
}

const approve, decline, correct, stop verb = 10, 11, 12, 13

func (v *View) key(key string) Action {
	if v.at.kind == "hive" {
		if act := v.hiveKeys(key); act != nil {
			return act
		}
	}
	if v.typing {
		if key == "enter" || key == "esc" {
			v.typing, v.filter = false, pick(key == "esc", "", v.filter)
			return Redraw
		} else if text, ok := typed(v.filter, key); ok {
			v.typing, v.filter = v.filter != "" || key != "backspace", text
			v.window = window{}
			return Redraw
		}
	}
	sure := v.sure
	v.sure = false
	if ask := v.Asked(); ask != nil && !v.Busy && (key == "a" || key == "d") {
		if key == "a" && v.signs() {
			return approve
		} else if key == "d" && sure {
			return decline
		}
		v.sure = key == "d"
		return Redraw
	}
	if v.at.kind == "network" && v.All != nil && v.walk(key) {
		return Redraw
	}
	switch key {
	case "n":
		if v.at.kind == "" {
			v.open(place{kind: "network"})
			return Redraw
		}
	case "/":
		v.typing = v.at.kind == "" && v.All != nil
		return Redraw
	case "enter", "right", "l":
		if v.pick < len(v.rows) {
			v.open(v.rows[v.pick])
			return Load
		}
	case "esc", "left", "h", "backspace":
		if v.at.kind == "" && v.filter != "" {
			v.filter = ""
			return Redraw
		} else if n := len(v.back) - 1; n >= 0 {
			guest := v.at.guest
			v.at, v.window, v.back = v.back[n].spot, v.back[n].window, v.back[:n]
			v.offset, v.follow, v.again = 0, true, guest
			return pick(guest, Back, Load)
		}
	}
	return nil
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

// drop takes out a request that was decided.
func (v *View) drop(id string) {
	v.All.Approvals = slices.DeleteFunc(v.All.Approvals, func(a Approval) bool { return a.ID == id })
}

// signs says if this computer may give the person's yes.
func (c *Company) signs() bool { return c.Signer != "" && c.Signer == c.All.ApprovalKey }

func (v *View) open(to place) {
	v.One = pick(to.task == v.at.task, v.One, nil)
	v.back = append(v.back, struct {
		spot
		window
	}{v.at, v.window})
	v.at, v.window, v.typing = spot{place: to}, window{follow: true}, false
}

// visit opens a place for another page.
func (v *View) visit(to place) {
	if to.kind == "signal" { // a row of the page Hive
		if len(v.back) > 0 {
			v.at = v.back[0].spot
		}
		v.back, v.window = nil, window{on: to, follow: true}
		return
	}
	v.open(to)
	v.at.guest, v.again = true, true
}

func (v *View) Draw(p *page) {
	switch {
	case v.at.kind == "" && v.All != nil:
		p.esc = pick(v.filter != "", "clear", "")
		v.overview(p)
	case v.at.kind == "hive" && v.All != nil:
		v.hive(p)
	case v.at.kind == "hive-work" && v.All != nil:
		p.trail = []string{"Hive work"}
		p.prose(soft, "No direct link. Choose from the hive’s recent work in this project.")
		p.list(v.hiveWork(v.signal(v.at.signal)))
	case v.at.kind == "network" && v.All != nil:
		p.trail = []string{"Network"}
		v.network(p)
		p.esc = pick(v.chosenCluster() != nil, "all", "")
	case v.at.kind == "approval" && v.All != nil:
		p.trail = []string{v.approval(p)}
	case v.at.kind == "task" && v.One != nil:
		p.trail = []string{v.One.Title}
		v.task(p)
	case v.at.kind == "worker" && v.One != nil:
		p.trail = []string{v.One.Title, v.worker(p)}
	case v.Err == nil:
		p.prose(soft, "Asking the server for the work. This takes a moment.")
	}
}

// ApprovalText is one request, whole. In a pipe width is 0: no line is broken.
func ApprovalText(a Approval, width int) string {
	v := &View{Company: &Company{All: &Overview{Company: "For you", Approvals: []Approval{a}}}, at: spot{place: place{kind: "approval", approval: a.ID}}, printed: true}
	return v.Print(pick(width > 0, width, 1<<20))
}

// Print is the whole place, once, for a pipe.
func (v *View) Print(width int) string {
	p := &page{width: width}
	v.Draw(p)
	from := v.Slug // a task alone does not say its company
	if v.All != nil {
		from = v.All.Company
	}
	var b strings.Builder
	for _, l := range append([]line{{say(ink, clean(strings.Join(append([]string{from}, p.trail...), " › ")))}, nil}, p.lines...) {
		l.write(&b, Look{})
		b.WriteString("\n")
	}
	return regexp.MustCompile(` +\n`).ReplaceAllString(b.String(), "\n")
}

func (v *View) Footer(width int) line {
	if v.at.kind == "hive" {
		return v.hiveFooter(width)
	}
	if v.typing || v.at.kind == "" && v.filter != "" {
		find := line{strong(live, "/ "), say(ink, v.filter+pick(v.typing, "▏", " ")), pad(2)}
		return append(find, keys(width-find.width(), [2]string{"enter", pick(v.typing, "keep", "open")}, [2]string{pick(v.typing, "esc", ""), "clear"})...)
	}
	net, rows, asked := v.at.kind == "network", len(v.rows) > 0, v.Asked() != nil && !v.Busy
	return keys(width, [2]string{pick(net && width >= 60, "↑↓←→", ""), "choose"}, [2]string{pick(net && v.paged && v.below > 0, "space", ""), "next page"}, [2]string{pick(rows, "enter", ""), "open"},
		[2]string{pick(asked && v.signs(), "a", ""), "approve"}, [2]string{pick(asked, "d", ""), "decline"},
		[2]string{pick(rows && v.at.kind == "", "/", ""), "find"}, [2]string{pick((v.at.kind == "" || net) && v.All != nil, "n", ""), pick(net, "list", "network")})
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
		p.add(strong(you, "Waits for you")) // how many in all is above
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
func (o *Overview) waits() (n int, says piece) {
	n = len(o.Approvals) + len(o.questions())
	return n, strong(you, "◆ "+plural(n, "thing")+pick(n == 1, " waits", " wait")+" for you")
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
	Spent       *Spent // nil: the server is older
}

// Spent is in dollars, of what the person may see.
type Spent struct {
	Today, Week float64
	Models      []struct {
		Model string
		Week  float64
		Runs  int
	}
	HiveWeek float64 `json:"hive_week"`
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

// AtTask is the page Work, at a task or at its start.
func AtTask(task string) Open {
	return Open{"Work", pick(task == "", place{}, place{kind: "task", task: task})}
}

func AtNetwork() Open { return Open{"Work", place{kind: "network"}} }

// AtWhatWaits is the request itself when it is the only one, else the list, which has them first.
func AtWhatWaits(all Overview) Open {
	if len(all.Approvals) == 1 {
		return Open{"Work", place{kind: "approval", approval: all.Approvals[0].ID}}
	}
	return AtTask("")
}

// Print loads one place and writes it once, for a pipe.
func Print(ctx context.Context, c *Company, at Open, width int) (string, error) {
	v := NewWork(c)
	if at.Tab == "Hive" {
		v = NewHive(c)
	} else if at.To != (place{}) {
		v.at.place = at.To
	}
	apply, err := v.Load()(ctx)
	if err != nil {
		return "", err
	}
	apply()
	return v.Print(width), nil
}
