// Package workview is what mm work shows: who works on what in a company, one
// task with its workers, one worker's report. It draws what the server
// recorded and changes nothing.
package workview

import (
	"strings"
)

type place struct {
	kind         string // "", "task", "worker" or "approval"
	task, worker string
	approval     string
	pick         int // the row chosen there
}

// View is what the person looks at. Its owner loads Company and Task() and
// sets All, One, Err and Look; Key changes it and Draw shows it.
type View struct {
	Companies []string
	Company   int
	All       *Overview
	One       *Task
	Err       error
	Look      Look
	Beat      int // counts up while something may move, 0 when nothing may

	at     place
	back   []place
	rows   []place
	offset int
	follow bool // the person chose a row: the window goes where it is
	height int
	moves  bool
}

// Moves says if something on the screen is alive.
func (v *View) Moves() bool { return v.moves }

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
// pagedown, tab, or a letter. "light" and "dark" say what the terminal is.
func (v *View) Key(key string) Action {
	step := func(n int) Action {
		if len(v.rows) == 0 {
			v.offset += n
		} else {
			v.at.pick, v.follow = max(0, min(len(v.rows)-1, v.at.pick+n)), true
		}
		return Redraw
	}
	switch key {
	case "light", "dark":
		v.Look.Light = key == "light"
	case "q":
		return Quit
	case "up", "k":
		return step(-1)
	case "down", "j":
		return step(1)
	case "pageup":
		v.offset, v.follow = v.offset-v.height+2, false
	case "pagedown", "space":
		v.offset, v.follow = v.offset+v.height-2, false
	case "tab":
		if len(v.Companies) < 2 {
			return None
		}
		*v = View{Companies: v.Companies, Company: (v.Company + 1) % len(v.Companies), Look: v.Look, Beat: v.Beat}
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
		v.at, v.offset, v.follow = next, 0, false
		return Load
	case "esc", "left", "h":
		if len(v.back) == 0 {
			if key == "esc" {
				return Quit
			}
			return None
		}
		v.at, v.back = v.back[len(v.back)-1], v.back[:len(v.back)-1]
		v.offset, v.follow = 0, true
		return Load
	default:
		return None
	}
	return Redraw
}

func (v *View) page(width int) (*page, []string) {
	p, trail := &page{width: width, pick: v.at.pick}, []string{"mm work"}
	if v.All != nil {
		trail[0] = v.All.Company
	} else if len(v.Companies) > 0 {
		trail[0] = v.Companies[v.Company]
	}
	switch {
	case v.at.kind == "" && v.All != nil:
		v.overview(p)
	case v.at.kind == "approval" && v.All != nil:
		trail = append(trail, v.approval(p))
	case v.at.kind == "task" && v.One != nil:
		trail = append(trail, v.One.Title)
		v.task(p)
	case v.at.kind == "worker" && v.One != nil:
		trail = append(trail, v.One.Title, v.worker(p))
	case v.Err == nil:
		p.prose(soft, "Loading…")
	}
	if v.Err != nil {
		p.add()
		p.prose(bad, "Not up to date: "+v.Err.Error())
	}
	for i := range trail {
		trail[i] = clean(strings.ReplaceAll(trail[i], "\n", " "))
	}
	return p, trail
}

// Print is the whole place, once, for a pipe.
func (v *View) Print(width int) string {
	p, trail := v.page(width)
	var b strings.Builder
	b.WriteString(strings.Join(trail, " › ") + "\n\n")
	for _, l := range p.lines {
		var one strings.Builder
		l.write(&one, v.Look)
		b.WriteString(strings.TrimRight(one.String(), " ") + "\n")
	}
	return b.String()
}

// Draw is a screen of exactly height lines, each as wide as the window.
func (v *View) Draw(width, height int) string {
	inner := max(20, width-2)
	p, trail := v.page(inner)
	v.rows, v.moves, v.height = p.rows, p.moves, max(1, height-4)
	if v.at.pick >= len(p.rows) {
		v.at.pick = max(0, len(p.rows)-1)
	}
	if v.follow && len(p.rows) > 0 {
		v.offset = max(p.chosen-v.height+2, min(v.offset, p.chosen-1))
		if v.at.pick == 0 && p.chosen < v.height {
			v.offset = 0
		}
	}
	v.offset = max(0, min(v.offset, len(p.lines)-v.height))

	var b strings.Builder
	row := func(left, right line) { // both on one line, the right one goes when there is no room
		if left.width()+right.width()+2 > inner {
			right = nil
		}
		left = left.cut(inner)
		all := append(line{say(ink, " ")}, left...)
		all = append(all, say(ink, "%s", strings.Repeat(" ", max(0, inner-left.width()-right.width()))))
		append(append(all, right...), say(ink, " ")).write(&b, v.Look)
	}
	where := line{}
	for _, name := range trail[:len(trail)-1] {
		where = append(where, say(soft, "%s › ", cut(name, max(12, inner/3))))
	}
	where = append(where, strong(say(ink, "%s", trail[len(trail)-1])))
	waits := line{}
	if v.All != nil && len(v.All.Approvals) > 0 && v.at.kind != "approval" && (v.offset > 0 || v.at.kind != "") { // it stays in sight
		waits = line{v.waits()}
	} else if v.All != nil && len(v.All.Approvals) == 0 && v.at.kind == "" {
		waits = line{say(soft, "nothing waits for you")}
	}
	for _, x := range p.parts { // the file of the lines at the top
		if name := []rune(x.name); v.offset > 0 && x.line < v.offset+2 {
			for textWidth(string(name)) > inner/2 {
				name = name[1:]
			}
			waits = line{bar, say(code, "%s", string(name))}
		}
	}
	row(where.cut(inner-waits.width()-2), waits)
	b.WriteString("\r\n")
	row(nil, nil)
	b.WriteString("\r\n")
	for i := range v.height {
		l := line{}
		if at := v.offset + i; at < len(p.lines) {
			l = p.lines[at]
		}
		row(l, nil)
		b.WriteString("\r\n")
	}
	row(nil, nil)
	b.WriteString("\r\n")
	keys, more := line{}, line{}
	key := func(name, does string) { keys = append(keys, say(ink, "%s", name), say(soft, " %s   ", does)) }
	if len(p.rows) > 0 {
		key("↑↓", "choose")
		key("enter", "open")
	} else {
		key("↑↓", "scroll")
	}
	if len(v.Companies) > 1 {
		key("tab", v.Companies[(v.Company+1)%len(v.Companies)])
	}
	key("esc", map[bool]string{true: "back", false: "leave"}[len(v.back) > 0])
	if n := len(p.lines) - v.offset - v.height; n > 0 {
		more = line{say(soft, "↓ %d more", n)}
	}
	keys[len(keys)-1].text = strings.TrimRight(keys[len(keys)-1].text, " ")
	row(keys, more)
	return b.String()
}
