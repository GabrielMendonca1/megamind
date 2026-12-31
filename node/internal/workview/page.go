package workview

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// A line is made of pieces, so that it is measured and cut without looking at
// escape sequences. Text without a color has the terminal's own.
type piece struct {
	text      string
	color     color
	bold, dim bool
}

type line []piece

// A color is a role. docs/design/mm-work.md says what each is for.
type color int

// ink is the terminal's own, soft can wait, rule only separates, live is work that goes on now, you is what
// waits for the person and nothing else, good is done or added, bad is failed or taken out, code is for paths
// and commands, and crowd is the first of the people.
const ink, soft, rule, live, you, good, bad, code, crowd color = 0, 1, 2, 3, 4, 5, 6, 7, 8

const people = 8

// palette has each role for a dark and for a light terminal.
var palette = [crowd + people][2]uint32{
	soft: {0x9AA1AC, 0x5C6370}, rule: {0x5F6672, 0x9097A3}, live: {0x6CB0FF, 0x1B63C6}, you: {0xFFB454, 0x955400},
	good: {0x74C991, 0x1C7443}, bad: {0xF27E7E, 0xB4232C}, code: {0x7FD1DC, 0x0B6675},
	crowd + 0: {0xA99BFF, 0x5F45C8}, crowd + 1: {0xF58FC0, 0xB02671}, crowd + 2: {0x4FD1B5, 0x08705F}, crowd + 3: {0xBDD65B, 0x55700A},
	crowd + 4: {0x82C4E8, 0x226C93}, crowd + 5: {0xDDB79C, 0x855A38}, crowd + 6: {0xE48BF0, 0x942BA8}, crowd + 7: {0xA9BACD, 0x49617B},
}

func say(c color, s string) piece    { return piece{text: s, color: c} }
func strong(c color, s string) piece { return piece{text: s, color: c, bold: true} }
func pad(n int) piece                { return piece{text: strings.Repeat(" ", max(0, n))} }

func pick[T any](is bool, a, b T) T {
	if is {
		return a
	}
	return b
}

// cells is how many a terminal takes for it: most of East Asia and the emoji take two.
func cells(r rune) int {
	if r < 0x300 {
		return 1
	}
	wide := unicode.In(r, unicode.Han, unicode.Hangul, unicode.Hiragana, unicode.Katakana) || r >= 0x3000 && r < 0x3040 || r > 0xFF00 && r < 0xFF61 ||
		r >= 0x1F300 && r < 0x1FB00 && (r < 0x1F650 || r >= 0x1F680) || strings.ContainsRune("⌚⌛⏩⏪⏫⏬⏰⏳☔☕⚡⚪⚫⚽⛔⛪⛲⛳⛵⛺⛽✅✊✋✨❌❎❓❔❕❗➕➖➗➰⬛⬜⭐⭕", r)
	return pick(unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf), 0, pick(wide, 2, 1))
}

func (l line) width() (n int) {
	for _, p := range l {
		for _, r := range p.text {
			n += cells(r)
		}
	}
	return n
}

func textWidth(s string) int { return line{say(ink, s)}.width() }

// cut keeps what fits in n cells, with … when something is missing.
func (l line) cut(n int) line {
	if l.width() <= n {
		return l
	}
	at := 0
	for i, p := range l {
		for k, r := range p.text {
			if at += cells(r); at >= n {
				p.text = p.text[:k] + "…"
				return append(slices.Clone(l[:i]), p)
			}
		}
	}
	return l
}

func cut(s string, n int) string { return line{say(ink, s)}.cut(n)[0].text }

// to goes on at a cell further right.
func (l line) to(at int, more ...piece) line {
	return append(append(slices.Clone(l), pad(at-l.width())), more...)
}

// wrap breaks at spaces, and inside a word only when it is longer than a line.
func wrap(s string, n int) (out []string) {
	for s := range strings.SplitSeq(s, "\n") {
		start, space, used := 0, 0, 0
		for i, r := range s {
			if used += cells(r); used > n && i > start {
				end := pick(r != ' ' && space > start, space, i)
				out = append(out, s[start:end])
				start = pick(s[end] == ' ', end+1, end)
				used = pick(r == ' ', 0, textWidth(s[min(start, i):i])+cells(r))
			}
			space = pick(r == ' ', i, space)
		}
		out = append(out, s[start:])
	}
	return out
}

// clean takes out what could move the cursor or hide text: workers, customers
// and other people wrote this.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		return pick(r == '\t', ' ', pick(r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)), -1, r))
	}, s)
}

// Look is how the terminal shows it.
type Look struct{ Colors, Light bool }

func (l line) write(b *strings.Builder, look Look) {
	for _, p := range l {
		text, codes, c := strings.ReplaceAll(p.text, "\n", " "), pick(p.bold, ";1", pick(p.dim, ";2", "")), palette[p.color] // a line stays one line
		if rgb := pick(look.Light, c[1], c[0]); p.color != ink {
			codes += fmt.Sprintf(";38;2;%d;%d;%d", rgb>>16, rgb>>8&255, rgb&255)
		}
		if codes != "" && look.Colors && strings.TrimSpace(text) != "" {
			text = "\x1b[" + codes[1:] + "m" + text + "\x1b[0m"
		}
		b.WriteString(text)
	}
}

// page is the text of one place before it is cut to the window.
type page struct {
	width, height int
	pick, chosen  int
	lines         []line
	rows          []place
	at            []int    // the line of each row
	beat          int      // counts up while something may move
	moves         bool     // something could
	foot          []line   // stays below, whatever is in the window
	show          [2]int   // the first line and the one after the last of what the person chose
	paged         bool     // the window shows one page after the other
	trail         []string // where this is in the page, or nothing at its start
	said          bool     // the page shows Frame.Said itself
	esc           string   // what esc does here, when it is not to go back
}

func (p *page) add(l ...piece) { p.lines = append(p.lines, l) }

func (p *page) heading(s string) { p.add(); p.add(strong(ink, s)) }

// hang writes text behind a first piece and keeps its next lines under it.
func (p *page) hang(c color, s string, first, next piece) {
	for _, l := range wrap(clean(s), min(p.width, 100)-textWidth(first.text)) {
		p.add(first, say(c, l))
		first = next
	}
}

func (p *page) prose(c color, s string) { p.hang(c, s, piece{}, piece{}) }

type entry struct {
	to         place // what enter opens, if anything
	lead, dots line  // the thread that ends here or the sign of its state, and a dot for each run
	name       string
	live       bool
	facts      []piece // columns, the last ones go when there is no room
}

// list has a row for each entry, in columns. An entry without a name is a line of its own.
func (p *page) list(entries []entry) {
	name, dots, used, sizes := 0, 0, 0, [6]int{}
	for _, e := range entries {
		if e.name != "" {
			name, dots = max(name, textWidth(e.name)), max(dots, len(e.dots))
			used = max(used, e.lead.width()+pick(e.to != (place{}), 2, 0))
		}
		for i, f := range e.facts {
			sizes[i] = max(sizes[i], textWidth(f.text))
		}
	}
	// Where there are dots the name comes first: they show by themselves if work goes on. Elsewhere the first fact always has room.
	name = min(name, p.width-used-pick(dots > 0, 4, min(sizes[0], 12)+3))
	free := p.width - used - name
	dots = min(dots, max(1, pick(free < sizes[0]+7, free-3, min(free-sizes[0]-6, max(5, free-sizes[0]-sizes[1]-9)))))
	columns, room := 0, free-pick(dots > 0, dots+3, 0)
	for ; columns < len(sizes) && room >= pick(columns == 0, min(sizes[columns], 8), sizes[columns])+3; columns++ { // the first is cut when it is long, the others stay away
		sizes[columns] = min(sizes[columns], room-3)
		room -= sizes[columns] + 3
	}
	name = max(min(8, name), name+min(0, room))
	for _, e := range entries {
		l, at, chosen := e.lead.to(0), used+name+3, e.to != (place{}) && len(p.rows) == p.pick
		if e.to != (place{}) {
			p.chosen = pick(chosen, len(p.lines), p.chosen)
			p.rows, p.at = append(p.rows, e.to), append(p.at, len(p.lines))
			l = append(l, strong(ink, pick(chosen, "❯ ", "  ")))
		}
		l = append(l, piece{text: cut(e.name, name), bold: chosen}).to(at, e.dots[:min(len(e.dots), dots)]...)
		at += pick(dots > 0, dots+3, 0)
		for i, f := range e.facts[:min(len(e.facts), columns)] {
			l = l.to(at, line{f}.cut(sizes[i])...)
			at += sizes[i] + 3
		}
		p.add(l...)
	}
}

func plural(n int, what string) string { return fmt.Sprintf("%d %s%s", n, what, pick(n == 1, "", "s")) }

func dollars(x float64) string { return fmt.Sprintf("$%.2f", x) }

// stateMark is a sign and a color, so that the state reads without color too.
func stateMark(state string) piece {
	p, ok := map[string]piece{"done": say(good, "✓"), "failed": say(bad, "✗"), "cancelled": say(soft, "–"), "paused": say(soft, "–"),
		"waits for a person to approve": say(you, "◆")}[state]
	return pick(ok, p, say(live, "●"))
}

// person is somebody, or a version of a task, with a thread down to each thing
// they hold. It is lit while work goes on at its end, dashed when not.
type person struct {
	title piece
	holds []entry // what goes on now comes first
}

// graph has every person above and what they hold below, so that no thread ever
// crosses another one. With room it goes on in more columns.
func (p *page) graph(all []person) {
	need, longest, most := 1, 1, 1
	for _, x := range all {
		longest = max(longest, len(x.holds))
		for _, e := range x.holds {
			need = max(need, textWidth(e.name)+27)                                                                 // the thread, some dots and what goes on. In a wide window a long name may leave only dots
			most = pick(e.to == (place{}), max(1, (p.width+6)/(need+6), min(p.width/50, (p.width+6)/(need-9))), 1) // rows to choose from stay in one column
		}
	}
	longest = pick(len(all) == 1, (longest+most-1)/most, longest) // somebody alone goes on in the next column, two people would mix
	columns := [][]entry{}
	for height := pick(most == 1, 1<<30, longest+1); len(columns) == 0 || len(columns) > most; height++ {
		columns = [][]entry{nil}
		for _, x := range all {
			for k := 0; k == 0 || k < len(x.holds); k += longest {
				part, last := p.branches(x, k, min(k+longest, len(x.holds))), len(columns)-1
				if used := len(columns[last]); used > 0 && used+1+len(part) > height {
					columns, last = append(columns, nil), last+1
				} else if used > 0 {
					part = append([]entry{{}}, part...)
				}
				columns[last] = append(columns[last], part...)
			}
		}
	}
	top, whole := len(p.lines), p.width
	p.width = (p.width - 6*(len(columns)-1)) / len(columns)
	for i, entries := range columns {
		q := &page{width: p.width}
		if i == 0 {
			q = p
		}
		q.list(entries)
		for n := 0; i > 0 && n < len(q.lines); n++ {
			p.lines = append(p.lines, make([]line, pick(top+n == len(p.lines), 1, 0))...)
			p.lines[top+n] = p.lines[top+n].to(i*(p.width+6), q.lines[n]...)
		}
	}
	p.width = whole
}

// branches are the lines of a person, with the threads in front. A heavy stretch runs down the lit ones, beat by beat.
func (p *page) branches(x person, from, to int) []entry {
	out := []entry{{lead: line{x.title, say(soft, pick(from > 0, ", more", ""))}}}
	for k, e := range x.holds[from:to] {
		sign := pick(from+k == to-1, "╰", "├") + pick(e.live, "── ", "┄┄ ")
		if p.moves = p.moves || e.live; e.live && p.beat > 0 && p.beat%(to-from+6) == k {
			sign = strings.NewReplacer("├", "┣", "╰", "┗", "─", "━").Replace(sign)
		}
		e.lead = line{{text: sign, color: x.title.color, dim: !e.live}}
		out = append(out, e)
	}
	return out
}
