package workview

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

type Hive struct {
	On, There, Quiet bool
	Computer         string
	Runs             int
	Signals          []Signal

	// Only for an owner, from a server with hive_v2.
	State           *HiveState
	Device          string // the id of Computer
	Model, Reviewer string
	LookMinutes     int `json:"look_minutes"`
	Computers       []HiveComputer
}

// Name is that of one of its computers, with a part of the id when another has the same.
func (h *Hive) Name(id string) string {
	name, same := "", 0
	for _, c := range h.Computers {
		name = pick(c.ID == id, clean(c.Label), name)
	}
	for _, c := range h.Computers {
		same += pick(clean(c.Label) == name, 1, 0)
	}
	return name + pick(same > 1, " ("+id[max(0, len(id)-4):]+")", "")
}

// here says if it runs on this computer.
func (h *Hive) here() bool {
	return slices.ContainsFunc(h.Computers, func(c HiveComputer) bool { return c.Here && c.ID == h.Device })
}

// HiveComputer is one of the person's own that can run the hive.
type HiveComputer struct {
	ID, Label string
	Here      bool
	State     *HiveState
}

// HiveState is what a computer said of itself.
type HiveState struct {
	Accounts []HiveAccount
	Projects struct {
		On           bool
		Here, Failed int
	}
	LookedAt string `json:"looked_at"` // RFC 3339, or nothing before the first look
	At       string // when it said so
}

type HiveAccount struct {
	Name          string // github, claude, chatgpt, whatsapp or gmail
	Connected     bool
	Session, Week *Use
	Allowed       int // chats
}

// Use is how much of a limit is used, in percent, and when it begins again.
type Use struct {
	Used   float64
	Resets int64 // Unix milliseconds, or 0
}

// Owner says if the person may change the hive, and the server lets them do it here.
func (h *Hive) Owner() bool { return h != nil && h.LookMinutes > 0 }

type Signal struct {
	Key, Kind, Project, Title, State, Task, Approval, Text, At string
	Outside                                                    bool
}

// NewHive is the page Hive.
func NewHive(c *Company) *View {
	return &View{Company: c, at: spot{place: place{kind: "hive"}}, Frame: Frame{Help: "c\tanswer, or correct what it does\na\tread what it asks, then say yes or no\ns\tstop the hive and its work\n"}}
}

func (v *View) signal(key string) *Signal {
	if v.All != nil && v.All.Hive != nil && key != "" {
		for i := range v.All.Hive.Signals {
			if s := &v.All.Hive.Signals[i]; s.Key == key {
				return s
			}
		}
	}
	return nil
}

// questions are what the hive asks a person, beside its approvals.
func (o *Overview) questions() (all []Signal) {
	if o.Hive != nil {
		for _, s := range o.Hive.Signals {
			if s.State == "waiting" && s.Approval == "" {
				all = append(all, s)
			}
		}
	}
	return all
}

// word is what a person does with c: the hive asked, or it did not.
func (s *Signal) word() string {
	return pick(s != nil && s.State == "waiting", "Answer", "Correct")
}

// now is the state in plain words.
func (v *View) now(s Signal) string {
	if v.landing(s) != "" {
		return "asks you"
	}
	return cmp.Or(map[string]string{"seen": "new", "working": "in work", "waiting": "asks you", "landing": "goes in", "checking": "is tried", "closed": "done", "dropped": "left"}[s.State], s.State)
}

func (s Signal) source() string {
	return cmp.Or(map[string]string{"github_issue": "GitHub issue", "github_check": "GitHub check", "whatsapp": "WhatsApp", "gmail": "Gmail", "board": "Board task", "request": "Request", "person": "Task"}[s.Kind], "Signal") + pick(s.Outside || s.Kind == "whatsapp" || s.Kind == "gmail", " · outside", "")
}

// One landing at a time in a project. Without a link, only show an
// unambiguous request, never a command or a rule for the same project.
func (v *View) landing(s Signal) string {
	if s.Approval != "" || s.State != "landing" || s.Project == "" {
		return s.Approval
	}
	id := ""
	for _, a := range v.All.Approvals {
		if a.Project == s.Project && (a.Act == "land" || a.Act == "revert") {
			if id != "" {
				return ""
			}
			id = a.ID
		}
	}
	return id
}

func (v *View) group(s Signal) int {
	switch s.State {
	case "closed", "dropped":
		return 2
	case "waiting":
		return 0
	}
	return pick(v.landing(s) != "", 0, 1)
}

func (v *View) hive(p *page) {
	h := v.All.Hive
	if h == nil {
		h = &Hive{}
	}
	state := line{strong(pick(h.On, live, soft), pick(h.On, "● On", "○ Off"))}
	if h.Computer != "" {
		state = append(state, say(pick(h.There || !h.On, ink, bad), "   "+cut(clean(h.Computer), max(10, p.width-20))+pick(h.There, " is connected", " is away")))
	}
	p.add(state...)
	facts := []string{}
	if h.State != nil {
		facts = append(facts, "Looked "+passed(h.State.LookedAt))
	}
	if h.On && h.Runs > 0 {
		facts = append(facts, plural(h.Runs, "session")+" now")
	}
	if h.Quiet {
		facts = append(facts, "It does not write to your sessions")
	}
	if len(facts) > 0 {
		p.prose(soft, strings.Join(facts, " · "))
	}
	if !h.On {
		p.prose(soft, "It finds what is broken or open in the company, has it mended and checked, and asks you when it must.")
	}
	if !v.V2 {
		p.prose(soft, "This server does not say yet how it is set up. Ask its owner to update it.")
	}
	if !h.On && !h.Owner() {
		p.prose(ink, "An owner of the company can turn it on.")
	}
	v.setup(p, h)
	if h.On && len(h.Signals) == 0 {
		p.add()
		p.prose(soft, "Nothing found yet.")
	}
	// Align all three groups, leaving room for the age on a small screen.
	source, project, age := 0, 0, 0
	for _, s := range h.Signals {
		source = max(source, textWidth(s.source()))
		project = max(project, textWidth(clean(s.Project)))
		age = max(age, textWidth(clean(s.At)))
	}
	project = min(project, max(8, p.width-source-age-21))
	column := func(s string, width int) string { return cut(s, width) + pad(width-textWidth(s)).text }
	for group, name := range []string{"Waits for you", "Working", "Closed lately"} {
		first := true
		for _, s := range h.Signals {
			if v.group(s) != group {
				continue
			}
			mark := []piece{strong(you, "◆ "), say(live, "● "), say(soft, "○ ")}[group]
			if first {
				p.add()
				p.add(strong(mark.color, name))
				first = false
			}
			at := len(p.lines)
			facts := []piece{say(ink, column(clean(s.Project), project)), say(soft, column(clean(s.At), age)), say(mark.color, column(clean(v.now(s)), 8))}
			p.list([]entry{{to: place{kind: "signal", signal: s.Key}, lead: line{mark}, name: column(s.source(), source), facts: facts}})
			// The left edge belongs to mm. A forged heading stays inside the quote.
			if s.Title != "" && s.Kind != "gmail" && s.Kind != "whatsapp" {
				if title := unmask(s.Title); p.lines[at].width()+4+textWidth(title) <= p.width && !strings.Contains(s.Title, "\n") {
					p.lines[at] = append(p.lines[at], bar, say(ink, title))
				} else {
					p.quote(ink, s.Title, bar, piece{})
				}
			}
			if s.Text != "" {
				p.quote(soft, s.Text, bar, say(soft, "Hive: "))
			}
			if p.chosen == at {
				p.show = [2]int{at, min(len(p.lines), at+max(1, p.height))}
			}
		}
	}
	if v.editing {
		rows := wrap(v.Draft+"▏", p.width-2)
		for _, row := range rows[max(0, len(rows)-min(4, max(1, p.height/3))):] {
			p.foot = append(p.foot, line{strong(live, "> "), say(ink, row)})
		}
	}
}

// passed is how long ago it was, in words.
func passed(at string) string {
	t, err := time.Parse(time.RFC3339, at)
	d := time.Since(t)
	switch {
	case err != nil:
		return "never"
	case d < time.Minute:
		return "just now"
	case d < 2*time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	}
	return plural(int(d.Hours()/24), "day") + " ago"
}

// need is something the hive has to have, and the page where a person gives it.
type need struct {
	done            bool
	name, says, tab string
	there           bool // only on the computer of the hive
}

// steps are those of the setup, for an owner.
func (h *Hive) steps(signs bool) (out []need) {
	if !h.Owner() {
		return nil
	}
	add := func(done bool, name, says, tab string) {
		out = append(out, need{done, name, says, tab, tab == "Accounts" || name == "The projects"})
	}
	state := h.State
	for _, c := range h.Computers {
		if h.Computer == "" && c.Here {
			state = c.State // nobody chose one: what this one would bring
		}
	}
	add(h.Computer != "", "A computer", cmp.Or(clean(h.Computer), "one that stays on, best only for this"), "Settings")
	if state != nil {
		has := map[string]bool{}
		for _, a := range state.Accounts {
			has[a.Name] = a.Connected
		}
		add(has["github"], "GitHub", "to read problems and push what is mended", "Accounts")
		for _, ai := range [][3]string{{"claude", "Claude", "anthropic/"}, {"chatgpt", "ChatGPT", "openai"}} {
			if works, checks := strings.HasPrefix(h.Model, ai[2]), strings.HasPrefix(h.Reviewer, ai[2]); works || checks {
				add(has[ai[0]], ai[1], pick(works, "does the work", "checks the work"), "Accounts")
			}
		}
		p := state.Projects
		add(p.On && p.Here > 0 && p.Failed == 0, "The projects", pick(!p.On, "a copy of each on that computer", pick(p.Failed > 0, fmt.Sprintf("%d are there, %d did not arrive", p.Here, p.Failed), plural(p.Here, "project")+" there")), "Settings")
	}
	if !h.On {
		add(signs, "Your fingerprint", "to say yes on this computer", "Settings")
		add(false, "Turn it on", "you see first what will happen", "Settings")
	}
	return out
}

// give opens the page for a step, or says on which computer to do it.
func (v *View) give(name string) Action {
	h := v.All.Hive
	for _, s := range h.steps(v.signs()) {
		away := h.Computer != "" && !h.here()
		if s.name == name && s.there && away {
			v.Said = "Do this on " + clean(h.Computer) + ": open mm there, page " + s.tab + "."
		} else if s.name == name {
			return s.at()
		}
	}
	return Redraw
}

// setup lists the steps while one is missing.
func (v *View) setup(p *page, h *Hive) {
	steps := h.steps(v.signs())
	if !slices.ContainsFunc(steps, func(s need) bool { return !s.done }) {
		return
	}
	p.heading("Set it up")
	rows := []entry{}
	for _, s := range steps {
		rows = append(rows, entry{to: place{kind: "need", id: s.name}, lead: line{pick(s.done, say(good, "✓ "), say(you, "○ "))}, name: s.name, facts: []piece{say(soft, s.says)}})
	}
	p.list(rows)
}

// Some servers give the hive’s parent task, which /work?task= cannot
// open. If the overview has children but no matching id, let the person
// choose. A title or project alone never identifies a signal’s work.
func (v *View) hiveWork(s *Signal) (rows []entry) {
	if s == nil || s.Project == "" {
		return nil
	}
	for _, t := range v.All.Tasks {
		if t.Task == s.Task {
			return nil
		}
		if t.Hive && t.Project == s.Project {
			rows = append(rows, entry{to: place{kind: "task", task: t.Task}, name: clean(t.Title), facts: []piece{say(ink, clean(t.Project)), say(soft, clean(t.At)), say(soft, clean(t.State))}})
		}
	}
	return rows
}

func (v *View) hiveKeys(key string) Action {
	if v.stopping {
		v.stopping = false
		return pick(key == "y", stop, Redraw)
	}
	if v.editing {
		said := strings.TrimSpace(v.Draft)
		switch {
		case key == "esc":
			v.editing, v.Draft = false, ""
		case key == "enter" && said != "" && len(said) <= 2000 && v.signal(v.Signal) != nil:
			v.editing = false
			return correct
		default:
			v.Draft, _ = typed(v.Draft, key)
		}
		return Redraw
	}
	s := v.signal(v.on.signal)
	switch key {
	case "s":
		v.stopping = v.All != nil && v.All.Hive != nil && v.All.Hive.On && !v.Busy
	case "c":
		if s != nil && !v.Busy {
			v.follow, v.editing, v.Signal, v.Draft = true, true, s.Key, ""
		}
	case "a", "d": // Only open the exact approval. The existing screen takes the decision.
		if s != nil && v.landing(*s) != "" {
			v.open(place{kind: "approval", approval: v.landing(*s)})
			return Load
		}
	case "enter", "l", "right":
		if v.on.kind == "need" {
			return v.give(v.on.id)
		}
		switch {
		case s == nil:
		case len(v.hiveWork(s)) != 0:
			v.open(place{kind: "hive-work", signal: s.Key})
			return Load
		case s.Task != "":
			v.open(place{kind: "task", task: s.Task})
			return Load
		default:
			v.Said = "No work to open yet."
		}
	default:
		return nil
	}
	return Redraw
}

func (v *View) hiveFooter(width int) line {
	if v.stopping {
		return line{strong(you, "Stop the hive?  "), say(ink, "y yes  esc no")}
	}
	if v.editing {
		if len(strings.TrimSpace(v.Draft)) > 2000 {
			return line{say(bad, "Too long: 2,000 bytes at most.  esc cancel")}
		}
		if v.signal(v.Signal) == nil {
			return line{say(bad, "Signal gone.  esc cancel")}
		}
		return line{strong(live, v.signal(v.Signal).word()+" "+cut(clean(v.signal(v.Signal).Project), max(8, width-36))+"  "), say(ink, "enter send   esc cancel")}
	}
	s := v.signal(v.on.signal)
	has := func(key string, is bool) string { return pick(is && !v.Busy, key, "") }
	return keys(width, [2]string{has("enter", v.on.kind == "need" || s != nil && (s.Task != "" || len(v.hiveWork(s)) != 0)), "open"}, [2]string{has("c", s != nil), strings.ToLower(s.word())},
		[2]string{has("a", s != nil && v.landing(*s) != ""), "review"}, [2]string{has("s", v.All != nil && v.All.Hive != nil && v.All.Hive.On), "stop"})
}
