package workview

import (
	"regexp"
	"strings"
)

// apart is what stands out in a report: `code`, paths, names of files.
var apart = regexp.MustCompile("`[^`]+`|[~.]?(?:/[\\w.@+-]+){2,}/?|(?:[\\w.@+-]+/)+[\\w@+-]+\\.\\w{1,5}\\b|\\b[\\w-]+\\.(?:go|py|js|mjs|ts|tsx|css|html|md|json|yml|yaml|toml|sh|sql|txt)\\b")

var item = regexp.MustCompile(`^\s*([-*•]|\d{1,2}[.)])\s+`)

// report shows what a worker wrote: titles, lists and commands apart from the prose.
func (p *page) report(s string) {
	fenced := false
	for _, l := range strings.Split(clean(s), "\n") {
		l = strings.TrimRight(l, " ")
		text := strings.TrimLeft(l, " ")
		if strings.HasPrefix(text, "```") {
			fenced = !fenced
			continue
		}
		mark := item.FindStringSubmatch(l)
		switch {
		case fenced, strings.HasPrefix(text, "$ "), mark == nil && len(l)-len(text) > 1:
			p.hang(code, l, say(rule, "│ "), say(rule, "│ "))
		case mark != nil:
			sign := mark[1] + " "
			if len(mark[1]) == 1 || mark[1] == "•" {
				sign = "• "
			}
			p.marked(l[len(mark[0]):], sign)
		case strings.HasPrefix(l, "#"), strings.HasSuffix(l, ":") && len(l) < 60:
			p.add(strong(say(ink, "%s", cut(strings.TrimLeft(l, "# "), p.width))))
		default:
			p.marked(l, "")
		}
	}
}

// marked wraps a paragraph and gives its paths and commands their color.
func (p *page) marked(s, sign string) {
	first, at := say(soft, "%s", sign), 0
	runes, colors := []rune{}, []color{}
	put := func(s string, c color) {
		for _, r := range s {
			runes, colors = append(runes, r), append(colors, c)
		}
	}
	for _, m := range apart.FindAllStringIndex(s, -1) {
		put(s[at:m[0]], ink)
		put(strings.Trim(s[m[0]:m[1]], "`"), code)
		at = m[1]
	}
	put(s[at:], ink)
	at = 0
	for _, row := range wrap(string(runes), min(p.width, 100)-textWidth(sign)) {
		l := line{first}
		for _, r := range row {
			if n := len(l); n > 1 && l[n-1].color == colors[at] {
				l[n-1].text += string(r)
			} else {
				l = append(l, say(colors[at], "%s", string(r)))
			}
			at++
		}
		if at < len(runes) && runes[at] == ' ' { // the space where the line broke
			at++
		}
		p.add(l...)
		first = say(ink, "%s", strings.Repeat(" ", textWidth(sign)))
	}
}
