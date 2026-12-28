package workview

import (
	"cmp"
	"slices"
	"strings"
)

// The graph is made of threads: from each person (or version) above to what it
// holds below. A thread is lit while somebody works at its end, dashed when not.

type head struct {
	name  string
	color color
	live  bool
}

func (h head) title() piece { return piece{text: h.name, color: h.color, bold: h.live, dim: !h.live} }

type cluster struct {
	name string
	note piece
}

type link struct {
	from, to int
	live     bool
	dots     []bool  // one for each run: does it go on now
	facts    []piece // what a line of its own says
	open     place   // and what enter opens there, if anything
	port     int     // where it ends, side by side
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
}

// flow is a lit thread on the page: what moves runs along it. A cell with no
// sign is a corner, or where another thread goes over it.
type flow struct {
	color color
	path  []sign
}

type sign struct {
	point
	text string
}

func (f flow) shift(x, y int) flow {
	f.path = slices.Clone(f.path)
	for i := range f.path {
		f.path[i].x, f.path[i].y = f.path[i].x+x, f.path[i].y+y
	}
	return f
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

// flow is the thread along a path, once all are drawn.
func (c *canvas) flow(owner int, path []point) (f flow) {
	for _, p := range path {
		at, x := c.at(p), sign{point: p}
		if f.color = cmp.Or(f.color, at.color); at.owner == owner && (at.dirs == up|down || at.dirs == left|right) {
			x.text = string(strokes[0][at.dirs])
		}
		f.path = append(f.path, x)
	}
	return f
}

// strokes has the sign for each set of directions: lit and dashed.
var strokes = [2][]rune{[]rune(" ╵╶╰╷│╭├╴╯─┴╮┤┬┼"), []rune(" ╵╶╰╷┆╭├╴╯┄┴╮┤┬┼")}

func (c *canvas) lines() (out []line) {
	for _, row := range c.cells {
		l := line{}
		for _, x := range row {
			switch {
			case x.owner < 0: // the second half of a wide rune
				continue
			case x.dirs != 0:
				x.text = string(strokes[btoi(x.dim)][x.dirs])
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

func (h head) dot(live bool) piece {
	if live {
		return strong(say(h.color, "●"))
	}
	return say(h.color, "•")
}

const (
	dotRows = 3
	dotMost = 24 // of one person in one project
	tangle  = 4  // with more crossings than this the eye loses a thread
)

// broad has the people in a row above and their projects in a row below, with
// dots every pitch cells. It is nil when a name does not fit, or in a tangle.
func broad(width, pitch int, heads []head, clusters []cluster, links []link) (lines []line, flows []flow) {
	links = slices.Clone(links)
	slices.SortStableFunc(links, func(a, b link) int { return a.from - b.from })
	cols := func(l link) int { return max(min(len(l.dots), dotRows), (min(len(l.dots), dotMost)+dotRows-1)/dotRows) }
	room := func(l link) int { return cols(l)*pitch - pitch + 3 }
	inside, sizes, order := make([]int, len(clusters)), make([]int, len(clusters)), make([]int, len(clusters))
	for _, l := range links {
		inside[l.to] += room(l)
	}
	total := 4 * (len(clusters) - 1)
	for i, c := range clusters {
		order[i], sizes[i] = i, max(inside[i]-2, textWidth(c.name), textWidth(c.note.text))
		total += sizes[i]
	}
	if total > width {
		return nil, nil
	}

	// Projects go under who holds them, and people over what they hold, until both agree.
	over, at := make([]float64, len(heads)), make([]float64, len(clusters))
	middle := func(of, to []float64, ends func(link) (int, int)) {
		n := make([]float64, len(of))
		clear(of)
		for _, l := range links {
			a, b := ends(l)
			of[a], n[a] = (of[a]*n[a]+to[b])/(n[a]+1), n[a]+1
		}
	}
	for h := range over {
		over[h] = float64(h)
	}
	for range 4 {
		middle(at, over, func(l link) (int, int) { return l.to, l.from })
		slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(at[a], at[b]) })
		for x, i := range order {
			at[i] = float64(x)
		}
		middle(over, at, func(l link) (int, int) { return l.from, l.to })
	}
	gap := 4 + min(width/5, (width-total)/max(1, len(clusters)-1))
	x := (width - total - (gap-4)*(len(clusters)-1)) / 2
	center, ports, owner := make([]int, len(clusters)), make([][]int, len(heads)), map[int]int{}
	for _, i := range order {
		center[i] = x + sizes[i]/2
		next := x + (sizes[i]-inside[i]+2)/2
		for n := range links {
			if l := &links[n]; l.to == i {
				l.port = next + (cols(*l)-1)/2*pitch
				ports[l.from], owner[l.port], next = append(ports[l.from], l.port), l.from, next+room(*l)
			}
		}
		x += sizes[i] + gap
	}

	// Each name stands over the middle one of its projects, names that touch push each other
	// away, and a thread leaves from the letter that makes it straightest.
	row, name, trunk, names := []int{}, make([]int, len(heads)), make([]int, len(heads)), -2
	size := make([]int, len(heads))
	want := func(h int) int { return ports[h][len(ports[h])/2] }
	for h := range heads {
		if size[h] = textWidth(heads[h].name); len(ports[h]) > 0 {
			row, name[h], names = append(row, h), want(h)-size[h]/2, names+size[h]+2
		}
	}
	if names > width {
		return nil, nil
	}
	slices.SortStableFunc(row, func(a, b int) int { return want(a) - want(b) })
	apart := func(ahead, back []int) { // two cells between names: pushed to the right only, and to the left only
		next, last := 0, width
		for _, h := range row {
			ahead[h] = max(next, ahead[h])
			next = ahead[h] + size[h] + 2
		}
		for _, h := range slices.Backward(row) {
			back[h] = min(last-size[h], back[h])
			last = back[h] - 2
		}
	}
	back := slices.Clone(name)
	apart(name, back)
	for h := range name {
		name[h] = (name[h] + back[h]) / 2 // between the two
	}
	apart(name, name) // and into the window again
	for _, h := range row {
		far := func(x int) int { return max(x-want(h), want(h)-x) }
		trunk[h] = -width
		for x := name[h]; x < name[h]+size[h]; x++ {
			if o, ok := owner[x]; (!ok || o == h) && far(x) < far(trunk[h]) {
				trunk[h] = x
			}
		}
		if trunk[h] < 0 { // every letter stands over the thread of somebody else
			return nil, nil
		}
	}

	// Each person goes sideways on a level of their own, the one above whose thread is then crossed less.
	above := func(a, b int) (n int) { // the crossings with a above b
		for i, x := range append([]int{trunk[b]}, ports[a]...) {
			h := b
			if i == 0 {
				h = a
			}
			n += btoi(min(trunk[h], ports[h][0]) <= x && x <= max(trunk[h], ports[h][len(ports[h])-1]))
		}
		return n
	}
	lanes, level := slices.Clone(row), make([]int, len(heads))
	slices.SortStableFunc(lanes, func(a, b int) int { return above(a, b) - above(b, a) })
	for i, h := range lanes {
		if len(ports[h]) == 1 && ports[h][0] == trunk[h] {
			continue // straight down
		}
		for _, o := range lanes[:i] {
			if above(h, o)+above(o, h) > 0 {
				level[h] = max(level[h], level[o])
			}
		}
		level[h]++
	}
	c, end, deep := &canvas{width: width, crossed: map[point]bool{}}, slices.Max(level)+2, 0
	for _, h := range row {
		c.put(name[h], 0, heads[h].title())
	}
	slices.SortStableFunc(links, func(a, b link) int { return btoi(a.live) - btoi(b.live) }) // the lit ones on top
	paths := make([][]point, len(links))
	for i, l := range links {
		y := level[l.from] + 1
		paths[i] = walk(point{trunk[l.from], 1}, point{trunk[l.from], y}, point{l.port, y}, point{l.port, end})
		c.thread(l.from, heads[l.from].color, l.live, paths[i])
		for n, lit := range l.dots[:min(len(l.dots), dotMost)] {
			c.put(l.port+(n%cols(l)-(cols(l)-1)/2)*pitch, end+1+n/cols(l), heads[l.from].dot(lit))
			deep = max(deep, n/cols(l)+1)
		}
	}
	if len(c.crossed) > tangle {
		return nil, nil
	}
	for i, one := range clusters {
		c.put(center[i]-textWidth(one.name)/2, end+deep+1, strong(say(ink, "%s", one.name)))
		c.put(center[i]-textWidth(one.note.text)/2, end+deep+2, one.note)
	}
	for i, l := range links {
		if l.live {
			flows = append(flows, c.flow(l.from, paths[i]))
		}
	}
	return c.lines(), flows
}

// tree has each person with a line for every project below, so that nothing
// ever crosses. With room it goes on in more columns.
func (p *page) tree(heads []head, clusters []cluster, links []link) {
	need, longest, of := 0, 0, make([][]link, len(heads))
	for _, l := range links {
		of[l.from] = append(of[l.from], l)
		longest = max(longest, len(of[l.from]))
		need = max(need, textWidth(clusters[l.to].name)+4+3+8+3+9) // the thread, some dots and what goes on
	}
	most := max(1, (p.width+6)/(need+6))
	if links[0].open != (place{}) { // rows to choose from stay one below the other
		most = 1
	}
	if len(heads) == 1 { // somebody alone goes on in the next column, two people would mix
		longest = (longest + most - 1) / most
	}
	columns := [][]entry{}
	for height := longest + 1; len(columns) == 0 || len(columns) > most; height++ {
		columns = [][]entry{nil}
		used := 0
		for h := range heads {
			rest, title := of[h], line{heads[h].title()}
			for first := true; first || len(rest) > 0; first = false {
				if !first {
					title = append(title[:1:1], say(soft, ", more"))
				}
				part := rest[:min(longest, len(rest))]
				if rest = rest[len(part):]; used > 0 && used+len(part)+2 > height {
					columns, used = append(columns, nil), 0
				}
				last := &columns[len(columns)-1]
				if used > 0 {
					*last, used = append(*last, entry{}), used+1
				}
				*last, used = append(append(*last, entry{lead: title}), branches(heads[h], clusters, part)...), used+len(part)+1
			}
		}
	}
	top, whole := len(p.lines), *p
	for i, entries := range columns {
		q := p
		if i > 0 {
			q = &page{}
		}
		q.width, q.dense = (whole.width-6*(len(columns)-1))/len(columns), len(columns) > 1
		q.list(entries)
		if at := i * (q.width + 6); i > 0 {
			for _, f := range q.flows {
				p.flows = append(p.flows, f.shift(at, top))
			}
			for n, l := range q.lines {
				if top+n == len(p.lines) {
					p.add()
				}
				p.lines[top+n] = append(append(p.lines[top+n], say(ink, "%s", strings.Repeat(" ", max(0, at-p.lines[top+n].width())))), l...)
			}
		}
	}
	p.width, p.dense = whole.width, whole.dense
}

// branches are the lines of one person, hanging on their thread.
func branches(h head, clusters []cluster, links []link) (out []entry) {
	c := &canvas{width: 4}
	path := func(k int) []point { return walk(point{0, 0}, point{0, k + 1}, point{2, k + 1}) } // from the name on
	for _, lit := range []bool{false, true} {
		for k, l := range links {
			if l.live == lit {
				c.thread(0, h.color, lit, path(k))
			}
		}
	}
	threads := c.lines()
	for k, l := range links {
		e := entry{to: l.open, lead: threads[k+1], name: clusters[l.to].name, facts: l.facts}
		if l.live {
			e.flow = c.flow(0, path(k)[1:]).shift(0, -k-1)
		}
		for _, lit := range l.dots {
			e.dots = append(e.dots, h.dot(lit))
		}
		out = append(out, e)
	}
	return out
}

// graph draws people (or versions), what they hold, and the threads between.
func (p *page) graph(heads []head, clusters []cluster, links []link) {
	if len(links) == 0 {
		return
	}
	for pitch := 2; pitch > 0 && links[0].open == (place{}); pitch-- {
		if lines, flows := broad(p.width, pitch, heads, clusters, links); lines != nil {
			for _, f := range flows {
				p.flows = append(p.flows, f.shift(0, len(p.lines)))
			}
			p.lines = append(p.lines, lines...)
			return
		}
	}
	p.tree(heads, clusters, links)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
