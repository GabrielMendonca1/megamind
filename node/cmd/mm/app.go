package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/workview"
)

// runApp opens mm on the whole screen, at one page, until the person leaves. It says false where there is no terminal
// that can, or none is wanted.
func runApp(layout paths.Layout, c *api.Client, companies []engine.CompanyView, at int, to workview.Open, never bool, out io.Writer) (bool, error) {
	terminal, _ := out.(*os.File)
	if _, _, screen := termSize(terminal); never || !screen {
		return false, nil
	}
	names := []string{}
	for _, x := range companies {
		names = append(names, x.Slug)
	}
	pages := func(i int) (*workview.Company, []workview.Tab) { return appPages(layout, c, companies[i]) }
	if len(companies) == 0 { // what needs no company is there without one
		names = []string{"This computer"}
		pages = func(int) (*workview.Company, []workview.Tab) { return localPages(layout) }
	}
	app := workview.NewApp(names, at, pages)
	app.Show(to)
	ground := os.Getenv("COLORFGBG") // until the terminal says it itself
	app.Look = workview.Look{Colors: os.Getenv("NO_COLOR") == "", Light: strings.HasSuffix(ground, ";15") || strings.HasSuffix(ground, ";7")}
	restore, err := termRaw()
	if err != nil {
		return false, nil
	}
	restore()
	return true, appScreen(app, terminal)
}

// appPages are the pages of one company, in the order of their numbers.
func appPages(layout paths.Layout, c *api.Client, company engine.CompanyView) (*workview.Company, []workview.Tab) {
	shared := newCompany(layout, c, company)
	return shared, []workview.Tab{{Name: "Work", Page: workview.NewWork(shared)}, {Name: "Hive", Page: workview.NewHive(shared)},
		quotaPage(layout, shared), accountsPage(layout), settingsPage(layout, company, shared)}
}

// A screen of its own, no cursor, no line that goes on in the next one, the wheel, and the color of the ground, please.
const (
	enterScreen = "\x1b[?1049h\x1b[?2004h\x1b[?25l\x1b[?7l\x1b[?1000h\x1b[?1006h\x1b[2J\x1b]11;?\a"
	leaveScreen = "\x1b[?1006l\x1b[?1000l\x1b[?7h\x1b[?25h\x1b[?2004l\x1b[?1049l"
)

// appScreen is the one loop: it draws, reads keys and loads.
func appScreen(app *workview.App, out *os.File) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
	defer stop() // from here on, whatever ends it gives the terminal back
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt)
	defer signal.Stop(interrupted)
	restore, err := termRaw()
	if err != nil {
		return err
	}
	fmt.Fprint(out, enterScreen)
	leave := func() { fmt.Fprint(out, leaveScreen); restore() }
	defer func() { leave() }()

	answers, keys, more := make(chan func()), make(chan string), make(chan struct{})
	broken := func() { // a panic aside ends the program here, where the terminal is given back
		if r := recover(); r != nil {
			trace := debug.Stack()
			answers <- func() { panic(fmt.Sprintf("%v\n%s", r, trace)) }
		}
	}
	go func() { defer broken(); readKeys(os.Stdin, keys, more) }()
	aside := func(work func() func()) {
		if work != nil {
			go func() { defer broken(); answers <- work() }()
		}
	}
	still := !app.Look.Colors || os.Getenv("MM_NO_MOTION") != ""
	beat := time.NewTicker(250 * time.Millisecond)
	defer beat.Stop()
	resized, last, wide := termResized(), []string{}, 0
	for changed := true; ; {
		if app.Due() {
			aside(app.Load(ctx))
		}
		if w, h, ok := termSize(out); ok && (changed || w != wide || h != len(last)) { // a long diff costs time to draw
			b, lines := "", strings.Split(app.Draw(w, h), "\r\n")
			if len(lines) != len(last) || w != wide {
				last, wide, b = make([]string, len(lines)), w, "\x1b[2J"
			}
			for i, l := range lines { // only those that changed, at once, so that nobody sees half of it
				if l != last[i] {
					b += fmt.Sprintf("\x1b[%d;1H%s", i+1, l)
				}
			}
			if last = lines; b != "" {
				fmt.Fprint(out, "\x1b[?2026h"+b+"\x1b[?2026l")
			}
		}
		changed = true
		select {
		case <-ctx.Done():
			return nil
		case <-interrupted:
			return nil
		case <-resized: // at once, and also when it is back at the size it had
			wide = 0
		case take := <-answers:
			take()
		case <-beat.C:
			changed = !still && app.Beat()
		case key, ok := <-keys:
			if !ok {
				return nil
			}
			switch act := app.Key(key).(type) {
			case workview.Aside:
				aside(app.Do(ctx, act))
			case workview.InTerminal: // nobody reads keys now: that waits for more
				leave()
				one, done := signal.NotifyContext(ctx, os.Interrupt)
				err := act(one, os.Stdin, out)
				done()
				select {
				case <-interrupted:
				default:
				}
				if _, raw := termRaw(); raw != nil {
					leave = func() {}
					return raw
				}
				fmt.Fprint(out, enterScreen)
				wide = 0
				app.Ran(err)
			default:
				if act == workview.Quit {
					return nil
				} else if act == workview.Load {
					aside(app.Load(ctx))
				}
			}
			more <- struct{}{}
		}
	}
}

var keyNames = map[string]string{"\x1b": "esc", "\r": "enter", "\n": "enter", " ": "space", "\t": "tab", "\x03": "quit", "\x7f": "backspace", "\b": "backspace",
	"[A": "up", "[B": "down", "[C": "right", "[D": "left", "[5~": "pageup", "[6~": "pagedown", "[H": "home", "[F": "end", "[1~": "home", "[4~": "end", "[<64;": "wheelup", "[<65;": "wheeldown"}

var sequence = regexp.MustCompile(`^\x1b(?:\[M...|\[[0-?]*[ -/]*[@-~]|O.|\][^\a\x1b]*(?:\a|\x1b\\))`)

// readKeys names what the terminal sends. One read may bring several keys, and
// the last one may be cut: its rest comes with the next read. It reads on only when
// told: meanwhile a login may own the terminal.
func readKeys(in io.Reader, keys chan<- string, more <-chan struct{}) {
	defer close(keys)
	r := keyReader{in: in, bracketed: true}
	for {
		k, ok := r.next()
		if !ok {
			return
		}
		keys <- k
		<-more
	}
}

// Read only when asked. Between questions a child login owns the terminal.
type keyReader struct {
	in        io.Reader
	buf       [1024]byte
	pending   []byte
	done      bool
	bracketed bool
	paste     strings.Builder
}

func (r *keyReader) next() (string, bool) {
	buf, b, kept := r.buf[:], r.pending, 0
	for {
		if len(b) == 0 || kept != 0 {
			if r.done {
				return "", false
			}
			n, err := r.in.Read(buf[kept:])
			r.done, b = err != nil, buf[:kept+n]
		}
		for len(b) > 0 {
			key, name := string(sequence.Find(b)), ""
			if key == "" && b[0] == 0x1b && (len(b) > 1 && strings.IndexByte("[O]", b[1]) >= 0 || len(b) == cap(b)) && len(b) < len(buf)/2 && !r.done {
				break // cut
			}
			if !r.done && !utf8.FullRune(b) {
				break
			}
			if key == "" {
				r, size := utf8.DecodeRune(b)
				if key, name = string(b[:size]), keyNames[string(b[:size])]; name == "" && r != utf8.RuneError {
					name = key
				}
			} else if ground, ok := strings.CutPrefix(key, "\x1b]11;rgb:"); ok {
				name = map[bool]string{true: "light", false: "dark"}[len(ground) > 5 && ground[5] >= '8'] // its green says most
			} else {
				name = keyNames[strings.Replace(strings.SplitAfter(key, ";")[0][1:], "O", "[", 1)]
			}
			// A pasted message must not press keys, even after a newline.
			if r.bracketed {
				switch {
				case key == "\x1b[200~":
					r.paste.WriteString("paste:")
				case r.paste.Len() != 0 && key == "\x1b[201~":
					name = r.paste.String()
					r.paste.Reset()
				case r.paste.Len() != 0:
					r.paste.WriteString(key)
					name = ""
				}
			}
			if b = b[len(key):]; name != "" {
				r.pending = b
				return name, true
			}
		}
		kept = copy(buf, b)
	}
}
