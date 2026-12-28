package workview

import (
	"slices"
	"strings"
)

type dot struct {
	color color
	live  bool
}

type head struct {
	name  string
	color color
}

type cluster struct {
	name, note string
	dots       []dot
}

type link struct {
	from, to int
	color    color
	on       bool // solid; the others are dashed
}

const (
	linkRows = 5  // between the two
	nodeRoom = 20 // the least cells of one cluster
)

// fit is how many clusters go side by side.
func fit(width, n int) int { return min(n, max(1, width/nodeRoom)) }

type placed struct {
	at, room int
	line     line
}

// centered puts each line around its cell.
func centered(all []placed) (out line) {
	for _, p := range all {
		l := p.line.cut(max(1, p.room-2))
		out = append(out, say(plain, strings.Repeat(" ", max(0, p.at-l.width()/2-out.width()))))
		out = append(out, l...)
	}
	return out
}

// graph draws people (or a version) above, projects (or workers) below and
// lines of braille between them.
func graph(width int, heads []head, clusters []cluster, links []link) (out []line) {
	if len(heads) == 0 || len(clusters) == 0 {
		return nil
	}
	middle := func(i, n int) int { return width * (2*i + 1) / (2 * n) }
	headRoom, room := width/len(heads), width/len(clusters)
	names, bars := []placed{}, []placed{}
	for i, h := range heads {
		at := middle(i, len(heads))
		names = append(names, placed{at, headRoom, line{strong(say(h.color, "%s", h.name))}})
		bars = append(bars, placed{at, headRoom, line{say(h.color, strings.Repeat("━", max(1, min(headRoom-4, 28))))}})
	}
	out = append(out, centered(names), centered(bars))

	type cell struct {
		bits  rune
		color color
	}
	var grid [linkRows][]cell
	for i := range grid {
		grid[i] = make([]cell, width)
	}
	bits := [4][2]rune{{1, 8}, {2, 16}, {4, 32}, {64, 128}}
	links = slices.Clone(links) // what is on comes last: where two cross, its color stays
	slices.SortStableFunc(links, func(a, b link) int { return btoi(a.on) - btoi(b.on) })
	for _, l := range links {
		x0, x1 := middle(l.from, len(heads))*2, middle(l.to, len(clusters))*2
		steps := 2 * max(linkRows*4, x1-x0, x0-x1)
		for s := range steps {
			t := float64(s) / float64(steps)
			y := int(t * linkRows * 4)
			if !l.on && y%3 == 2 {
				continue
			}
			x := x0 + int(float64(x1-x0)*t*t*(3-2*t))
			if x/2 < width {
				c := &grid[y/4][x/2]
				c.bits, c.color = c.bits|bits[y%4][x%2], l.color
			}
		}
	}
	for _, row := range grid {
		l := line{}
		for _, c := range row {
			if c.bits == 0 {
				l = append(l, say(plain, " "))
			} else {
				l = append(l, say(c.color, string(0x2800+c.bits)))
			}
		}
		out = append(out, l)
	}

	perRow, rows := max(3, min(12, room-4)), 1
	for _, c := range clusters {
		rows = max(rows, min(3, (len(c.dots)+perRow-1)/perRow))
	}
	for r := range rows {
		row := []placed{}
		for i, c := range clusters {
			l := line{}
			for _, d := range c.dots[min(len(c.dots), r*perRow):min(len(c.dots), (r+1)*perRow)] {
				if d.live {
					l = append(l, strong(say(d.color, "●")))
				} else {
					l = append(l, say(d.color, "•"))
				}
			}
			if r == 0 && len(c.dots) == 0 {
				l = line{say(muted, "○")}
			}
			row = append(row, placed{middle(i, len(clusters)), room, l})
		}
		out = append(out, centered(row))
	}
	names, notes := []placed{}, []placed{}
	for i, c := range clusters {
		at := middle(i, len(clusters))
		names = append(names, placed{at, room, line{strong(say(plain, "%s", c.name))}})
		note := c.note
		if textWidth(note) > room-2 { // the first part says the most
			note, _, _ = strings.Cut(note, " · ")
		}
		notes = append(notes, placed{at, room, line{say(muted, "%s", note)}})
	}
	return append(out, centered(names), centered(notes))
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
