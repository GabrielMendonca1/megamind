package workview

import (
	"fmt"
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

func (p piece) same(o piece) bool { return p.color == o.color && p.bold == o.bold && p.dim == o.dim }

type line []piece

// A color is a role. docs/design/mm-work.md says what each is for.
type color int

const (
	ink   color = iota // the terminal's own
	soft               // what can wait
	rule               // what only separates
	live               // work that goes on now
	you                // what waits for the person, and nothing else
	good               // done, added
	bad                // failed, taken out
	code               // paths and commands
	crowd              // the first of the people
)

const people = 8

// palette has each role for a dark and for a light terminal.
var palette = [crowd + people][2]uint32{
	soft: {0x9AA1AC, 0x5C6370}, rule: {0x5F6672, 0x9097A3}, live: {0x6CB0FF, 0x1B63C6}, you: {0xFFB454, 0x955400},
	good: {0x74C991, 0x1C7443}, bad: {0xF27E7E, 0xB4232C}, code: {0x7FD1DC, 0x0B6675},
	crowd + 0: {0xA99BFF, 0x5F45C8}, crowd + 1: {0xF58FC0, 0xB02671}, crowd + 2: {0x4FD1B5, 0x08705F}, crowd + 3: {0xBDD65B, 0x55700A},
	crowd + 4: {0x82C4E8, 0x226C93}, crowd + 5: {0xDDB79C, 0x855A38}, crowd + 6: {0xE48BF0, 0x942BA8}, crowd + 7: {0xA9BACD, 0x49617B},
}

func say(c color, format string, a ...any) piece {
	if len(a) > 0 {
		format = fmt.Sprintf(format, a...)
	}
	return piece{text: format, color: c}
}

func strong(p piece) piece { p.bold = true; return p }

// wide are the ranges a terminal draws in two cells.
var wide = &unicode.RangeTable{
	R16: []unicode.Range16{{0x1100, 0x115F, 1}, {0x231A, 0x231B, 1}, {0x23E9, 0x23EC, 1}, {0x23F0, 0x23F3, 3}, {0x25FD, 0x25FE, 1}, {0x2614, 0x2615, 1}, {0x2648, 0x2653, 1}, {0x267F, 0x2693, 20}, {0x26A1, 0x26AA, 9},
		{0x26AB, 0x26BD, 18}, {0x26BE, 0x26C4, 6}, {0x26C5, 0x26CE, 9}, {0x26D4, 0x26EA, 22}, {0x26F2, 0x26F3, 1}, {0x26F5, 0x26FA, 5}, {0x26FD, 0x2705, 8}, {0x270A, 0x270B, 1}, {0x2728, 0x274C, 36}, {0x274E, 0x2753, 5},
		{0x2754, 0x2755, 1}, {0x2757, 0x2795, 62}, {0x2796, 0x2797, 1}, {0x27B0, 0x27BF, 15}, {0x2B1B, 0x2B1C, 1}, {0x2B50, 0x2B55, 5}, {0x2E80, 0x303E, 1}, {0x3041, 0x33FF, 1}, {0x3400, 0x4DBF, 1}, {0x4E00, 0x9FFF, 1}, {0xA000, 0xA4CF, 1}, {0xAC00, 0xD7A3, 1}, {0xF900, 0xFAFF, 1}, {0xFE30, 0xFE6F, 1}, {0xFF00, 0xFF60, 1}, {0xFFE0, 0xFFE6, 1}},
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

// Look is how the terminal shows it.
type Look struct {
	Colors, Light bool
}

func (l line) write(b *strings.Builder, look Look) {
	for _, p := range l {
		p.text = strings.ReplaceAll(p.text, "\n", " ") // a line stays one line
		codes := ""
		if p.bold {
			codes = ";1"
		}
		if p.color != ink {
			c, ground := palette[p.color][btoi(look.Light)], uint32(0x111111)
			if look.Light {
				ground = 0xFFFFFF
			}
			codes += ";38;2"
			for shift := 16; shift >= 0; shift -= 8 {
				x := c >> shift & 255
				if p.dim { // half way to the ground
					x = (x*6 + (ground>>shift&255)*4) / 10
				}
				codes += fmt.Sprintf(";%d", x)
			}
		}
		if codes == "" || !look.Colors || strings.TrimSpace(p.text) == "" {
			b.WriteString(p.text)
			continue
		}
		b.WriteString("\x1b[" + codes[1:] + "m" + p.text + "\x1b[0m")
	}
}
