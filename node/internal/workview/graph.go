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
	name string
	note piece
	dots []dot
}

type link struct {
	from, to int
	live     bool
	facts    []piece // what a line of its own says
	open     place   // and what enter opens there, if anything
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
	tangle  = 4  // with more crossings than this the eye loses a thread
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
		sizes[i] = max(inside[i], textWidth(c.name), textWidth(c.note.text))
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
	gap := 4 + min(width/5, (width-total)/max(1, len(clusters)-1))
	x := (width - total - (gap-4)*(len(clusters)-1)) / 2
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
	row, name, trunk := []int{}, make([]int, len(heads)), make([]int, len(heads))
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
	apart := func(at []int, ahead bool) []int { // names that touch push the next one ahead, or back
		at, next := slices.Clone(at), 0
		if !ahead {
			next = width
			slices.Reverse(row)
			defer slices.Reverse(row)
		}
		for _, h := range row {
			if size := textWidth(heads[h].name); ahead {
				at[h] = max(at[h], next)
				next = at[h] + size + 2
			} else {
				at[h] = min(at[h], next-size)
				next = at[h] - 2
			}
		}
		return at
	}
	for _, h := range row {
		name[h] = want(h) - textWidth(heads[h].name)/2
	}
	most, least := apart(name, true), apart(name, false)
	for h := range name {
		name[h] = (most[h] + least[h]) / 2
	}
	name = apart(apart(name, true), false)
	for _, h := range row {
		far := func(x int) int { return max(x-want(h), want(h)-x) }
		trunk[h] = -width
		for x := name[h]; x < name[h]+textWidth(heads[h].name); x++ {
			if o, ok := owner[x]; (!ok || o == h) && far(x) < far(trunk[h]) {
				trunk[h] = x
			}
		}
		trunk[h] = max(trunk[h], name[h])
	}

	// Each person goes sideways on a level of their own, the one above whose thread is then crossed less.
	between := func(h, x int) int {
		return btoi(min(trunk[h], ports[h][0]) <= x && x <= max(trunk[h], ports[h][len(ports[h])-1]))
	}
	above := func(a, b int) int { // the crossings with a above b
		n := between(a, trunk[b])
		for _, x := range ports[a] {
			n += between(b, x)
		}
		return n
	}
	lanes, level, deepest := slices.Clone(row), make([]int, len(heads)), 0
	slices.SortStableFunc(lanes, func(a, b int) int { return above(a, b) - above(b, a) })
	for i, h := range lanes {
		if len(ports[h]) == 1 && ports[h][0] == trunk[h] {
			continue // straight down
		}
		for _, o := range lanes[:i] {
			if level[o] > 0 && level[o] >= level[h] && above(h, o)+above(o, h) > 0 {
				level[h] = level[o]
			}
		}
		level[h]++
		deepest = max(deepest, level[h])
	}
	c, end, deep := &canvas{width: width, crossed: map[point]bool{}}, deepest+2, 0
	for _, h := range row {
		c.put(name[h], 0, heads[h].title())
	}
	links = slices.Clone(links)
	slices.SortStableFunc(links, func(a, b link) int { return btoi(a.live) - btoi(b.live) }) // the lit ones on top
	for i, l := range links {
		if b := blocks[l.to][l.from]; b.dots > 0 {
			y := level[l.from] + 1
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
		c.put(middle[i]-textWidth(one.note.text)/2, end+deep+2, one.note)
	}
	return c.lines()
}

// tree has each person with a line for every project below, so that nothing
// ever crosses. With room it goes on in more columns.
func (p *page) tree(beat int, heads []head, clusters []cluster, links []link) {
	type part struct {
		head  int
		links []link
	}
	need, longest, rows := 0, 0, make([]int, len(heads))
	for _, l := range links {
		rows[l.from]++
		longest = max(longest, rows[l.from])
		need = max(need, textWidth(clusters[l.to].name)+4+3+8+3+9) // the thread, some dots and what goes on
	}
	most, columns := max(1, (p.width+6)/(need+6)), [][]part{}
	if links[0].open != (place{}) { // rows to choose from stay one below the other
		most = 1
	}
	height := 2
	if len(heads) > 1 { // somebody alone may go on in the next column, two people would mix
		height = longest + 1
	}
	for ; len(columns) == 0 || len(columns) > most; height++ {
		columns = [][]part{nil}
		used := 0
		for h := range heads {
			rest := []link{}
			for _, l := range links {
				if l.from == h {
					rest = append(rest, l)
				}
			}
			for first := true; first || len(rest) > 0; first = false {
				room := height - used - btoi(used > 0) - 1
				if room < 1 || room < len(rest) && len(rest) < height {
					columns, used, room = append(columns, nil), 0, height-1
				}
				n := min(room, len(rest))
				columns[len(columns)-1] = append(columns[len(columns)-1], part{h, rest[:n]})
				used, rest = used+btoi(used > 0)+1+n, rest[n:]
			}
		}
	}
	top, width, before := len(p.lines), (p.width-6*(len(columns)-1))/len(columns), -1
	for i, parts := range columns {
		q := p
		if i > 0 {
			q = &page{width: width}
		}
		entries := []entry{}
		for j, x := range parts {
			if j > 0 {
				entries = append(entries, entry{})
			}
			title := line{heads[x.head].title()}
			if x.head == before {
				title = append(title, say(soft, ", more"))
			}
			before = x.head
			entries = append(entries, entry{lead: title})
			c := &canvas{width: 4}
			for k, l := range x.links {
				path := walk(point{0, 0}, point{0, k + 1}, point{2, k + 1}) // from the name on
				for _, lit := range []bool{false, true} {
					if !lit || l.live {
						c.thread(0, heads[x.head].color, lit, path)
					}
				}
				c.drop(l.live, beat, k+x.head, path)
			}
			threads := c.lines()
			for k, l := range x.links {
				e := entry{to: l.open, lead: threads[k+1], name: clusters[l.to].name, facts: l.facts}
				for _, d := range clusters[l.to].dots {
					if d.from == l.from {
						e.dots = append(e.dots, d.piece(heads))
					}
				}
				entries = append(entries, e)
			}
		}
		full := p.width
		q.width, q.dense = width, len(columns) > 1
		q.list(entries)
		p.width, p.dense = full, false
		if i > 0 {
			p.beside(top, i*(width+6), q.lines)
		}
	}
}

// beside puts lines at the right of those that are there from top on.
func (p *page) beside(top, at int, lines []line) {
	for i, l := range lines {
		if top+i == len(p.lines) {
			p.add()
		}
		p.lines[top+i] = append(append(p.lines[top+i], say(ink, "%s", strings.Repeat(" ", max(0, at-p.lines[top+i].width())))), l...)
	}
}

// graph draws people (or versions), what they hold, and the threads between.
func (p *page) graph(beat int, heads []head, clusters []cluster, links []link) {
	if len(links) == 0 {
		return
	}
	p.moves = p.moves || slices.ContainsFunc(links, func(l link) bool { return l.live })
	for pitch := 2; pitch > 0 && links[0].open == (place{}); pitch-- {
		if out := broad(p.width, beat, pitch, heads, clusters, links); out != nil {
			p.lines = append(p.lines, out...)
			return
		}
	}
	p.tree(beat, heads, clusters, links)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
