package workview

import (
	"cmp"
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
	Model, Reviewer string
	LookMinutes     int `json:"look_minutes"`
	Computers       []HiveComputer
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
	LookedAt time.Time `json:"looked_at"`
	At       time.Time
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
	return &View{Company: c, at: spot{place: place{kind: "hive"}}, Frame: Frame{Help: "c                        correct this signal\ns                        stop the hive and its work\na   d                    review a landing first\n"}}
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
	computer := ""
	if h.Computer != "" {
		computer = "   " + cut(clean(h.Computer), max(10, p.width-36)) + pick(h.There, " is here", " is away")
	}
	p.add(strong(pick(h.On, live, soft), pick(h.On, "● On", "○ Off")), say(ink, computer), say(soft, "   "+plural(h.Runs, "run")))
	if h.Quiet {
		p.prose(soft, "Quiet: the hive won't write to your sessions.")
	}
	if !h.On {
		p.prose(ink, "An owner can turn it on in the browser under Teams.")
	} else if len(h.Signals) == 0 {
		p.prose(soft, "Nothing yet. Run mm hive connect on the hive computer to connect accounts.")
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
			facts := []piece{say(ink, column(clean(s.Project), project)), say(soft, column(clean(s.At), age)), say(mark.color, column(clean(s.State), 8))}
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
		return line{strong(you, "Stop the hive and its work?  "), say(ink, "y yes   esc cancel")}
	}
	if v.editing {
		if len(strings.TrimSpace(v.Draft)) > 2000 {
			return line{say(bad, "Too long: 2,000 bytes at most.  esc cancel")}
		}
		if v.signal(v.Signal) == nil {
			return line{say(bad, "Signal gone.  esc cancel")}
		}
		return line{strong(live, "Correct "+cut(clean(v.signal(v.Signal).Project), max(8, width-36))+"  "), say(ink, "enter send   esc cancel")}
	}
	s := v.signal(v.on.signal)
	has := func(key string, is bool) string { return pick(is && !v.Busy, key, "") }
	return keys(width, [2]string{has("enter", s != nil && (s.Task != "" || len(v.hiveWork(s)) != 0)), "open"}, [2]string{has("c", s != nil), "correct"},
		[2]string{has("a/d", s != nil && v.landing(*s) != ""), "review"}, [2]string{has("s", v.All != nil && v.All.Hive != nil && v.All.Hive.On), "stop"})
}
