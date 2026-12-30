package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// chooser asks the person in the terminal, below what is there already. All its
// questions share one reader: a second one would take keys from the first.
type chooser struct {
	keys chan string
	out  io.Writer
	size func() (width, height int, ok bool)
	raw  func() (func(), error)
}

func newChooser(in io.Reader, terminal *os.File) *chooser {
	c := &chooser{keys: make(chan string), out: terminal, size: func() (int, int, bool) { return termSize(terminal) }, raw: termRaw}
	go readKeys(in, c.keys)
	return c
}

// pick lets the person choose with the arrows, or by typing part of a name. It
// is -1 when they go back.
func (c *chooser) pick(title string, names []string) (int, error) {
	at, _, err := c.ask(title, names)
	return at, err
}

// line lets the person type or paste a text, "" when they go back.
func (c *chooser) line(title string) (string, error) {
	_, text, err := c.ask(title, nil)
	return text, err
}

func (c *chooser) ask(title string, names []string) (int, string, error) {
	restore, err := c.raw()
	if err != nil {
		return -1, "", err
	}
	fmt.Fprint(c.out, "\x1b[?25l\x1b[?7l") // no cursor, and a long name is cut, not broken
	drawn := 0
	wipe := func() {
		if drawn > 0 {
			fmt.Fprintf(c.out, "\x1b[%dA", drawn)
		}
		fmt.Fprint(c.out, "\r\x1b[J")
	}
	defer func() { wipe(); fmt.Fprint(c.out, "\x1b[?7h\x1b[?25h"); restore() }()
	text, at, top := "", 0, 0
	for {
		found := []int{}
		for i, name := range names {
			if strings.Contains(strings.ToLower(name), strings.ToLower(strings.TrimSpace(text))) {
				found = append(found, i)
			}
		}
		_, height, _ := c.size()
		at = max(0, min(at, len(found)-1))
		room := max(1, min(height-5, 16))
		top = max(0, at-room+1, min(top, at, len(found)-room))
		lines := []string{"\x1b[1m" + printable(title) + "\x1b[0m"}
		if names == nil || text != "" {
			lines = append(lines, "  "+printable(text)+"▏")
		}
		for row := top; row < min(len(found), top+room); row++ {
			lines = append(lines, map[bool]string{true: "\x1b[1m❯ ", false: "  "}[row == at]+printable(names[found[row]])+"\x1b[0m")
		}
		help := "↑↓ choose   enter take it   type to find   esc back"
		if names == nil {
			help = "enter take it   esc back"
		} else if len(found) == 0 {
			lines = append(lines, "  Nothing here has that.")
		} else if len(found) > room {
			help = fmt.Sprintf("%d of %d   ", at+1, len(found)) + help
		}
		wipe()
		fmt.Fprint(c.out, strings.Join(append(lines, "\x1b[2m"+help+"\x1b[0m"), "\r\n")+"\r\n")
		drawn = len(lines) + 1

		key, open := <-c.keys
		switch {
		case !open || key == "quit":
			return -1, "", errLeft
		case key == "esc" && text != "" && names != nil:
			text = ""
		case key == "esc":
			return -1, "", nil
		case key == "enter" && names == nil:
			return -1, strings.TrimSpace(text), nil
		case key == "enter" && len(found) > 0:
			return found[at], "", nil
		case key == "up" || key == "wheelup":
			at--
		case key == "down" || key == "wheeldown":
			at++
		case key == "pageup":
			at -= room
		case key == "pagedown":
			at += room
		case key == "backspace":
			_, size := utf8.DecodeLastRuneInString(text)
			text = text[:len(text)-size]
		case key == "space":
			text += " "
		case utf8.RuneCountInString(key) == 1:
			text, at = text+key, 0
		}
	}
}

// printable: a name comes from outside, and must not move the cursor.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, text)
}
