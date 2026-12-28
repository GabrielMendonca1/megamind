package workview

import (
	"fmt"
	"strings"
	"unicode"
)

// A line is made of pieces, so that it is measured and cut without looking at
// escape sequences. Text without a color has the terminal's own.
type piece struct {
	text  string
	color color
	bold  bool
}

type line []piece

type color uint32 // 0xRRGGBB, or one of these

const (
	plain color = 1<<24 + iota
	muted
)

const (
	red    color = 0xD65F5F
	green  color = 0x3FB5A5
	blue   color = 0x5B8DEF
	orange color = 0xE8932E
)

func say(c color, format string, a ...any) piece {
	if len(a) > 0 {
		format = fmt.Sprintf(format, a...)
	}
	return piece{text: format, color: c}
}

func strong(p piece) piece { p.bold = true; return p }

// wide are the ranges a terminal draws in two cells.
var wide = &unicode.RangeTable{
	R16: []unicode.Range16{{0x1100, 0x115F, 1}, {0x2E80, 0x303E, 1}, {0x3041, 0x33FF, 1}, {0x3400, 0x4DBF, 1}, {0x4E00, 0x9FFF, 1}, {0xA000, 0xA4CF, 1}, {0xAC00, 0xD7A3, 1}, {0xF900, 0xFAFF, 1}, {0xFE30, 0xFE6F, 1}, {0xFF00, 0xFF60, 1}, {0xFFE0, 0xFFE6, 1}},
	R32: []unicode.Range32{{0x1F300, 0x1F64F, 1}, {0x1F680, 0x1F6FF, 1}, {0x1F900, 0x1FAFF, 1}, {0x20000, 0x3FFFD, 1}},
}

func cells(r rune) int {
	switch {
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case unicode.Is(wide, r):
		return 2
	}
	return 1
}

func textWidth(s string) (n int) {
	for _, r := range s {
		n += cells(r)
	}
	return n
}

func (l line) width() (n int) {
	for _, p := range l {
		n += textWidth(p.text)
	}
	return n
}

// cut keeps what fits in n cells, with … when something is missing.
func cut(s string, n int) string {
	if textWidth(s) <= n {
		return s
	}
	var b strings.Builder
	at := 0
	for _, r := range s {
		if at += cells(r); at > n-1 {
			break
		}
		b.WriteRune(r)
	}
	if n < 1 {
		return ""
	}
	return b.String() + "…"
}

func (l line) cut(n int) line {
	if l.width() <= n {
		return l
	}
	var out line
	for _, p := range l {
		w := textWidth(p.text)
		if w >= n { // the cut is here, or right after
			p.text = cut(p.text+" ", n)
			return append(out, p)
		}
		out, n = append(out, p), n-w
	}
	return out
}

// wrap breaks at spaces, and inside a word only when it is longer than a line.
func wrap(s string, n int) (out []string) {
	n = max(n, 1)
	for _, paragraph := range strings.Split(s, "\n") {
		row, used, space := []rune{}, 0, -1
		for _, r := range paragraph {
			if used+cells(r) > n {
				rest := []rune{}
				if r != ' ' && space > 0 {
					rest = append(rest, row[space+1:]...)
					row = row[:space]
				}
				out = append(out, string(row))
				row, used, space = rest, textWidth(string(rest)), -1
				if r == ' ' {
					continue
				}
			}
			if r == ' ' {
				space = len(row)
			}
			row, used = append(row, r), used+cells(r)
		}
		out = append(out, string(row))
	}
	return out
}

// clean takes out what could move the cursor or hide text: workers, customers
// and other people wrote this.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
}

func (l line) write(b *strings.Builder, colors bool) {
	for _, p := range l {
		codes := ""
		if p.bold {
			codes = ";1"
		}
		switch {
		case p.color == muted:
			codes += ";2"
		case p.color < plain && colors:
			codes += fmt.Sprintf(";38;2;%d;%d;%d", p.color>>16, p.color>>8&255, p.color&255)
		}
		if codes == "" || !colors {
			b.WriteString(p.text)
			continue
		}
		b.WriteString("\x1b[" + codes[1:] + "m" + p.text + "\x1b[0m")
	}
}
