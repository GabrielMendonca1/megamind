package workview

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// App is mm on the whole screen: its pages, one of them open. It knows no terminal: cmd/mm gives it keys, draws what
// Draw returns and runs what is slow.
type App struct {
	Look      Look
	companies []string
	company   int
	pages     func(company int) (*Company, []Tab)
	shared    *Company
	tabs      []Tab
	at, from  int    // the open page, and the one that sent the person here
	help      *Frame // while the keys are on the screen
	beat      int
}

// NewApp opens the first page of a company.
func NewApp(companies []string, company int, pages func(company int) (*Company, []Tab)) *App {
	a := &App{companies: companies, company: company, pages: pages}
	a.shared, a.tabs = pages(company)
	return a
}

// SetCompanies is for a sign-in or another account while mm is open. The person stays on the page, and in the company if
// it is still there.
func (a *App) SetCompanies(companies []string, first int, pages func(company int) (*Company, []Tab)) {
	at := slices.Index(companies, a.companies[a.company])
	a.companies, a.company, a.pages = companies, pick(at >= 0, at, first), pages
	a.shared, a.tabs = pages(a.company)
}

// Show opens a page, at a place if it has any.
func (a *App) Show(o Open) {
	if i := slices.IndexFunc(a.tabs, func(t Tab) bool { return t.Name == o.Tab }); i >= 0 {
		a.from, a.at, a.help = a.at, i, nil
		if x, ok := a.tabs[i].Page.(interface{ visit(place) }); ok && o.To != (place{}) {
			x.visit(o.To)
		}
	}
}

func (a *App) open() (Page, *Frame) { p := a.tabs[a.at].Page; return p, p.frame() }

// Due says if it is time to load the open page.
func (a *App) Due() bool {
	_, f := a.open()
	return f.again || f.asking == nil && time.Since(f.asked) >= pick(f.Every == 0, 5*time.Second, f.Every)
}

// Load asks for the open page. What it returns runs beside the loop, and what that returns in it. The last question is
// the one that counts.
func (a *App) Load(ctx context.Context) func() func() {
	p, f := a.open()
	if f.asking != nil {
		f.asking()
	}
	f.again, f.asking, f.asked = false, nil, time.Now()
	work := p.Load()
	if work == nil {
		return nil
	}
	ctx, stop := context.WithTimeout(ctx, 15*time.Second)
	f.asking = stop
	return func() func() {
		apply, err := work(ctx)
		late := errors.Is(ctx.Err(), context.Canceled)
		stop()
		return func() {
			if late || ctx.Err() == nil {
				return
			}
			if f.asking = nil; apply != nil {
				apply()
			}
			if f.Err = err; err == nil {
				f.At = time.Now()
			}
		}
	}
}

// Do runs an Aside of the open page, as Load does.
func (a *App) Do(ctx context.Context, x Aside) func() func() {
	_, f := a.open()
	f.Busy, f.Said = true, x.Saying
	return func() func() {
		apply, err := x.Do(ctx)
		return func() {
			if f.Busy, f.Said = false, ""; apply != nil {
				apply()
			}
			if f.again = true; err != nil {
				f.Said = err.Error()
			}
		}
	}
}

// Ran says how an InTerminal of the open page ended.
func (a *App) Ran(err error) {
	if _, f := a.open(); true {
		f.again, f.Said = true, ""
		if err != nil {
			f.Said = err.Error()
		}
	}
}

// Beat moves what is alive one step on, for the next Draw, and says if there is anything: what is not up to date does not move.
func (a *App) Beat() bool {
	_, f := a.open()
	a.beat++
	return f.moves && f.Err == nil && a.help == nil
}

// Key takes one key: a letter, or up, down, left, right, enter, esc, space, tab, backspace, home, end, pageup, pagedown,
// wheelup, wheeldown, quit, and "paste:" with a text. "light" and "dark" say what the terminal is. The caller does what
// an Action is for, except Open and Back.
func (a *App) Key(key string) Action {
	if key == "light" || key == "dark" {
		a.Look.Light = key == "light"
		return Redraw
	} else if key == "quit" {
		return Quit
	}
	p, f := a.open()
	if a.help != nil {
		if key == "?" || key == "esc" || key == "left" {
			a.help = nil
			return Redraw
		} else if a.help.move(key) {
			return Redraw
		}
	} else {
		if !f.Busy {
			f.Said = ""
		}
		switch act := p.Key(key).(type) {
		case nil:
		case Open:
			a.Show(act)
			return Redraw
		case Aside, InTerminal:
			return pick[Action](f.Busy, Redraw, act)
		case verb:
			if act != Back {
				return act
			}
			a.at = a.from
			return Redraw
		}
		if f.move(key) || p.Typing() {
			return Redraw
		}
	}
	switch n := len(a.companies); {
	case len(key) == 1 && key[0] > '0' && int(key[0]-'0') <= len(a.tabs):
		a.Show(Open{Tab: a.tabs[key[0]-'1'].Name})
		a.from = 0
	case key == "tab" && n > 1:
		a.company = (a.company + 1) % n
		a.from, a.help = 0, nil
		a.shared, a.tabs = a.pages(a.company)
	case key == "?":
		a.help = &Frame{}
	case key == "q":
		return Quit
	case key == "esc":
		a.at, a.from = a.from, 0
	}
	return Redraw
}

func (a *App) keys(p *page) {
	_, f := a.open()
	p.trail = []string{"Keys"}
	all := "↑ ↓ j k\tchoose, or read on\nenter →\topen\nesc ←\tback\nspace\ta page on\ng G\tthe start, the end\n" + f.Help +
		pick(len(a.tabs) > 1, fmt.Sprintf("1 – %d\tthe pages\n", len(a.tabs)), "") + pick(len(a.companies) > 1, "tab\tthe next company\n", "") + "q\tleave"
	for l := range strings.SplitSeq(all, "\n") {
		key, does, _ := strings.Cut(l, "\t")
		p.hang(ink, does, strong(ink, key+pad(10-textWidth(key)).text), pad(10))
	}
	p.add()
	p.prose(soft, "● works now  ○ • before  ◆ waits for you\n✓ done  ✗ failed  – stopped\n\nTo mark text with the mouse, hold alt or shift.")
}

// row has the pages. In a small window only the open one has its name.
func (a *App) row(width int) line {
	l, right := line{}, line{}
	if len(a.tabs) > 1 {
		if width >= 72 {
			l = append(l, strong(ink, "mm  "))
		}
		for i, t := range a.tabs {
			name := fmt.Sprint(i+1) + pick(i == a.at || width >= 72, " "+t.Name, "")
			if i != a.at {
				l = append(l, say(soft, " "+name+" "))
			} else if a.Look.Colors {
				l = append(l, strong(live, " "+name+" "))
			} else {
				l = append(l, strong(ink, "["+name+"]"))
			}
		}
	}
	all, name := a.shared.All, a.companies[a.company]
	if all != nil {
		name = cmp.Or(all.Company, name)
		if n, waits := all.waits(); n > 0 { // in sight on every page
			waits.text = pick(l.width()+textWidth(waits.text+name)+6 <= width, waits.text, fmt.Sprintf("◆ %d", n))
			right = line{waits, pad(3)}
		}
	}
	right = append(right, strong(ink, clean(name))).cut(max(12, width-l.width()-2))
	return l.cut(width-right.width()-2).to(width-right.width(), right...)
}

// trouble stands above everything while there is nothing newer, with the age of what is below.
func (f *Frame) trouble(width int) []line {
	if f.Err == nil {
		return nil
	}
	p, t := &page{width: width}, Trouble{What: f.Err.Error()}
	errors.As(f.Err, &t)
	p.hang(ink, t.What, strong(bad, "✗ "), pad(2))
	p.hang(ink, t.Do, pad(2), pad(2))
	if d := time.Since(f.At); !f.At.IsZero() {
		age := pick(d < 2*time.Hour, plural(int(d.Minutes()), "minute"), plural(int(d.Hours()), "hour"))
		p.add(strong(ink, "  What you see is "+pick(d < time.Minute, "less than a minute", age)+" old."))
	}
	p.add()
	return p.lines
}

// Draw is a screen of exactly height lines, each as wide as the window.
func (a *App) Draw(width, height int) string {
	inner, small := max(20, width-2), height < 20
	x, f := a.open()
	draw := x.Draw
	if a.help != nil {
		f, draw = a.help, a.keys
	}
	head := append([]line{a.row(inner), nil}, f.trouble(inner)...)
	where, p := line(nil), (*page)(nil)
	again := func() {
		p = &page{width: inner, height: f.height, pick: f.pick, beat: pick(f.Err == nil, a.beat, 0)}
		draw(p)
	}
	// The path is known only once the page is drawn, and the page has to know its height.
	f.height = max(1, height-len(head)-pick(small, 1, 2)-f.path)
	if again(); (len(p.trail) > 0) != (f.path > 0) {
		f.path = pick(len(p.trail) > 0, pick(small, 1, 2), 0)
		f.height = max(1, height-len(head)-pick(small, 1, 2)-f.path)
		again()
	}
	if last := len(p.trail) - 1; last >= 0 {
		for _, name := range p.trail[:last] {
			where = append(where, say(soft, cut(clean(name), max(12, inner/5))+" › "))
		}
		where = append(where, strong(ink, clean(p.trail[last])))
		head = append(head, append([]line{where}, make([]line, f.path-1)...)...)
	}
	if f.Said != "" && !p.said {
		p.foot = append(p.foot, nil)
		q := &page{width: inner}
		q.prose(ink, f.Said)
		p.foot = append(p.foot, q.lines...)
	}
	f.height = max(1, f.height-len(p.foot))
	f.show(p, func(row int) *page { f.pick = row; foot := p.foot; again(); p.foot = foot; return p })

	screen := append(head, append(p.lines, make([]line, f.height)...)[f.offset:f.offset+f.height]...)
	screen = append(screen, p.foot...)
	screen = screen[:min(len(screen), max(height-pick(small, 1, 2), 0))]
	if !small {
		screen = append(screen, nil)
	}
	var b strings.Builder
	for i, l := range append(screen, a.footer(p, x, f, inner)) {
		b.WriteString(pick(i > 0, "\r\n", ""))
		append(line{pad(1)}, l.cut(inner).to(inner+1)...).write(&b, a.Look)
	}
	return b.String()
}

// footer has the keys that do something here. In a small window ? tells the others.
func (a *App) footer(p *page, x Page, f *Frame, width int) line {
	if a.help == nil && x.Typing() {
		return x.Footer(width)
	}
	more := ""
	if p.paged {
		more = fmt.Sprintf("page %d of %d", f.offset/f.height+1, len(p.lines)/f.height)
	} else if f.below > 0 {
		more = fmt.Sprintf("↓ %d more", f.below)
	}
	room, own := width-textWidth(more)-2, line{}
	const least = len("? keys") + 2
	if a.help == nil {
		own = x.Footer(room - least)
	}
	first := keys(room-least-own.width(), [2]string{pick(width >= 72 && (len(p.rows) > 0 || f.below > 0 || f.offset > 0) && !p.paged, "↑↓", ""), pick(len(p.rows) > 0, "choose", "scroll")})
	l := append(first, own...)
	back := p.esc != "" || len(p.trail) > 0 || a.at > 0
	l = append(l, keys(room-l.width(), [2]string{pick(a.help == nil, "?", ""), "keys"}, [2]string{pick(back, "esc", ""), cmp.Or(p.esc, "back")}, [2]string{pick(len(a.companies) > 1, "tab", ""), "company"}, [2]string{"q", "leave"})...)
	return l.cut(width-textWidth(more)).to(width-textWidth(more), say(soft, more))
}

// window is where the person is in a page. A refresh may move the chosen row.
type window struct {
	rows                   []place
	pick                   int
	on                     place // the chosen row, or none
	offset, height, chosen int   // the first line in the window, how many it has, the one of the chosen row
	path, below            int   // the lines of the path above, and those of the page below the window
	follow, pull           bool  // the window goes to the row the person chose, or the row comes along with the window
	paged, moves           bool
}

// move takes the keys that read on and choose, and says if it was one.
func (w *window) move(key string) bool {
	if n, ok := map[string]int{"pageup": 2 - w.height, "pagedown": w.height - 2, "space": w.height - 2, "wheelup": -3, "wheeldown": 3, "home": -1 << 30, "g": -1 << 30, "end": 1 << 30, "G": 1 << 30}[key]; ok {
		if w.paged && n*n < 1<<40 { // it turns pages
			n = pick(n > 0, w.height, -w.height)
		}
		if w.offset, w.follow, w.pull = max(0, w.offset+n), false, true; n*n > 1<<40 {
			w.choose(pick(n > 0, len(w.rows)-1, 0))
		}
		return true
	}
	switch key {
	case "up", "k":
		w.step(-1)
	case "down", "j":
		w.step(1)
	default:
		return false
	}
	return true
}

func (w *window) choose(row int) {
	if row >= 0 && row < len(w.rows) {
		w.pick, w.on = row, w.rows[row]
	}
}

// step goes to the next row, and on through the text when there is none.
func (w *window) step(n int) {
	last, below := len(w.rows)-1, w.chosen >= w.offset+w.height
	w.follow = last >= 0 && (n < 0 && w.pick > 0 && w.chosen >= w.offset || n > 0 && (below || w.pick < last))
	if !w.follow {
		w.offset += n
	} else if n < 0 || !below { // else show it first
		w.choose(w.pick + n)
	}
}

// show finds the chosen row wherever it is now, and what part of the page is in the window. again draws it with another row.
func (w *window) show(p *page, again func(row int) *page) {
	choose := func(row int) {
		if len(p.rows) > 0 && row != w.pick {
			p = again(row)
		}
	}
	row := slices.Index(p.rows, w.on)
	choose(pick(row >= 0, row, min(w.pick, len(p.rows)-1)))
	if w.follow && len(p.rows) > 0 {
		w.offset = pick(w.pick == 0 && p.chosen < w.height, 0, max(p.chosen-w.height+2, min(w.offset, p.chosen-1)))
	}
	if from, to := p.show[0], p.show[1]; w.follow && to > 0 {
		w.offset = pick(p.paged, from, pick(to <= w.height, 0, max(to-w.height, min(w.offset, from))))
	}
	if w.offset = max(0, min(w.offset, len(p.lines)-w.height)); p.paged {
		w.offset -= w.offset % w.height
	}
	w.below = len(p.lines) - w.offset - w.height
	in := func(at int) bool { return at >= w.offset && at < w.offset+w.height }
	if first := slices.IndexFunc(p.at, in); w.pull && first >= 0 && !in(p.chosen) {
		choose(first)
	}
	w.rows, w.chosen, w.pull, w.moves, w.paged, w.on = p.rows, p.chosen, false, p.moves, p.paged, place{}
	w.choose(w.pick)
}
