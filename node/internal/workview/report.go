package workview

import (
	"regexp"
	"slices"
	"strings"
)

// apart is what stands out in a text: `code`, commands, calls, paths and names of files.
var apart = regexp.MustCompile("`[^`]+`" +
	`|\b(?:python3?|node|go|git|npm|npx|pnpm|yarn|cargo|docker|pip3?|pytest|curl|bash|make)(?: (?:test|build|vet|run|install|log|diff|show|status|push|pull|fetch|merge|rebase|commit|checkout|add|exec)\b)?(?: -{1,2}[\w=.-]+(?: [\w./:=-]*\w)?)+` +
	`|\b(?:go|git|npm|pnpm|yarn|cargo|docker) (?:test|build|vet|log|diff|status|push|pull|fetch|rebase|commit|checkout|install)\b` +
	`|\b[\w.]+\(\)|\b\w+(?:\.\w+)+\([^()\s]*\)|\b[a-z]\w*\.[A-Z]\w+` +
	`|(?:[~.]|[\w.@+-]+)?(?:/[\w.@+-]*\w){2,}/?|(?:[\w.@+-]+/)+[\w@+-]+(?:\.[\w-]*\w)+|\b[\w-]+\.(?:go|py|js|mjs|ts|tsx|css|html|md|json|yml|yaml|toml|sh|sql|txt)\b`)

var (
	item  = regexp.MustCompile(`^\s*([-*•]|\d{1,2}[.)]|[A-Za-z]\)|\(\w\))\s+`)
	call  = regexp.MustCompile(`^(?:[\w.]+\(.*\)|(?:from|import) [\w.]+( import .*)?)$`) // a line that is only code
	label = regexp.MustCompile(`^[A-Z][\w' -]{2,26}:( |$)`)
	under = regexp.MustCompile(`^[\s|:-]+$`) // the line below the titles of a table
)

// report shows what a worker wrote: titles, lists, tables and commands apart from the prose.
func (p *page) report(s string) {
	fenced, lines, bar := false, strings.Split(clean(s), "\n"), say(rule, "│ ")
	for i := 0; i < len(lines); i++ {
		l := strings.TrimRight(lines[i], " ")
		text := strings.TrimLeft(l, " ")
		if strings.HasPrefix(text, "```") {
			fenced = !fenced
			continue
		}
		end := i
		for !fenced && end < len(lines) && strings.Contains(lines[end], "|") && !strings.Contains(lines[end], "||") {
			end++
		}
		mark := item.FindStringSubmatch(l)
		switch {
		case end > i+1:
			p.table(lines[i:end])
			i = end - 1
		case fenced, strings.HasPrefix(text, "$ "), call.MatchString(text), mark == nil && len(l)-len(text) > 1:
			p.hang(code, l, bar, bar)
		case mark != nil:
			sign := say(soft, "%s ", mark[1])
			if strings.Contains("-*•", mark[1]) {
				sign.text = "• "
			}
			p.marked(l[len(mark[0]):], sign, say(ink, "%s", strings.Repeat(" ", textWidth(sign.text))))
		case strings.HasPrefix(l, "#"), strings.HasSuffix(l, ":") && len(l) < 60:
			p.add(strong(say(ink, "%s", cut(strings.TrimLeft(l, "# "), p.width))))
		default:
			p.marked(l, piece{}, piece{})
		}
	}
}

// table puts the cells of lines with | in columns; the widest ones wrap.
func (p *page) table(lines []string) {
	if title := label.FindString(lines[0]); title != "" {
		p.add(strong(say(ink, "%s", title)))
		lines[0] = lines[0][len(title):]
	}
	rows, sizes, sum := [][]string{}, []int{}, 2
	for _, l := range lines {
		if under.MatchString(l) {
			continue
		}
		cells := strings.Split(strings.Trim(l, " |"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
			if i == len(sizes) {
				sizes = append(sizes, 0)
			}
			sizes[i] = max(sizes[i], textWidth(cells[i]))
		}
		rows = append(rows, cells)
	}
	for _, n := range sizes {
		sum += n + 2
	}
	for ; sum > p.width; sum-- {
		if widest := slices.Max(sizes); widest > 4 {
			sizes[slices.Index(sizes, widest)]--
		}
	}
	for n, cells := range rows {
		parts, deep := make([][]string, len(cells)), 1
		for i, x := range cells {
			parts[i] = wrap(x, sizes[i])
			deep = max(deep, len(parts[i]))
		}
		for y := range deep {
			l := line{say(rule, "│ ")}
			for i, x := range parts {
				x = append(x, make([]string, deep)...)
				c := say(ink, "%s%s", x[y], strings.Repeat(" ", max(0, sizes[i]+2-textWidth(x[y]))))
				if n == 0 {
					c.color = soft
				}
				l = append(l, c)
			}
			p.lines = append(p.lines, l.cut(p.width))
		}
	}
}

// marked wraps a text behind a first piece; its label, paths and commands stand out.
func (p *page) marked(s string, first, next piece) {
	for _, s := range strings.Split(clean(s), "\n") {
		runes, looks, at := []rune{}, []piece{}, 0
		put := func(s string, look piece) {
			for _, r := range s {
				runes, looks = append(runes, r), append(looks, look)
			}
		}
		if at = len(label.FindString(s)); at > 0 {
			put(s[:at], piece{bold: true})
		}
		for _, m := range apart.FindAllStringIndex(s, -1) {
			if m[0] >= at {
				put(s[at:m[0]], piece{})
				put(strings.Trim(s[m[0]:m[1]], "`"), piece{color: code})
				at = m[1]
			}
		}
		put(s[at:], piece{})
		at = 0
		for _, row := range wrap(string(runes), min(p.width, 100)-textWidth(first.text)) {
			l := line{first, piece{}}
			for _, r := range row {
				if n := len(l) - 1; l[n].same(looks[at]) {
					l[n].text += string(r)
				} else {
					looks[at].text = string(r)
					l = append(l, looks[at])
				}
				at++
			}
			if at < len(runes) && runes[at] == ' ' { // the space where the line broke
				at++
			}
			p.add(l...)
			first = next
		}
	}
}
