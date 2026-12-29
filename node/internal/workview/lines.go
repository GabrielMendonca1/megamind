package workview

import (
	"cmp"
	"container/heap"
	"slices"
	"strings"
)

// Lines of the network go from cell to cell, never over a name or a dot. Where
// two meet they cross at a right angle.

const (
	up = iota
	right
	down
	left
)

var way = [4][2]int{up: {0, -1}, right: {1, 0}, down: {0, 1}, left: {-1, 0}}

// thin is a thread of a person, heavy and double are messages, dotted leads to a channel.
type weight uint8

const none, dotted, thin, heavy, double weight = 0, 1, 2, 3, 4

// signs has the character for the arms up, right, down and left of a cell: 1 thin, 2 heavy, 3 double.
var signs = func() map[string]rune {
	all := map[string]rune{}
	for s := range strings.FieldsSeq("0101─ 1010│ 0110╭ 0011╮ 1100╰ 1001╯ 1110├ 1011┤ 0111┬ 1101┴ 1111┼ " +
		"0202━ 2020┃ 0220┏ 0022┓ 2200┗ 2002┛ 2220┣ 2022┫ 0222┳ 2202┻ 2222╋ 1210┝ 2120┠ 1012┥ 2021┨ 0212┯ 0121┰ 1202┷ 2101┸ 1212┿ 2121╂ " +
		"0303═ 3030║ 0330╔ 0033╗ 3300╚ 3003╝ 3330╠ 3033╣ 0333╦ 3303╩ 3333╬ 1313╪ 3131╫ 0313╤ 1303╧ 3130╟ 3031╢") {
		all[s[:4]] = []rune(s[4:])[0]
	}
	return all
}()

type cell struct {
	text string    // or half: the second cell of a wide letter
	look piece     // color, bold and dim of the text
	arms [4]weight // of the lines that go through
	line [2]int    // which one goes up and down here, and which one across
	full bool      // no line goes here
}

const half = "\x00"

type canvas struct {
	wide, high int
	page       int // lines of a page, or 0
	cells      []cell
}

func newCanvas(wide, high, page int) *canvas {
	return &canvas{wide: wide, high: high, page: page, cells: make([]cell, wide*high)}
}

func (c *canvas) at(x, y int) *cell {
	if x < 0 || y < 0 || x >= c.wide || y >= c.high {
		return &cell{full: true}
	}
	return &c.cells[y*c.wide+x]
}

// write puts a text where no line may go, nor right beside it.
func (c *canvas) write(x, y int, p piece) {
	c.at(x-1, y).full = true
	last := x
	for _, r := range p.text {
		n, look := cells(r), p
		if n == 0 { // it belongs to the letter before
			c.at(last, y).text += string(r)
			continue
		}
		look.text = ""
		*c.at(x, y) = cell{text: string(r), look: look, full: true}
		for i := 1; i < n; i++ {
			*c.at(x+i, y) = cell{text: half, full: true}
		}
		last, x = x, x+n
	}
	c.at(x, y).full = true
}

// fill keeps lines out of n cells.
func (c *canvas) fill(x, y, n int) {
	for i := range n {
		c.at(x+i, y).full = true
	}
}

// arm draws from the middle of a cell to one side.
func (c *canvas) arm(x, y, to int, w weight, look piece, line int) {
	at := c.at(x, y)
	if at.text != "" {
		return
	}
	if w >= slices.Max(at.arms[:]) {
		at.look = look
	}
	at.arms[to], at.line[to%2] = max(at.arms[to], w), line
}

// straight draws along a row or a column, both ends too.
func (c *canvas) straight(x, y, to, n int, w weight, look piece, line int) {
	for range n {
		c.arm(x, y, to, w, look, line)
		x, y = x+way[to][0], y+way[to][1]
		c.arm(x, y, (to+2)%4, w, look, line)
	}
}

func (c cell) sign() string {
	most := slices.Max(c.arms[:])
	if c.text != "" || most == none {
		return cmp.Or(c.text, " ")
	}
	if across := c.arms[left]+c.arms[right] > 0; most == dotted && across != (c.arms[up]+c.arms[down] > 0) {
		return pick(across, "┈", "┊")
	}
	key, all := "", ""
	for _, w := range c.arms {
		key += string("01123"[w])
		all += string(pick(w > 0, "01123"[most], '0'))
	}
	return string(cmp.Or(signs[key], signs[all], ' '))
}

// row is a line of the page.
func (c *canvas) row(y int) (out line) {
	for x := range c.wide {
		at := c.at(x, y)
		text, look := at.sign(), at.look
		if text == half {
			continue
		}
		look.text = text
		if n := len(out) - 1; n >= 0 && (text == " " || out[n].color == look.color && out[n].bold == look.bold && out[n].dim == look.dim) {
			out[n].text += look.text
		} else {
			out = append(out, look)
		}
	}
	return out
}

// port is a cell where a line may begin, and the side it leaves to.
type port struct{ x, y, to, cost int }

type step struct{ cost, guess, state int }

type steps []step

func (s steps) Len() int           { return len(s) }
func (s steps) Less(i, j int) bool { return s[i].guess < s[j].guess }
func (s steps) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }
func (s *steps) Push(x any)        { *s = append(*s, x.(step)) }
func (s *steps) Pop() any          { x := (*s)[len(*s)-1]; *s = (*s)[:len(*s)-1]; return x }

// join draws the shortest quiet way between two groups of ports: few turns, few
// crossings, and beside another line only if there is no other way. Lines with
// the same number grow together. It says if there is a way.
func (c *canvas) join(from, to []port, w weight, look piece, line int) bool {
	// A state is a cell and the side the line goes on to.
	best, came := make([]int32, 4*len(c.cells)), make([]int32, 4*len(c.cells))
	open, ends := steps{}, map[int]int{}
	x0, y0, x1, y1 := c.wide, c.high, 0, 0
	for _, p := range to {
		if !c.at(p.x, p.y).full {
			ends[4*(p.y*c.wide+p.x)+(p.to+2)%4] = p.cost
			x0, y0, x1, y1 = min(x0, p.x), min(y0, p.y), max(x1, p.x), max(y1, p.y)
		}
	}
	guess := func(x, y int) int { return pick(w == dotted, 0, max(0, x0-x, x-x1)+2*max(0, y0-y, y-y1)) } // a dotted one looks for its own kind
	reach := func(x, y, to, cost int, before int) {
		at := c.at(x, y)
		if at.full {
			return
		}
		state := 4*(y*c.wide+x) + to
		if best[state] == 0 || int32(cost) < best[state]-1 {
			best[state], came[state] = int32(cost)+1, int32(before)
			heap.Push(&open, step{cost, cost + guess(x, y), state})
		}
	}
	// price is what it costs to come into a cell on one side and to leave it on another.
	price := func(x, y, in, out int) int {
		at, cost := c.at(x, y), pick(in%2 == 1, 1, 2)
		if in != out {
			cost += 5
		}
		if c.page > 0 && (y%c.page == 0 || y%c.page == c.page-1) && in%2+out%2 > 0 { // straight on to another page
			cost += 40
		}
		busy := at.arms != [4]weight{}
		switch {
		case at.line[in%2] == line && (in == out || at.line[out%2] == line):
			return 0
		case at.line[in%2] == line && at.arms[out]+at.arms[(out+2)%4] == 0, at.line[out%2] == line && at.arms[in]+at.arms[(in+2)%4] == 0:
			return 1
		case busy && in == out && at.arms[in]+at.arms[(in+2)%4] == 0:
			cost += 4 // it crosses
		case busy:
			cost += 300
		default:
			for _, side := range []int{(in + 1) % 4, (in + 3) % 4} { // a line right beside it is hard to follow
				beside := c.at(x+way[side][0], y+way[side][1])
				cost += pick(beside.line[in%2] != line && beside.arms[in]+beside.arms[(in+2)%4] > 0, 3, 0)
			}
		}
		return cost
	}
	for _, p := range from {
		for out := range 4 {
			if out != (p.to+2)%4 {
				reach(p.x, p.y, out, p.cost+price(p.x, p.y, p.to, out), -1-p.to)
			}
		}
	}
	for len(open) > 0 {
		s := heap.Pop(&open).(step)
		if s.cost > int(best[s.state])-1 {
			continue
		}
		x, y, to := s.state/4%c.wide, s.state/4/c.wide, s.state%4
		if _, ok := ends[s.state]; ok {
			c.draw(came, s.state, w, look, line)
			return true
		}
		x, y = x+way[to][0], y+way[to][1]
		if c.at(x, y).full {
			continue
		}
		for out := range 4 {
			if out != (to+2)%4 {
				more := 0
				if cost, ok := ends[4*(y*c.wide+x)+out]; ok {
					more = cost
				}
				reach(x, y, out, s.cost+more+price(x, y, to, out), s.state)
			}
		}
	}
	return false
}

// draw goes back along a way that was found.
func (c *canvas) draw(came []int32, state int, w weight, look piece, line int) {
	for out := state % 4; ; {
		x, y := state/4%c.wide, state/4/c.wide
		c.arm(x, y, out, w, look, line)
		before := int(came[state])
		if before < 0 { // back to where it leaves
			c.arm(x, y, (1-before)%4, w, look, line)
			return
		}
		c.arm(x, y, (before%4+2)%4, w, look, line)
		state, out = before, before%4
	}
}
