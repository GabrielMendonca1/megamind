package workview

import (
	"context"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Page is one page of mm, for one company: another company gets new pages. It embeds Frame. The App draws the row of the
// pages, the window, what went wrong and the footer, moves the chosen row and loads. It calls a page from one goroutine
// only; what is slow is a Work.
type Page interface {
	// Load says what to ask now, or nil. It takes from the page what the question needs before it returns.
	Load() Work
	// Draw writes the whole page; the window shows a part of it. Rows to choose come from p.list; p.foot stays below.
	Draw(p *page)
	// Key takes a key first. nil: it was not for this page, and the App may use it. The chosen row is Frame.on.
	Key(key string) Action
	// Typing is true while the page takes every key: a text, or a question to answer.
	Typing() bool
	// Footer has the keys of this page only that do something now, made with keys(width, …).
	Footer(width int) line
	frame() *Frame
}

// Work is slow and runs beside the App: it must not touch the page. What it returns does, back in the App, and also
// when an error came with it.
type Work func(ctx context.Context) (apply func(), err error)

// Frame is what the App keeps for each page.
type Frame struct {
	Every time.Duration // between two loads while it is open; 5 seconds when it is 0
	Help  string        // for ?: a line for each key of this page only: the key, a tab, what it does
	At    time.Time     // when what it shows came
	Err   error         // why there is nothing newer: best a Trouble
	Said  string        // what came of the last thing done here. The next key takes it away
	Busy  bool          // an Aside is on its way; the App takes no second one

	window
	asked  time.Time
	asking context.CancelFunc
	turn   int // of the last question
	again  bool
}

func (f *Frame) frame() *Frame { return f }

// Action is what a key does: Redraw, Load, Quit, Back, an Open, an InTerminal or an Aside. nil: nothing, the key was not used.
type Action any

type verb int

// Load asks now, without waiting for its time. Back goes to the page that sent the person here.
const Redraw, Load, Quit, Back verb = 0, 1, 2, 3

// Open goes to another page, and there to a place.
type Open struct {
	Tab string
	To  place
}

// InTerminal leaves the full screen for something that needs the terminal, as a login. ctx ends with ctrl-c. Then the page is
// back and loads again; an error shows below it.
type InTerminal func(ctx context.Context, in io.Reader, out io.Writer) error

// Aside is a slow change. Then the page loads again; an error shows below it.
type Aside struct {
	Saying string // meanwhile, as "Sending…"
	Do     Work
}

// Tab is a page and its name.
type Tab struct {
	Name string
	Page Page
}

// keys is a footer: pairs of a key and what it does. Those that do not fit are left out, and so is one without a key.
func keys(width int, pairs ...[2]string) (l line) {
	for _, k := range pairs {
		if next := append(l[:len(l):len(l)], say(ink, k[0]), say(soft, " "+k[1]), pad(2)); k[0] != "" && next.width()-2 <= width {
			l = next
		}
	}
	return l
}

// typed is a text after a key in a text field, and false when the key is none that writes.
func typed(text, key string) (string, bool) {
	if pasted, ok := strings.CutPrefix(key, "paste:"); ok {
		return text + strings.Join(strings.Fields(clean(pasted)), " "), true
	}
	switch r, size := utf8.DecodeRuneInString(key); {
	case key == "backspace":
		_, n := utf8.DecodeLastRuneInString(text)
		return text[:len(text)-n], true
	case key == "space":
		return text + " ", true
	case size == len(key) && unicode.IsPrint(r):
		return text + key, true
	}
	return text, false
}
