// Package workview is what mm work shows: who works on what in a company, one
// task with its workers, one worker's report. It draws what the server
// recorded and changes nothing.
package workview

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

type place struct {
	kind                   string // "", "task", "worker", "approval" or "help"
	task, worker, approval string
}

// spot is a place and the row chosen in it. A refresh may move that row.
type spot struct {
	place
	pick int
	on   place
}

// View is what the person looks at. Its owner loads Company and Task() and
// sets All, One, Err and Look; Key changes it and Draw shows it.
type View struct {
	Companies []string
	Company   int
	All       *Overview
	One       *Task
	AllAt     time.Time // when All came, and One
	OneAt     time.Time
	Err       error // why there is nothing newer: a Trouble
	Look      Look

	at             spot
	back           []spot
	rows           []place
	offset, height int
	chosen         int    // the line of the chosen row
	follow         bool   // the person chose a row: the window goes where it is
	pull           bool   // the person moved the window: the chosen row comes along
	filter         string // of the overview
	typing         bool
	beat           int
	flows          []flow
	heavy          map[point]piece // the cells of the screen that move now, as they were
}

// Trouble says what happened, and the one thing to do.
type Trouble struct{ What, Do string }

func (t Trouble) Error() string { return t.What + " " + t.Do }

// Beat moves what is alive one step on. It gives what to write over the last
// Draw: only the cells that change. What is not up to date does not move.
func (v *View) Beat() string {
	next := map[point]piece{}
	for k, f := range v.flows {
		for i := range 3 {
			at := (v.beat+7*k)%(len(f.path)+12) - i
			if v.Err != nil || at < 0 || at >= len(f.path) || f.path[at].text == "" {
				continue
			}
			if x, y := f.path[at].x, f.path[at].y-v.offset; y >= 0 && y < v.height {
				next[point{x + 2, y + 3}] = say(f.color, "%s", f.path[at].text)
			}
		}
	}
	v.beat++
	return v.move(next)
}

// Rest puts what moves back as Draw gave it.
func (v *View) Rest() string { return v.move(nil) }

func (v *View) move(next map[point]piece) string {
	var b strings.Builder
	write := func(at point, p piece) {
		fmt.Fprintf(&b, "\x1b[%d;%dH", at.y, at.x)
		line{p}.write(&b, v.Look)
	}
	for at, p := range v.heavy {
		if _, on := next[at]; !on {
			write(at, p)
		}
	}
	for at, p := range next {
		if _, on := v.heavy[at]; !on {
			p.text = map[string]string{"│": "┃", "─": "━"}[p.text]
			write(at, p)
		}
	}
	v.heavy = next
	return b.String()
}

// Task is the task to load, or "" for the overview.
func (v *View) Task() string { return v.at.task }

// Open starts at a task instead of the overview.
func (v *View) Open(task string) {
	if task != "" {
		v.at.place = place{kind: "task", task: task}
	}
}

type Action int

const (
	None Action = iota
	Redraw
	Load // another place: load it, then draw
	Quit
)

// Key takes one key: a letter, or up, down, left, right, enter, esc, space, tab,
// backspace, home, end, pageup, pagedown, wheelup, wheeldown and quit. "light" and
// "dark" say what the terminal is.
func (v *View) Key(key string) Action {
	if text := []rune(v.filter); v.typing {
		edit := true
		switch {
		case key == "enter" || key == "esc":
			if v.typing = false; key == "esc" {
				v.filter = ""
			}
			return Redraw
		case key == "backspace":
			v.typing, text = len(text) > 0, text[:max(0, len(text)-1)]
		case key == "space":
			text = append(text, ' ')
		case len([]rune(key)) == 1 && unicode.IsPrint([]rune(key)[0]):
			text = append(text, []rune(key)...)
		default:
			edit = false
		}
		if edit {
			v.filter, v.at.pick, v.at.on, v.offset = string(text), 0, place{}, 0
			return Redraw
		}
	}
	switch key {
	case "light", "dark":
		v.Look.Light = key == "light"
	case "q", "quit":
		return Quit
	case "up", "k":
		v.step(-1)
	case "down", "j":
		v.step(1)
	case "pageup":
		v.scroll(2 - v.height)
	case "pagedown", "space":
		v.scroll(v.height - 2)
	case "wheelup":
		v.scroll(-3)
	case "wheeldown":
		v.scroll(3)
	case "home", "g":
		v.scroll(-v.offset)
		v.choose(0)
	case "end", "G":
		v.scroll(1 << 30)
		v.choose(len(v.rows) - 1)
	case "/":
		if v.at.kind != "" || v.All == nil {
			return None
		}
		v.typing = true
	case "?":
		if v.at.kind == "help" {
			return v.Key("esc")
		}
		v.back = append(v.back, v.at)
		v.at, v.offset, v.follow = spot{place: place{kind: "help", task: v.at.task}}, 0, false
	case "tab":
		if len(v.Companies) < 2 {
			return None
		}
		*v = View{Companies: v.Companies, Company: (v.Company + 1) % len(v.Companies), Look: v.Look, heavy: v.heavy}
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
		v.at, v.offset, v.follow = spot{place: next}, 0, false
		return Load
	case "esc", "left", "h", "backspace":
		if v.at.kind == "" && v.filter != "" {
			v.filter = ""
			break
		}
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

func (v *View) choose(row int) {
	if row >= 0 && row < len(v.rows) {
		v.at.pick, v.at.on = row, v.rows[row]
	}
}

// step goes to the next row, and on through the text when there is none.
func (v *View) step(n int) {
	switch last := len(v.rows) - 1; {
	case last >= 0 && n > 0 && v.chosen >= v.offset+v.height: // it is below the window: show it first
		v.follow = true
	case last < 0, n > 0 && v.at.pick == last, n < 0 && (v.at.pick == 0 || v.chosen < v.offset):
		v.offset, v.follow = v.offset+n, false
	default:
		v.choose(v.at.pick + n)
		v.follow = true
	}
}

// scroll moves the window, and Draw takes the chosen row along.
func (v *View) scroll(n int) { v.offset, v.follow, v.pull = v.offset+n, false, true }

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
	case v.at.kind == "help":
		trail = append(trail, "Keys")
		p.help()
	case v.Err == nil:
		p.prose(soft, "Asking the server for the work. This takes a moment.")
	}
	for i := range trail {
		trail[i] = clean(strings.ReplaceAll(trail[i], "\n", " "))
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
	p.hang(ink, t.What, strong(say(bad, "✗ ")), say(ink, "  "))
	p.hang(ink, t.Do, say(ink, "  "), say(ink, "  "))
	since, there := v.AllAt, v.All != nil
	if v.at.task != "" {
		since, there = v.OneAt, v.One != nil
	}
	if there {
		age := "less than a minute"
		if d := time.Since(since); d >= 2*time.Hour {
			age = plural(int(d.Hours()), "hour")
		} else if d >= time.Minute {
			age = plural(int(d.Minutes()), "minute")
		}
		p.add(strong(say(ink, "  What you see is %s old.", age)))
	}
	p.add()
	return p.lines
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
	wrong := v.trouble(inner)
	v.height = max(1, height-4-len(wrong))
	choose := func(row int) {
		if len(p.rows) > 0 && row != v.at.pick {
			v.at.pick = row
			p, trail = v.page(inner)
		}
	}
	if row := slices.Index(p.rows, v.at.on); row >= 0 { // wherever it is now
		choose(row)
	} else {
		choose(min(v.at.pick, len(p.rows)-1))
	}
	if v.follow && len(p.rows) > 0 {
		v.offset = max(p.chosen-v.height+2, min(v.offset, p.chosen-1))
		if v.at.pick == 0 && p.chosen < v.height {
			v.offset = 0
		}
	}
	v.offset = max(0, min(v.offset, len(p.lines)-v.height))
	if in := func(at int) bool { return at >= v.offset && at < v.offset+v.height }; v.pull && !in(p.chosen) {
		if first := slices.IndexFunc(p.at, in); first >= 0 && p.chosen < v.offset {
			choose(first)
		} else if first >= 0 {
			for first+1 < len(p.at) && in(p.at[first+1]) {
				first++
			}
			choose(first)
		}
	}
	v.rows, v.flows, v.chosen, v.pull = p.rows, p.flows, p.chosen, false
	v.choose(v.at.pick)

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
	if v.All != nil && len(v.All.Approvals) > 0 && v.at.kind != "approval" && (v.offset > 0 || v.at.kind != "" || v.filter != "") { // it stays in sight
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
	for _, l := range wrong {
		row(l, nil)
		b.WriteString("\r\n")
	}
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
	row(v.footer(inner, len(p.lines)-v.offset-v.height))
	return b.String()
}

// footer has the keys that do something here. In a small window ? tells the others.
func (v *View) footer(width, below int) (keys, more line) {
	if below > 0 {
		more = line{say(soft, "↓ %d more", below)}
	}
	if v.typing {
		return line{strong(say(live, "/ ")), say(ink, "%s", v.filter), say(live, "▏"), say(soft, "   enter keep   esc clear")}, more
	}
	leave := "leave"
	if len(v.back) > 0 {
		leave = "back"
	} else if v.filter != "" {
		keys, leave = line{strong(say(live, "/ ")), say(ink, "%s   ", v.filter)}, "clear"
	}
	all := [][2]string{{"↑↓", "scroll"}, {"?", "keys"}, {"esc", leave}}
	if v.at.kind == "help" {
		all = slices.Delete(all, 1, 2)
	}
	if n := len(v.Companies); n > 1 {
		all = slices.Insert(all, 1, [2]string{"tab", clean(v.Companies[(v.Company+1)%n])})
	}
	if v.at.kind == "" && v.filter == "" && len(v.rows) > 0 {
		all = slices.Insert(all, 1, [2]string{"/", "find"})
	}
	if len(v.rows) > 0 {
		all = slices.Insert(all, 1, [2]string{"enter", "open"})
		all[0][1] = "choose"
	}
	for _, less := range []string{"", "tab", "↑↓", "/"} {
		l := slices.Clone(keys)
		all = slices.DeleteFunc(all, func(k [2]string) bool { return k[0] == less })
		for i, k := range all {
			l = append(l, say(ink, "%s%s", strings.Repeat(" ", 3*min(i, 1)), k[0]), say(soft, " %s", k[1]))
		}
		if l.width()+more.width()+2 <= width || less == "/" {
			return l, more
		}
	}
	return keys, more
}

func (p *page) help() {
	for _, k := range [][2]string{
		{"↑ ↓   j k", "choose, or read on"}, {"enter → l", "open"}, {"esc ← h", "back"}, {"space  page keys  wheel", "a page, or a few lines"},
		{"g   G", "the start, the end"}, {"/", "find tasks and projects"}, {"tab", "the next company"}, {"q", "leave"},
	} {
		p.add(strong(say(ink, "%-25s", k[0])), say(soft, "%s", k[1]))
	}
	p.heading("Signs")
	p.add(strong(say(live, "● ")), say(soft, "works now   "), say(ink, "○ • "), say(soft, "before   "), strong(say(you, "◆ ")), say(soft, "waits for you"))
	p.add(say(good, "✓ "), say(soft, "done   "), say(bad, "✗ "), say(soft, "failed   "), say(ink, "– "), say(soft, "stopped"))
	p.add()
	p.prose(soft, "To mark text with the mouse, hold alt or shift.")
}
