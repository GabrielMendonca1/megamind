package workview

import (
	"cmp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Hive struct {
	On, There, Quiet bool
	Computer         string
	Runs             int
	Signals          []Signal
}

type Signal struct {
	Key, Kind, Project, Title, State, Task, Approval, Text, At string
	Outside                                                    bool
}

func (v *View) OpenHive() { v.at.place = place{kind: "hive"} }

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
	} else if v.Said != "" {
		p.foot = append(p.foot, line{say(ink, clean(v.Said))})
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

func (v *View) hiveKeys(key string) (Action, bool) {
	if key == "quit" {
		return Quit, true
	}
	if v.stopping {
		v.stopping = false
		if key == "y" {
			return Stop, true
		}
		return Redraw, true
	}
	if v.editing {
		switch {
		case key == "esc":
			v.editing, v.Draft = false, ""
		case key == "enter" && strings.TrimSpace(v.Draft) != "" && len(strings.TrimSpace(v.Draft)) <= 2000 && v.signal(v.Signal) != nil:
			v.editing = false
			return Correct, true
		case key == "backspace":
			_, n := utf8.DecodeLastRuneInString(v.Draft)
			v.Draft = v.Draft[:len(v.Draft)-n]
		case key == "space":
			v.Draft += " "
		case utf8.RuneCountInString(key) == 1 && unicode.IsPrint([]rune(key)[0]):
			v.Draft += key
		}
		return Redraw, true
	}
	s := v.signal(v.at.on.signal)
	switch key {
	case "s":
		if v.All != nil && v.All.Hive != nil && v.All.Hive.On {
			v.Said, v.stopping = "", true
		}
	case "c":
		if s != nil {
			v.follow = true
			v.Said, v.editing, v.Signal, v.Draft = "", true, s.Key, ""
		}
	case "a", "d": // Only open the exact approval. The existing screen takes the decision.
		if s != nil {
			if id := v.landing(*s); id != "" {
				v.open(place{kind: "approval", approval: id})
				return Load, true
			}
		}
	case "enter", "l", "right":
		if s != nil && len(v.hiveWork(s)) != 0 {
			v.open(place{kind: "hive-work", signal: s.Key})
			return Load, true
		}
		if s != nil && s.Task != "" {
			v.open(place{kind: "task", task: s.Task})
			return Load, true
		}
		if s != nil {
			v.Said = "No work to open yet."
		}
	default:
		return Redraw, false
	}
	return Redraw, true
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
	keys := line{}
	add := func(key, label string) { keys = append(keys, say(ink, key), say(soft, " "+label+"  ")) }
	if width >= 74 {
		add("↑↓", "choose")
	}
	if s := v.signal(v.at.on.signal); s != nil {
		if s.Task != "" || len(v.hiveWork(s)) != 0 {
			add("enter", "open")
		}
		add("c", "correct")
		if v.landing(*s) != "" {
			add("a/d", "review")
		}
	}
	if v.All != nil && v.All.Hive != nil && v.All.Hive.On {
		add("s", "stop")
	}
	if keys.width()+21 <= width && len(v.Companies) > 1 {
		add("tab", "company")
	}
	add("?", "keys")
	if keys.width()+9 <= width {
		add("esc", "leave")
	}
	return keys
}
