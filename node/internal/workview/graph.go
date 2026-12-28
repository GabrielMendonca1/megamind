package workview

import (
	"cmp"
	"slices"
	"strings"
)

// The graph is made of threads: from each person (or version) above to what it
// holds below. A thread is lit while somebody works at its end, dashed when not.

type dot struct {
	from int // the head it belongs to
	live bool
}

type head struct {
	name  string
	color color
	live  bool
}

func (h head) title() piece { return piece{text: h.name, color: h.color, bold: h.live, dim: !h.live} }

type cluster struct {
	name  string
	notes []piece // the first says the most, the last ones go when there is no room
	dots  []dot
	to    place // what enter opens, if it opens anything
}

type link struct {
	from, to int
	live     bool
}

const (
	up = 1 << iota
	right
	down
	left
)

type point struct{ x, y int }

type cell struct {
	piece
	dirs, owner int
	hot         bool
}

type canvas struct {
	width int
	cells [][]cell
}

func (c *canvas) at(p point) *cell {
	for p.y >= len(c.cells) {
		c.cells = append(c.cells, make([]cell, c.width))
	}
	if p.x < 0 || p.x >= c.width {
		return &cell{}
	}
	return &c.cells[p.y][p.x]
}

// put writes cleaned text; a wide rune takes the cell after it too.
func (c *canvas) put(x, y int, p piece) {
	for _, r := range p.text {
		if cells(r) == 0 {
			continue
		}
		one := p
		one.text = string(r)
		*c.at(point{x, y}) = cell{piece: one}
		if x++; cells(r) == 2 {
			*c.at(point{x, y}) = cell{owner: -1}
			x++
		}
	}
}

func walk(corners ...point) (path []point) {
	for i, to := range corners {
		if i == 0 {
			path = append(path, to)
		}
		for at := path[len(path)-1]; at != to; path = append(path, at) {
			at.x, at.y = at.x+cmp.Compare(to.x, at.x), at.y+cmp.Compare(to.y, at.y)
		}
	}
	return path
}

func toward(a, b point) int {
	return map[point]int{{0, -1}: up, {1, 0}: right, {0, 1}: down, {-1, 0}: left}[point{b.x - a.x, b.y - a.y}]
}

// thread draws along a path. Where two cross, the one that goes down stays whole.
func (c *canvas) thread(owner int, color color, live bool, path []point) {
	for i, p := range path {
		in, out := toward(p, path[max(0, i-1)]), toward(p, path[min(len(path)-1, i+1)])
		in, out = cmp.Or(in, (out*4)%15), cmp.Or(out, (in*4)%15) // the ends go on straight
		at := c.at(p)
		if at.dirs != 0 && at.owner != owner {
			if in|out != up|down {
				continue
			}
			at.dirs = 0
		}
		at.dirs, at.owner, at.piece = at.dirs|in|out, owner, piece{color: color, dim: !live}
	}
}

// drop makes a short stretch of a live thread heavy: it runs down, beat by beat.
func (c *canvas) drop(live bool, beat, late int, path []point) {
	for i := range 3 {
		if n := (beat+7*late)%(len(path)+12) - i; live && beat > 0 && n >= 0 && n < len(path) {
			c.at(path[n]).hot = true
		}
	}
}

func (c *canvas) lines() (out []line) {
	for _, row := range c.cells {
		l := line{}
		for _, x := range row {
			switch {
			case x.owner < 0: // the second half of a wide rune
				continue
			case x.dirs != 0:
				x.text = string([]rune(" ╵╶╰╷│╭├╴╯─┴╮┤┬┼")[x.dirs])
				if x.dim {
					x.text = strings.NewReplacer("│", "┆", "─", "┄").Replace(x.text)
				} else if x.hot {
					x.text = strings.NewReplacer("│", "┃", "─", "━").Replace(x.text)
				}
			case x.text == "":
				x.text = " "
			}
			if n := len(l); n > 0 && l[n-1].same(x.piece) {
				l[n-1].text += x.text
			} else {
				l = append(l, x.piece)
			}
		}
		out = append(out, l)
	}
	return out
}

func (d dot) piece(heads []head) piece {
	if d.live {
		return strong(say(heads[d.from].color, "●"))
	}
	return say(heads[d.from].color, "•")
}

const (
	dotRows = 3
	dotMost = 8 // side by side
)

// broad has the people in a row above and their projects in a row below. It is
// nil when a name would not fit.
func broad(width, beat int, heads []head, clusters []cluster, links []link) []line {
	type block struct{ dots, wide, port int } // the dots of one person in one project
	blocks, sizes, inside := make([][]block, len(clusters)), make([]int, len(clusters)), make([]int, len(clusters))
	order, mean := make([]int, len(clusters)), make([]float64, len(clusters))
	total, names := 4*(len(clusters)-1), 0
	for i, c := range clusters {
		blocks[i], inside[i], order[i] = make([]block, len(heads)), -2, i
		for _, d := range c.dots {
			if b := &blocks[i][d.from]; b.dots < dotRows*dotMost {
				b.dots++
			}
		}
		n := 0
		for h := range heads {
			if b := &blocks[i][h]; b.dots > 0 {
				b.wide = (b.dots + dotRows - 1) / dotRows
				inside[i], mean[i], n = inside[i]+b.wide+2, mean[i]+float64(h), n+1
			}
		}
		mean[i] /= float64(max(1, n))
		sizes[i] = max(inside[i], textWidth(c.name), textWidth(c.notes[0].text))
		total += sizes[i]
	}
	for _, h := range heads {
		names += textWidth(h.name) + 3
	}
	if total > width || names > width {
		return nil
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(mean[a], mean[b]) }) // under who holds it
	gap, x := 4+min(width/8, (width-total)/max(1, len(clusters)-1)), 0
	middle, ports, taken := make([]int, len(clusters)), make([][]int, len(heads)), map[int]bool{}
	for _, i := range order {
		middle[i] = x + sizes[i]/2
		at := x + (sizes[i]-inside[i])/2
		for h := range heads {
			if b := &blocks[i][h]; b.dots > 0 {
				b.port = at + (b.wide-1)/2
				ports[h], taken[b.port], at = append(ports[h], b.port), true, at+b.wide+2
			}
		}
		x += sizes[i] + gap
	}

	// Each person stands over the middle one of their projects, as far as the names let them.
	row, trunk, next := []int{}, make([]int, len(heads)), 0
	for h, p := range ports {
		if len(p) > 0 {
			row, trunk[h] = append(row, h), p[len(p)/2]
		}
	}
	slices.SortStableFunc(row, func(a, b int) int { return trunk[a] - trunk[b] })
	for _, h := range row {
		size := textWidth(heads[h].name)
		trunk[h] = max(trunk[h], next+size/2)
		next = trunk[h] - size/2 + size + 2
	}
	next = width
	for _, h := range slices.Backward(row) {
		size := textWidth(heads[h].name)
		for trunk[h] = min(trunk[h], next-size+size/2); taken[trunk[h]] && !slices.Contains(ports[h], trunk[h]); {
			trunk[h]--
		}
		next = trunk[h] - size/2 - 2
	}

	// Each person has their own level to go sideways, or shares it with somebody far away.
	level, ends := make([]int, len(heads)), []int{}
	for _, h := range row {
		from, to := min(trunk[h], slices.Min(ports[h])), max(trunk[h], slices.Max(ports[h]))
		if from == to {
			continue
		}
		if level[h] = slices.IndexFunc(ends, func(end int) bool { return end+2 < from }); level[h] < 0 {
			level[h], ends = len(ends), append(ends, 0)
		}
		ends[level[h]] = max(ends[level[h]], to)
	}
	c, end, deep := &canvas{width: width}, len(ends)+2, 0
	for _, h := range row {
		name := heads[h].title()
		c.put(trunk[h]-textWidth(name.text)/2, 0, name)
	}
	for i, l := range links {
		if b := blocks[l.to][l.from]; b.dots > 0 {
			y := level[l.from] + 2
			path := walk(point{trunk[l.from], 1}, point{trunk[l.from], y}, point{b.port, y}, point{b.port, end})
			c.thread(l.from, heads[l.from].color, l.live, path)
			c.drop(l.live, beat, i, path)
		}
	}
	for i, one := range clusters {
		drawn := make([]int, len(heads))
		for _, d := range one.dots {
			if b, n := blocks[i][d.from], drawn[d.from]; n < b.dots {
				c.put(b.port-(b.wide-1)/2+n%b.wide, end+1+n/b.wide, d.piece(heads))
				drawn[d.from], deep = n+1, max(deep, n/b.wide+1)
			}
		}
	}
	for i, one := range clusters {
		c.put(middle[i]-textWidth(one.name)/2, end+deep+1, strong(say(ink, "%s", one.name)))
		c.put(middle[i]-textWidth(one.notes[0].text)/2, end+deep+2, one.notes[0])
	}
	return c.lines()
}

// tall has a line for each project. The people stand above like steps, and a
// knot on their thread ties it to the line.
func tall(width, beat int, heads []head, clusters []cluster, links []link) []line {
	const step = 3
	c, start := &canvas{width: width}, step*len(heads)
	for i, h := range heads {
		name := h.title()
		name.text = cut(name.text, width-step*i)
		c.put(step*i, i, name)
	}
	at := func(l link) (point, point, point) {
		return point{step * l.from, l.from + 1}, point{step * l.from, len(heads) + l.to}, point{start, len(heads) + l.to}
	}
	for _, l := range links {
		from, knot, _ := at(l)
		c.thread(l.from, heads[l.from].color, l.live, walk(from, knot))
	}
	for i, l := range links {
		from, knot, to := at(l)
		c.thread(len(heads)+l.to, heads[l.from].color, l.live, walk(point{knot.x + 1, knot.y}, to))
		c.drop(l.live, beat, i, walk(from, knot, to))
	}
	for _, l := range links {
		_, knot, _ := at(l)
		c.put(knot.x, knot.y, map[bool]piece{true: strong(say(heads[l.from].color, "●")), false: say(heads[l.from].color, "○")}[l.live])
	}
	return c.lines()
}

// graph draws people (or versions), what they hold, and the threads between.
func (p *page) graph(beat int, heads []head, clusters []cluster, links []link) {
	slices.SortStableFunc(links, func(a, b link) int { return cmp.Or(btoi(a.live)-btoi(b.live), a.from-b.from) }) // the lit ones on top
	p.moves = p.moves || slices.ContainsFunc(links, func(l link) bool { return l.live })
	if len(clusters) > 0 && clusters[0].to == (place{}) {
		if out := broad(p.width, beat, heads, clusters, links); out != nil {
			p.lines = append(p.lines, out...)
			return
		}
	}
	threads, entries := tall(p.width, beat, heads, clusters, links), []entry{}
	for i, c := range clusters {
		e := entry{to: c.to, name: c.name, facts: c.notes}
		if y := len(heads) + i; y < len(threads) {
			e.lead = append(threads[y][:len(threads[y])-1], say(ink, " ")) // instead of the empty rest
		}
		for _, d := range c.dots {
			e.dots = append(e.dots, d.piece(heads))
		}
		entries = append(entries, e)
	}
	p.lines = append(p.lines, threads[:min(len(threads), len(heads))]...)
	p.list(entries)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
