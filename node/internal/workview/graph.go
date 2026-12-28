package workview

import (
	"cmp"
	"slices"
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
	width   int
	cells   [][]cell
	crossed map[point]bool // where one thread goes over another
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
	switch {
	case b.y < a.y:
		return up
	case b.x > a.x:
		return right
	case b.y > a.y:
		return down
	case b.x < a.x:
		return left
	}
	return 0
}

// thread draws along a path. Where two cross, the one that goes down stays whole.
func (c *canvas) thread(owner int, color color, live bool, path []point) {
	for i, p := range path {
		in, out := toward(p, path[max(0, i-1)]), toward(p, path[min(len(path)-1, i+1)])
		in, out = cmp.Or(in, (out*4)%15), cmp.Or(out, (in*4)%15) // the ends go on straight
		at := c.at(p)
		if at.dirs != 0 && at.owner != owner {
			c.crossed[p] = true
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

// strokes has the sign for each set of directions: lit, dashed and heavy.
var strokes = [3][]rune{[]rune(" ╵╶╰╷│╭├╴╯─┴╮┤┬┼"), []rune(" ╵╶╰╷┆╭├╴╯┄┴╮┤┬┼"), []rune(" ╵╶╰╷┃╭├╴╯━┴╮┤┬┼")}

func (c *canvas) lines() (out []line) {
	for _, row := range c.cells {
		l := line{}
		for _, x := range row {
			switch {
			case x.owner < 0: // the second half of a wide rune
				continue
			case x.dirs != 0:
				style := 0
				if x.dim {
					style = 1
				} else if x.hot {
					style = 2
				}
				x.text = string(strokes[style][x.dirs])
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
	dotMost = 24 // of one person in one project
	tangle  = 6  // with more crossings than this the eye loses a thread
)

// broad has the people in a row above and their projects in a row below, with
// dots every pitch cells. It is nil when a name does not fit, or in a tangle.
func broad(width, beat, pitch int, heads []head, clusters []cluster, links []link) []line {
	type block struct{ dots, cols, port int } // the dots of one person in one project
	size := func(b block) int { return b.cols*pitch - pitch + 1 }
	blocks, sizes, inside, order := make([][]block, len(clusters)), make([]int, len(clusters)), make([]int, len(clusters)), make([]int, len(clusters))
	total, names, median := 4*(len(clusters)-1), -2, make([]float64, len(heads))
	for i, c := range clusters {
		blocks[i], inside[i], order[i] = make([]block, len(heads)), -2, i
		for _, d := range c.dots {
			b := &blocks[i][d.from]
			b.dots = min(b.dots+1, dotMost)
			b.cols = max(min(b.dots, dotRows), (b.dots+dotRows-1)/dotRows)
		}
		for h := range heads {
			if b := blocks[i][h]; b.dots > 0 {
				inside[i] += size(b) + 2
			}
		}
		sizes[i] = max(inside[i], textWidth(c.name), textWidth(c.notes[0].text))
		total += sizes[i]
	}
	if total > width {
		return nil
	}

	// Projects go under who holds them, and people over what they hold, until both agree.
	for h := range heads {
		median[h] = float64(h)
	}
	for range 4 {
		under, sum, n := make([]float64, len(clusters)), make([]float64, len(heads)), make([]float64, len(heads))
		for i := range clusters {
			held := 0.0
			for h, b := range blocks[i] {
				if b.dots > 0 {
					under[i], held = under[i]+median[h], held+1
				}
			}
			under[i] /= max(1, held)
		}
		slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(under[a], under[b]) })
		for at, i := range order {
			for h, b := range blocks[i] {
				if b.dots > 0 {
					sum[h], n[h] = sum[h]+float64(at), n[h]+1
				}
			}
		}
		for h := range heads {
			median[h] = sum[h] / max(1, n[h])
		}
	}
	gap, x := 4+min(width/5, (width-total)/max(1, len(clusters)-1)), 0
	middle, ports, owner := make([]int, len(clusters)), make([][]int, len(heads)), map[int]int{}
	for _, i := range order {
		middle[i] = x + sizes[i]/2
		at := x + (sizes[i]-inside[i])/2
		for h := range heads {
			if b := &blocks[i][h]; b.dots > 0 {
				b.port = at + (b.cols-1)/2*pitch
				ports[h], owner[b.port], at = append(ports[h], b.port), h, at+size(*b)+2
			}
		}
		x += sizes[i] + gap
	}

	// Each name stands over the middle one of its projects, as far as the other names
	// let it, and its thread leaves from the letter that makes it straightest.
	row, name, trunk, next := []int{}, make([]int, len(heads)), make([]int, len(heads)), 0
	for h, p := range ports {
		if len(p) > 0 {
			row, names = append(row, h), names+textWidth(heads[h].name)+2
		}
	}
	if names > width {
		return nil
	}
	want := func(h int) int { return ports[h][len(ports[h])/2] }
	slices.SortStableFunc(row, func(a, b int) int { return want(a) - want(b) })
	for _, h := range row {
		name[h] = max(next, want(h)-textWidth(heads[h].name)/2)
		next = name[h] + textWidth(heads[h].name) + 2
	}
	next = width
	for _, h := range slices.Backward(row) {
		end := min(next, name[h]+textWidth(heads[h].name))
		name[h], trunk[h] = end-textWidth(heads[h].name), -width
		for x := name[h]; x < end; x++ {
			if o, ok := owner[x]; (!ok || o == h) && max(x-want(h), want(h)-x) < max(trunk[h]-want(h), want(h)-trunk[h]) {
				trunk[h] = x
			}
		}
		trunk[h], next = max(trunk[h], name[h]), name[h]-2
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
	c, end, deep := &canvas{width: width, crossed: map[point]bool{}}, len(ends)+2, 0
	for _, h := range row {
		c.put(name[h], 0, heads[h].title())
	}
	for i, l := range links {
		if b := blocks[l.to][l.from]; b.dots > 0 {
			y := level[l.from] + 2
			path := walk(point{trunk[l.from], 1}, point{trunk[l.from], y}, point{b.port, y}, point{b.port, end})
			c.thread(l.from, heads[l.from].color, l.live, path)
			c.drop(l.live, beat, i, path)
		}
	}
	if len(c.crossed) > tangle {
		return nil
	}
	for i, one := range clusters {
		drawn := make([]int, len(heads))
		for _, d := range one.dots {
			if b, n := blocks[i][d.from], drawn[d.from]; n < b.dots {
				c.put(b.port+(n%b.cols-(b.cols-1)/2)*pitch, end+1+n/b.cols, d.piece(heads))
				drawn[d.from], deep = n+1, max(deep, n/b.cols+1)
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
	c, start := &canvas{width: width, crossed: map[point]bool{}}, step*len(heads)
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
		for pitch := 2; pitch > 0; pitch-- {
			if out := broad(p.width, beat, pitch, heads, clusters, links); out != nil {
				p.lines = append(p.lines, out...)
				return
			}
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
