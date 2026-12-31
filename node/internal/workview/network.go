package workview

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
)

// End is one end of a link: a person, where they worked, and which worker of
// theirs. Without a project they had none, or this person may not see it.
type End struct{ Person, Project, Worker string }

// Link is how often one wrote to another in the last 7 days.
type Link struct {
	From, To End
	Count    int
	At       string
}

// Source is how often the tasks of somebody came from WhatsApp or Gmail.
type Source struct {
	Channel, Project, Person string
	Count                    int
}

// node is what a line can end at: a cluster, or the person above without a project.
type node struct{ person, project string }

// cluster is the work of one person in one project: a dot for each run or session.
type cluster struct {
	node
	name       string
	color      color
	live, dots int
	exact      bool // the server sent a mark for every run
	label      []string
	shape      []string // its rows, ● first in the middle
	column     int      // where its thread comes down
	head       int      // the line of the name it hangs on
	x, y, wide int      // of what is drawn, without the thread
}

func (c *cluster) middle() int { return c.y + len(c.shape)/2 }
func (c *cluster) high() int   { return len(c.shape) + len(c.label) }

// edges are the first and the last cell of a row of the shape.
func (c *cluster) edges(row int) (from, to int) {
	size := textWidth(c.shape[row])
	from = c.x + (c.wide-size)/2
	return from, from + size - 1
}

// owner is a person with a bar above their clusters.
type owner struct {
	Person
	color      color
	clusters   []*cluster
	x, y, wide int
	threads    []int // the columns where threads leave the bar
	heads      []int // the lines of the name: one on each page with clusters
}

func (o *owner) title() (name, count string) {
	n := 0
	for _, c := range o.clusters {
		n += c.dots
	}
	return clean(o.Name), pick(n > 0, fmt.Sprint(" ", n), "")
}

// network is the picture before the lines between clusters are drawn.
type network struct {
	owners     []*owner
	clusters   []*cluster
	wide, high int
	page       int // lines of a page, or 0: the window turns from page to page, so that its edge cuts nothing
	below      int // the first line of the box of the channels
	channels   []string
	uses       []int
	strongest  int // how many lines are drawn, if not all
	lost       int // lines that found no way
}

// names of the channels as people write them.
var channelNames = map[string]string{"whatsapp": "WhatsApp", "gmail": "Gmail"}

func channelName(s string) string { return cmp.Or(channelNames[s], cut(clean(s), 20)) }

// shape puts n dots in rows, as round as it goes: loose, close to each other, or
// flat. Those of live work are in the middle.
func shape(n, live, form int) []string {
	high := 9
	for i, most := range [][]int{{5, 12, 27, 46}, {7, 27, 70}, {7, 40, 90}}[form] {
		if n <= most {
			high = 2*i + 1
			break
		}
	}
	middle, sum, round, rows := high/2, 0.0, make([]float64, high), make([]int, high)
	for i := range high { // how wide a circle is there
		off := float64(i-middle) / float64(middle+1)
		round[i] = math.Sqrt(1 - off*off)
		sum += round[i]
	}
	lacks := func(i int) float64 { return round[i]/sum*float64(n) - float64(rows[i]) }
	rows[middle] = max(1, n)
	add := func(i, n int) { rows[i], rows[high-1-i], rows[middle] = rows[i]+n, rows[i]+n, rows[middle]-2*n }
	for i := range middle { // above and below the same. Loose dots stand in the gaps of the row beside them
		add(i, 2-(n+pick(form == 0, middle-i, 0))%2)
	}
	for {
		thin := middle
		for i := range middle {
			if lacks(i) > 0 && (thin == middle || lacks(i) > lacks(thin)) {
				thin = i
			}
		}
		if thin == middle || rows[middle]-4 < max(rows[thin]+2, slices.Max(rows[:middle]))-1 {
			break
		}
		add(thin, 2)
	}
	out, between := make([]string, high), pick(form == 0, " ", "")
	for i := range high {
		row := middle + (i+1)/2*(1-i%2*2) // from the middle on
		now := min(live, rows[row])
		rest := rows[row] - now
		live -= now
		dots := strings.Repeat("•", rest/2) + strings.Repeat("●", now) + strings.Repeat("•", rest-rest/2)
		out[row] = strings.Join(strings.Split(pick(n == 0, "○", dots), ""), between)
	}
	return out
}

// broken is a name in lines of n cells, broken where it has a sign, if it can be.
func broken(name string, n int) (out []string) {
	l := ""
	for _, part := range strings.SplitAfter(strings.NewReplacer("-", "-\x00", "_", "_\x00", ".", ".\x00", " ", " \x00", "/", "/\x00").Replace(name), "\x00") {
		part = strings.TrimSuffix(part, "\x00")
		if l != "" && textWidth(strings.TrimRight(l+part, " ")) > n {
			out, l = append(out, strings.TrimSpace(l)), ""
		}
		l += part
	}
	out = append(out, strings.TrimSpace(l))
	for i := 0; i < len(out); i++ {
		if textWidth(out[i]) > n {
			out = slices.Replace(out, i, i+1, wrap(out[i], n)...)
		}
	}
	return out
}

// owners are the people with something to show, each with their clusters: those
// of the projects, and those that only a line leads to.
func (o *Overview) owners() (all []*owner, channels []string, uses []int) {
	by, there := map[string]*owner{}, map[node]*cluster{}
	for _, p := range o.People {
		x := &owner{Person: p, color: crowd + color(max(0, p.Color)%people)}
		by[p.ID], all = x, append(all, x)
	}
	add := func(n node) *cluster {
		if x := by[n.person]; x != nil && n.project != "" && there[n] == nil {
			there[n] = &cluster{node: n, name: clean(n.project), color: x.color, exact: true}
			x.clusters = append(x.clusters, there[n])
		}
		return there[n]
	}
	for _, p := range o.Projects {
		for _, m := range p.Marks {
			if c := add(node{m.By, p.Project}); c != nil {
				c.dots, c.live, c.exact = c.dots+1, c.live+pick(m.Live, 1, 0), p.Runs+p.Sessions <= len(p.Marks)
			}
		}
	}
	named := map[string]bool{}
	for _, l := range o.Links {
		for _, e := range []End{l.From, l.To} {
			add(node{e.Person, e.Project})
			named[e.Person] = true
		}
	}
	for _, s := range o.Sources {
		add(node{s.Person, s.Project})
		i := slices.Index(channels, s.Channel)
		if i < 0 {
			i, channels, uses = len(channels), append(channels, s.Channel), append(uses, 0)
		}
		uses[i] += s.Count
	}
	return slices.DeleteFunc(all, func(x *owner) bool { return len(x.clusters) == 0 && !named[x.ID] }), channels, uses
}

// arrange finds the picture that shows the most in a window: loose clusters if
// they fit, then closer ones. What does not fit in its height goes on another page.
func (o *Overview) arrange(width, height int) *network {
	try := func(form, letters, gap, page int) *network {
		n := &network{wide: width, page: page}
		n.owners, n.channels, n.uses = o.owners()
		n.place(form, letters, gap)
		return n
	}
	names := []int{24, 16, 12} // the longest line of a name
	for form := range 3 {
		for _, letters := range names {
			for gap := 5; gap > 0; gap-- { // room to breathe
				if n := try(form, letters, gap, 0); n.high <= height {
					return n
				}
			}
		}
	}
	page := pick(height < 11, 0, height) // a name, a cluster and a lane need so many lines
	best := try(2, names[0], 2, page)
	for _, letters := range names {
		for gap := 2; gap > 0; gap-- {
			if n := try(2, letters, gap, page); n.high < best.high {
				best = n
			}
		}
	}
	return best
}

// fit is the line where something so high begins, here or on the next page.
func (n *network) fit(y, high int) int {
	if n.page > 0 && y%n.page+high > n.page {
		return (y/n.page + 1) * n.page
	}
	return y
}

const (
	before = 4 // cells for the thread in front of a cluster
	behind = 2 // cells behind it, where lines go by
)

func (n *network) place(form, letters, gap int) {
	least := make([]int, len(n.owners)) // the cells one column of each needs
	for i, x := range n.owners {
		name, count := x.title()
		least[i] = textWidth(name) + max(textWidth(count), len(", more")) + 2
		for _, c := range x.clusters {
			c.label, c.shape = broken(c.name, letters), shape(c.dots, c.live, form)
			for _, s := range append(slices.Clone(c.label), c.shape...) {
				c.wide = max(c.wide, textWidth(s))
			}
			least[i] = max(least[i], before+c.wide+behind)
		}
		least[i] = min(least[i], n.wide)
	}
	tiers := 1
	for ; tiers < len(n.owners); tiers++ {
		each, fits := (len(n.owners)+tiers-1)/tiers, true
		for from := 0; from < len(n.owners); from += each {
			sum := 0
			for _, w := range least[from:min(from+each, len(n.owners))] {
				sum += w
			}
			fits = fits && sum <= n.wide
		}
		if fits {
			break
		}
	}
	each, y := (len(n.owners)+tiers-1)/max(1, tiers), 0
	for from := 0; from < len(n.owners); from += each {
		to := min(from+each, len(n.owners))
		y = n.tier(n.owners[from:to], least[from:to], y, gap) + 1
	}
	n.high = max(0, y-1)
	if len(n.channels) > 0 {
		if n.below = n.high + 1; n.fit(n.below, 3) > n.below {
			n.below = n.fit(n.below, 3) + 1
		}
		n.high = n.below + 3
	}
	if n.page > 0 { // whole pages
		n.high = (n.high + n.page - 1) / n.page * n.page
	}
}

// tier puts some people side by side and gives the last line they need. Who has
// the most work gets more columns.
func (n *network) tier(all []*owner, least []int, y, gap int) (bottom int) {
	columns, free := make([]int, len(all)), n.wide
	high := func(i, columns int) (out int) { // of that person in so many columns
		ends := make([]int, columns)
		for _, c := range all[i].clusters {
			at := slices.Index(ends, slices.Min(ends))
			ends[at] += c.high() + gap
		}
		return slices.Max(ends)
	}
	for i, w := range least {
		columns[i], free = 1, free-w
	}
	for {
		most := -1
		for i := range all {
			if least[i] <= free && columns[i] < len(all[i].clusters) && (most < 0 || high(i, columns[i]) > high(most, columns[most])) {
				most = i
			}
		}
		if most < 0 {
			break
		}
		columns[most]++
		free -= least[most]
	}
	sum := 0
	for _, c := range columns {
		sum += c
	}
	lane, first := min(gap, 2), 0 // the lines above the first clusters, and how high those are
	for _, o := range all {
		if len(o.clusters) > 0 {
			first = max(first, o.clusters[0].high())
		}
	}
	y = n.fit(y, 2+lane+first)
	more := min(free/max(1, sum), 10) // each column gets a part of what is left
	x := (free - more*sum) / 2
	for i, o := range all {
		size := least[i] + more
		o.x, o.y, o.wide, o.heads = x, y, size*columns[i], []int{y}
		ends := make([]int, columns[i])
		for k := range ends {
			ends[k] = y + 2 + lane
		}
		for _, c := range o.clusters {
			k := slices.Index(ends, slices.Min(ends))
			c.column, c.y, c.head = o.x+k*size+1, n.fit(ends[k], c.high()), y
			if n.page > 0 && c.y/n.page > y/n.page { // there the name stands again
				c.head = c.y / n.page * n.page
				c.y = max(c.y, c.head+2+lane)
			}
			if !slices.Contains(o.heads, c.head) {
				o.heads = append(o.heads, c.head)
			}
			c.x = c.column - 1 + before + max(0, size-before-behind-c.wide)/2
			ends[k] = c.y + c.high() + gap
			if bottom = max(bottom, c.y+c.high()); !slices.Contains(o.threads, c.column) {
				o.threads = append(o.threads, c.column)
			}
			n.clusters = append(n.clusters, c)
		}
		bottom, x = max(bottom, y+2), x+o.wide
	}
	return bottom
}

// tie is what two ends wrote to each other, both ways in one line.
type tie struct {
	a, b  node
	count int
}

// ties are those of the cluster that is chosen, or all, with the most first.
func (o *Overview) ties(chosen node) (all []tie) {
	for _, l := range o.Links {
		a, b := node{l.From.Person, l.From.Project}, node{l.To.Person, l.To.Project}
		if a.person > b.person || a.person == b.person && a.project > b.project {
			a, b = b, a
		}
		if a == b || chosen != (node{}) && a != chosen && b != chosen {
			continue
		}
		if i := slices.IndexFunc(all, func(t tie) bool { return t.a == a && t.b == b }); i >= 0 {
			all[i].count += l.Count
		} else {
			all = append(all, tie{a, b, l.Count})
		}
	}
	slices.SortStableFunc(all, func(a, b tie) int { return b.count - a.count })
	return all
}

// ports are the cells around a cluster, or below a bar, where a line may end.
func (n *network) ports(at node) (all []port) {
	for _, o := range n.owners {
		for x := o.x + 1; o.ID == at.person && at.project == "" && x < o.x+o.wide-behind-2; x++ {
			if !slices.Contains(o.threads, x) {
				all = append(all, port{x, o.y + 2, down, 0})
			}
		}
	}
	for _, c := range n.clusters {
		if c.node != at {
			continue
		}
		for i := range c.shape {
			from, to := c.edges(i)
			off := max(c.y+i-c.middle(), c.middle()-c.y-i)
			if all = append(all, port{to + 1, c.y + i, right, off}); off > 0 { // its thread is there
				all = append(all, port{from - 1, c.y + i, left, 2 + off})
			}
		}
		from, to := c.edges(0)
		all = append(all, port{(from + to) / 2, c.y - 1, up, 1})
		if n.page == 0 || (c.y+c.high())%n.page > 0 { // else that is on the next page
			all = append(all, port{c.x + c.wide/2, c.y + c.high(), down, 4})
		}
	}
	return all
}

// brush draws a picture. With a cluster chosen only what that one is tied to has
// color and lines; the rest stays, faint.
type brush struct {
	*canvas
	*network
	chosen node
	near   map[node]bool   // the ends of the lines
	people map[string]bool // whose they are
}

func (b *brush) some() bool { return b.chosen != node{} }

func (n *network) draw(o *Overview, chosen node) []line {
	if !slices.ContainsFunc(n.clusters, func(x *cluster) bool { return x.node == chosen }) {
		chosen = node{}
	}
	b := &brush{newCanvas(n.wide, n.high, n.page), n, chosen, map[node]bool{chosen: true}, map[string]bool{chosen.person: true}}
	ties := o.ties(chosen)
	if most := n.wide / 10; !b.some() && len(ties) > most { // more lines at once say nothing
		ties, n.strongest = ties[:most], most
	}
	for _, t := range ties {
		b.near[t.a], b.near[t.b], b.people[t.a.person], b.people[t.b.person] = true, true, true, true
	}
	for i, x := range n.owners {
		b.person(x, i+1)
	}
	for _, u := range n.clusters {
		b.cluster(u)
	}
	begins := b.box(o)
	for i, t := range ties {
		if !b.join(n.ports(t.a), n.ports(t.b), pick(t.count < 10, heavy, double), say(pick(t.count < 10, soft, ink), ""), 1000+i) {
			n.lost++
		}
	}
	for _, s := range o.Sources {
		at, i := node{s.Person, s.Project}, slices.Index(n.channels, s.Channel)
		if (!b.some() || at == chosen) && !b.join(begins[i:i+1], n.ports(at), dotted, say(soft, ""), 500+i) {
			n.lost++
		}
	}
	for y := n.page - 1; n.page > 0 && y < n.high-1; y += n.page { // a line that goes on, on another page
		for x := range n.wide {
			if above, below := b.at(x, y), b.at(x, y+1); above.arms[down] > 0 && below.arms[up] > 0 {
				above.text, below.text = "▾", "▴"
			}
		}
	}
	out := []line{}
	for y := range n.high {
		out = append(out, b.row(y))
	}
	return out
}

// person draws a name, its bar and a thread to each cluster. The number is that of its lines.
func (b *brush) person(x *owner, number int) {
	for _, y := range x.heads {
		b.head(x, y, number)
	}
	for _, alive := range []bool{false, true} { // a thread to work that goes on now is lit
		for _, u := range x.clusters {
			if (u.live > 0) == alive && (!b.some() || u.node == b.chosen) {
				from, _ := u.edges(len(u.shape) / 2)
				look := piece{color: x.color, dim: !alive && !b.some()}
				b.straight(u.column, u.head+1, down, u.middle()-u.head-1, thin, look, number)
				b.straight(u.column, u.middle(), right, from-u.column, thin, look, number)
			}
		}
	}
}

func (b *brush) head(x *owner, y, number int) {
	far := b.some() && !b.people[x.ID]
	name, count := x.title()
	count = pick(y == x.y, count, ", more")
	look := pick(far, piece{color: soft, dim: true}, strong(x.color, ""))
	look.text = name
	b.write(x.x, y, look)
	b.write(x.x+textWidth(name), y, piece{text: count, color: soft, dim: far})
	look.text, look.bold = "", false // not every font has these in bold
	end := x.wide - behind - 2       // a line goes by between two bars and touches none
	b.straight(x.x, y+1, right, end, heavy, look, number)
	b.arm(x.x, y+1, left, heavy, look, number)
	b.arm(x.x+end, y+1, right, heavy, look, number)
	b.fill(x.x-1, y+1, end+3)
}

func (b *brush) cluster(u *cluster) {
	far := b.some() && !b.near[u.node]
	for i, row := range u.shape {
		from, to := u.edges(i)
		for x, r := range []rune(row) {
			b.write(from+x, u.y+i, piece{text: string(r), color: pick(far, soft, u.color), bold: r == '●', dim: far})
		}
		b.at(from-1, u.y+i).full, b.at(to+1, u.y+i).full = false, false // here a line may end
	}
	for i, s := range u.label {
		x, y := u.x+(u.wide-textWidth(s))/2, u.y+len(u.shape)+i
		b.write(x, y, piece{text: s, color: pick(far, soft, ink), bold: u.live > 0 && !far || u.node == b.chosen, dim: far})
		if u.node == b.chosen && i == 0 {
			b.write(x-2, y, strong(ink, "❯"))
		}
	}
}

// box has the channels, below everything. It says where the line of each begins.
func (b *brush) box(o *Overview) (begins []port) {
	if len(b.channels) == 0 || len(b.owners) == 0 {
		return make([]port, len(b.channels))
	}
	x, y, width := b.owners[0].x, b.below, 1
	for i, channel := range b.channels {
		name, count := channelName(channel), fmt.Sprint(" ", b.uses[i])
		used := !b.some() || slices.ContainsFunc(o.Sources, func(s Source) bool { return s.Channel == channel && (node{s.Person, s.Project}) == b.chosen })
		begins = append(begins, port{x + width + 1, y - 1, up, 0})
		b.write(x+width+1, y+1, piece{text: name, color: pick(used, ink, soft), bold: used, dim: !used})
		b.write(x+width+1+textWidth(name), y+1, piece{text: count, color: soft, dim: !used})
		width += textWidth(name+count) + 3
	}
	for _, s := range [][4]int{{x, y, right, width}, {x, y + 2, right, width}, {x, y, down, 2}, {x + width, y, down, 2}} {
		b.straight(s[0], s[1], s[2], s[3], thin, say(rule, ""), -1)
	}
	for i := range 3 {
		b.fill(x, y+i, width+1)
	}
	return begins
}

// drawn is the last picture, kept while nothing in it changes: the way of each
// line takes time to find, and a refresh mostly brings the same.
type drawn struct {
	of         string
	wide, high int
	chosen     node
	picture    *network
	lines      []line
}

const words = 4 // lines below the picture

// network is the second screen: people above, a cluster for each project they
// work on, and lines between those that wrote to each other.
func (v *View) network(p *page) {
	o, all := v.All, v.All.same()
	d := &v.net
	if d.picture == nil || d.of != all || d.wide != p.width || d.high != p.height {
		*d = drawn{of: all, wide: p.width, high: p.height, picture: o.arrange(p.width, p.height-words-1)}
	}
	if d.lines == nil || d.chosen != v.at.node {
		d.lines, d.chosen = d.picture.draw(o, v.at.node), v.at.node
	}
	p.lines, p.paged = slices.Clone(d.lines), d.picture.page > 0
	if len(d.picture.owners) == 0 {
		p.prose(ink, "Nobody worked on anything in the last 7 days.")
		p.prose(soft, "Hand work to your Agent and it shows here.")
		return
	}
	w := &page{width: p.width}
	if c := v.chosenCluster(); c != nil {
		p.show = [2]int{max(0, c.y-1), c.y + c.high() + 1}
		v.about(w, c)
	} else {
		v.aboutAll(w, d.picture.strongest)
	}
	p.foot = append([]line{nil}, append(w.lines, make([]line, words)...)[:words]...)
}

// same is all that the picture is made of, without what only grows older.
func (o *Overview) same() string {
	links := slices.Clone(o.Links)
	for i := range links {
		links[i].At = ""
	}
	return fmt.Sprintf("%+v %+v %+v %+v", o.People, o.Projects, links, o.Sources)
}

func (v *View) chosenCluster() *cluster {
	if v.net.picture != nil {
		for _, c := range v.net.picture.clusters {
			if c.node == v.at.node {
				return c
			}
		}
	}
	return nil
}

// walk goes to the next cluster on that side. It says if the key was for it.
func (v *View) walk(key string) bool {
	side, ok := map[string]int{"up": up, "k": up, "right": right, "l": right, "down": down, "j": down, "left": left, "h": left}[key]
	now := v.chosenCluster()
	switch {
	case key == "n":
		if v.at.node = (node{}); len(v.back) > 0 {
			v.key("esc")
		} else {
			v.at = spot{}
		}
	case key == "esc" && now != nil:
		v.at.node = node{}
		return true
	case key == "enter" && now == nil:
		ok = true
	case !ok || v.net.picture == nil:
		return key == "enter"
	}
	var next *cluster
	near := 0
	for _, c := range v.net.picture.clusters {
		if now == nil { // the first one in sight
			if next == nil || c.y < next.y && next.y+next.high() <= v.offset || c.y >= v.offset && c.y < next.y {
				next = c
			}
			continue
		}
		dx, dy := (2*c.x+c.wide-2*now.x-now.wide)/2, 2*(c.middle()-now.middle())
		along, aside := dx*way[side][0]+dy*way[side][1], max(dx*way[side][1], -dx*way[side][1])+max(dy*way[side][0], -dy*way[side][0])
		if far := along + 3*aside; along > 0 && c != now && (next == nil || far < near) {
			next, near = c, far
		}
	}
	if next != nil {
		v.at.node, v.follow = next.node, true
	}
	return true
}

// says is one end in words, in the color of the person.
func (v *View) says(e End) piece {
	for _, u := range v.All.People {
		if u.ID == e.Person {
			return say(crowd+color(max(0, u.Color)%people), clean(u.Name)+pick(e.Project != "", " on "+clean(e.Project), ""))
		}
	}
	return say(ink, "somebody")
}

func ago(at string) string { return clean(at) + pick(at == "just now" || at == "", "", " ago") }

// about says who wrote to whom, for the cluster that is chosen.
func (v *View) about(p *page, c *cluster) {
	title := line{strong(ink, "❯ "), v.says(End{c.person, c.project, ""})}
	title[1].bold = true
	if c.exact && c.dots > 0 {
		title = append(title, say(soft, "   "+pick(c.dots == 1, "1 run or session", fmt.Sprintf("%d runs and sessions", c.dots))))
	}
	if c.live > 0 {
		title = append(title, say(live, fmt.Sprintf("   ● %d working", c.live)))
	}
	type group struct {
		name string
		all  []line
	}
	wrote, heard, came := group{name: "wrote to    "}, group{name: "heard from  "}, group{name: "came from   "}
	for _, l := range v.All.Links {
		from, to := node{l.From.Person, l.From.Project}, node{l.To.Person, l.To.Project}
		count := say(soft, " "+plural(l.Count, "time")+", "+ago(l.At))
		switch c.node {
		case from:
			wrote.all = append(wrote.all, line{pick(to == from, say(ink, "its own workers"), v.says(l.To)), count})
		case to:
			heard.all = append(heard.all, line{v.says(l.From), count})
		}
	}
	p.add(title.cut(p.width)...)
	if v.All.Links == nil {
		p.add(say(soft, tooOld))
	} else if len(wrote.all)+len(heard.all) == 0 {
		p.add(say(soft, "Nobody wrote from here or to here in the last 7 days."))
	}
	for _, s := range v.All.Sources {
		if (node{s.Person, s.Project}) == c.node {
			came.all = append(came.all, line{say(ink, channelName(s.Channel)), say(soft, " "+plural(s.Count, "time"))})
		}
	}
	groups := slices.DeleteFunc([]group{wrote, heard, came}, func(g group) bool { return len(g.all) == 0 })
	for i, g := range groups { // the first gets the lines that nothing else needs
		p.few(g.name, g.all, max(1, words-len(p.lines)-(len(groups)-1-i)))
	}
}

const tooOld = "This server does not say yet who wrote to whom. Ask its owner to update it."

// few puts as many as fit in some lines, and says how many more there are.
func (p *page) few(name string, all []line, lines int) {
	l, size := line{say(soft, name)}, textWidth(name)
	for i, x := range all {
		last := lines == 1 && i < len(all)-1
		more := say(soft, fmt.Sprintf("   and %d more", len(all)-i))
		next := l.to(l.width()+pick(l.width() > size, 3, 0), x...)
		if l.width() > size && next.width()+pick(last, len(more.text), 0) > p.width {
			if lines == 1 {
				l = append(l, more)
				break
			}
			p.add(l...)
			lines--
			next = line{pad(size)}.to(size, x...)
		}
		l = next
	}
	p.add(l.cut(p.width)...)
}

// aboutAll says the same of the whole picture, and what its lines are.
func (v *View) aboutAll(p *page, drawn int) {
	count, most := 0, Link{}
	for _, l := range v.All.Links {
		if count += l.Count; l.Count > most.Count && (l.From.Person != l.To.Person || l.From.Project != l.To.Project) {
			most = l
		}
	}
	switch {
	case v.All.Links == nil:
		p.prose(ink, tooOld)
	case count == 0:
		p.prose(ink, "Nobody wrote to anybody in the last 7 days.")
	case most.Count == 0:
		p.prose(ink, plural(count, "message")+" in the last 7 days, all between workers of the same cluster.")
	default:
		l := line{say(ink, plural(count, "message")+" in the last 7 days")}
		if whole := append(slices.Clone(l), say(soft, ", most from "), v.says(most.From), say(soft, " to "), v.says(most.To)); whole.width() <= p.width {
			l = whole
		}
		p.add(l...)
	}
	p.prose(soft, pick(drawn > 0, fmt.Sprintf("The %d strongest lines are drawn. Choose a cluster to see all of its own.", drawn), ""))
	l := line{}
	for _, k := range []struct {
		is   bool
		sign piece
		text string
	}{{true, say(ink, "•"), "run or session"}, {true, strong(ink, "●"), "works now"}, {true, say(soft, "│"), "owner"}, {count > 0, say(soft, "┃"), "messages"},
		{count > 9, say(ink, "║"), "10 or more"}, {len(v.All.Sources) > 0, say(soft, "┊"), "channel"}} {
		if k.is {
			l = l.to(l.width()+pick(len(l) > 0, 2, 0), k.sign, say(soft, " "+k.text))
		}
	}
	p.add(l.cut(p.width)...)
}
