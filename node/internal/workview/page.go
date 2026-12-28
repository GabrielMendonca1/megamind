package workview

import (
	"fmt"
	"slices"
	"strings"
)

// page is the text of one place before it is cut to the window.
type page struct {
	width, pick, chosen int
	lines               []line
	rows                []place
	moves               bool
}

func (p *page) add(l ...piece) { p.lines = append(p.lines, l) }

func (p *page) heading(s string) {
	p.add()
	p.add(strong(say(ink, "%s", s)))
}

// hang writes text behind a first piece and keeps its next lines under it.
func (p *page) hang(c color, s string, first, next piece) {
	for _, l := range wrap(clean(s), min(p.width, 100)-textWidth(first.text)) {
		p.add(first, say(c, "%s", l))
		first = next
	}
}

func (p *page) prose(c color, s string) { p.hang(c, s, piece{}, piece{}) }

type entry struct {
	to    place // what enter opens, if anything
	lead  line  // threads that end here
	sign  piece // of the state
	name  string
	dots  line
	facts []piece // columns, the last ones go when there is no room
}

// list has a row for each entry, in columns.
func (p *page) list(entries []entry) {
	name, dots, sizes, used := 0, 0, []int{}, 0
	for _, e := range entries {
		name, dots, used = max(name, textWidth(e.name)), max(dots, len(e.dots)), max(used, e.lead.width()+2+btoi(e.sign.text != "")*2)
		for i, f := range e.facts {
			if i == len(sizes) {
				sizes = append(sizes, 0)
			}
			sizes[i] = max(sizes[i], textWidth(f.text))
		}
	}
	all := 0
	for _, n := range sizes {
		all += n + 3
	}
	if airy := 2*dots - 1; used+name+airy+3+all <= p.width { // with room, the dots stand apart
		for i, e := range entries {
			entries[i].dots = nil
			for _, d := range e.dots {
				entries[i].dots = append(entries[i].dots, d, say(ink, " "))
			}
		}
		dots = airy
	}
	if len(sizes) > 0 { // of the facts, the first one always has room
		name = min(name, p.width-used-btoi(dots > 0)*8-min(sizes[0], 12)-3)
	}
	dots = min(dots, max(5, p.width-used-name-20))
	columns, room := 0, p.width-used-name-btoi(dots > 0)*(dots+3)
	if len(sizes) > 0 && room >= 11 { // a long state is cut, the others stay away when they do not fit
		sizes[0] = min(sizes[0], room-3)
	}
	for columns < len(sizes) && room >= sizes[columns]+3 {
		room -= sizes[columns] + 3
		columns++
	}
	name = max(8, name+min(0, room))
	for _, e := range entries {
		l, title := slices.Clone(e.lead), say(ink, "%s", cut(e.name, name))
		if mark := "  "; e.to != (place{}) {
			if p.rows = append(p.rows, e.to); len(p.rows)-1 == p.pick {
				p.chosen, mark, title.bold = len(p.lines), "❯ ", true
			}
			l = append(l, strong(say(ink, "%s", mark)))
		}
		if e.sign.text != "" {
			l = append(l, e.sign, say(ink, " "))
		}
		l = append(l, title)
		at := used + name
		column := func(c line, width int) {
			l = append(append(l, say(ink, "%s", strings.Repeat(" ", max(0, at-l.width())))), c...)
			at += width + 3
		}
		column(nil, 0)
		if dots > 0 {
			column(e.dots[:min(len(e.dots), dots)], dots)
		}
		for i, f := range e.facts[:min(len(e.facts), columns)] {
			column(line{f}.cut(sizes[i]), sizes[i])
		}
		p.lines = append(p.lines, l)
	}
}

func plural(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

func dollars(x float64) string { return fmt.Sprintf("$%.2f", x) }

// stateMark is a sign and a color, so that the state reads without color too.
func stateMark(state string) piece {
	switch state {
	case "done":
		return say(good, "✓")
	case "failed":
		return say(bad, "✗")
	case "cancelled", "paused":
		return say(soft, "–")
	case "waits for a person to approve":
		return say(you, "◆")
	}
	return say(live, "●")
}
