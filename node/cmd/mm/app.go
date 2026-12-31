package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"megamind/node/internal/agentlogin"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/workview"
)

// runApp opens mm on the whole screen, at one page, until the person leaves. It says false where there is no terminal
// for it. Without a named company, what is wrong is for the pages to say.
func runApp(layout paths.Layout, slug string, to workview.Open, out io.Writer) (bool, error) {
	terminal, _ := out.(*os.File)
	if _, _, screen := termSize(terminal); !screen || !inputTerminal() {
		return false, nil
	}
	who, err := findPlace(layout, slug)
	if err != nil && slug != "" {
		return true, err
	}
	app := workview.NewApp(who.names(), who.at, who.pages(layout))
	app.Show(to)
	ground := os.Getenv("COLORFGBG") // until the terminal says it itself
	app.Look = workview.Look{Colors: os.Getenv("NO_COLOR") == "", Light: strings.HasSuffix(ground, ";15") || strings.HasSuffix(ground, ";7")}
	return true, appScreen(app, terminal, func() func() {
		now, err := findPlace(layout, slug)
		return func() {
			if (err == nil || err == errNoCompany) && !now.same(who) { // else mm is away for a moment
				who = now
				app.SetCompanies(who.names(), who.at, who.pages(layout))
			}
		}
	})
}

// workplace is who uses mm here, and in which companies: one without a name when there is none.
type workplace struct {
	account   string
	companies []engine.CompanyView
	at        int
}

func findPlace(layout paths.Layout, slug string) (workplace, error) {
	none := workplace{companies: []engine.CompanyView{{}}}
	c, companies, at, err := workCompanies(layout, slug)
	if err != nil {
		return none, err
	}
	a, err := newApprover(c, layout, companies[at])
	if err != nil {
		return none, workTrouble(err, "")
	}
	return workplace{a.account, companies, at}, nil
}

func (w workplace) names() (all []string) {
	for _, x := range w.companies {
		all = append(all, x.Slug)
	}
	return all
}

func (w workplace) same(o workplace) bool {
	return w.account == o.account && slices.EqualFunc(w.companies, o.companies, func(a, b engine.CompanyView) bool {
		return a.Slug == b.Slug && slices.Equal(a.Features, b.Features)
	})
}

// pages are those of one company, in the order of their numbers.
func (w workplace) pages(layout paths.Layout) func(int) (*workview.Company, []workview.Tab) {
	return func(i int) (*workview.Company, []workview.Tab) {
		company := w.companies[i]
		shared := newCompany(layout, w.account, company)
		wrong := func(context.Context) *workview.Wrong { return wrongHere(layout, company.Slug) }
		return shared, []workview.Tab{{Name: "Home", Page: workview.NewHome(shared, nearestLimit, wrong)}, {Name: "Work", Page: workview.NewWork(shared)}, {Name: "Hive", Page: workview.NewHive(shared)},
			quotaPage(layout, shared, company), accountsPage(layout), settingsPage(layout, w.account, shared, company)}
	}
}

// wrongHere is what mm doctor says of this computer, for a person who only wants to know what to do.
func wrongHere(layout paths.Layout, slug string) *workview.Wrong {
	in, err := readDoctorInput(layout)
	if err != nil {
		return nil // the page says that there is no answer
	}
	in.company = slug
	r, name := diagnose(in), slug
	if len(r.Companies) > 0 {
		name = r.Companies[0].Name
	}
	x := map[string]workview.Wrong{
		stateSignedOut:     {Trouble: workview.Trouble{What: "This computer is not signed in to Megamind.", Do: "Sign in under Accounts."}, Tab: "Accounts", Fix: "Sign in"},
		stateSigningIn:     {Trouble: workview.Trouble{What: "You began to sign in.", Do: "Finish it in the browser."}},
		stateDaemonStopped: {Trouble: workview.Trouble{What: "mm is not running on this computer.", Do: "Open the Megamind app, or run mm daemon."}},
		statePersonal:      {Trouble: workview.Trouble{What: "You are in no company yet.", Do: "Open the link of your invitation in the browser."}},
		stateNotMember:     {Trouble: workview.Trouble{What: "This account is not in " + name + " any more.", Do: "Ask its owner to invite you again."}},
		stateNotEnrolled:   {Trouble: workview.Trouble{What: "This computer is not connected to " + name + " yet.", Do: "mm does it by itself. Wait a moment."}},
		stateFailed:        {Trouble: workview.Trouble{What: "This computer cannot connect to " + name + ".", Do: "mm goes on trying. If it stays, ask its owner whether you are still a member."}},
	}[r.State]
	if x.What == "" {
		return nil
	}
	return &x
}

// limits keeps what the providers said of the AI accounts of this computer: asking takes long, and Home does not wait.
var limits struct {
	sync.Mutex
	asked time.Time
	near  *workview.Limit
}

func nearestLimit(context.Context) *workview.Limit {
	limits.Lock()
	defer limits.Unlock()
	if time.Since(limits.asked) > 5*time.Minute {
		limits.asked = time.Now()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			rows, _ := agentlogin.Quotas(ctx, "")
			limits.Lock()
			defer limits.Unlock()
			limits.near = nearest(rows)
		}()
	}
	return limits.near
}

func nearest(rows []agentlogin.Quota) (near *workview.Limit) {
	for _, r := range rows {
		for week, w := range map[bool]*agentlogin.Window{false: r.Session, true: r.Weekly} {
			if w != nil && (near == nil || w.Used > near.Used) {
				name := cmp.Or(map[string]string{"anthropic": "Claude", "openai-codex": "ChatGPT"}[r.Provider], r.Provider)
				if r.Name != "" {
					name += " · " + r.Name
				}
				near = &workview.Limit{Account: name, Week: week, Use: workview.Use{Used: w.Used, Resets: w.Resets}}
			}
		}
	}
	return near
}

// A screen of its own, no cursor, no line that goes on in the next one, the wheel, and the color of the ground, please.
const (
	enterScreen = "\x1b[?1049h\x1b[?2004h\x1b[?25l\x1b[?7l\x1b[?1000h\x1b[?1006h\x1b[2J\x1b]11;?\a"
	leaveScreen = "\x1b[?1006l\x1b[?1000l\x1b[?7h\x1b[?25h\x1b[?2004l\x1b[?1049l"
)

// appScreen is the one loop: it draws, reads keys and loads. place looks, beside it, whether the companies are others now.
func appScreen(app *workview.App, out *os.File, place func() func()) error {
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
	resized, last, wide, beats := termResized(), []string{}, 0, 0
	back := time.Time{} // from a login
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
			if beats, changed = beats+1, !still && app.Beat(); beats%20 == 0 {
				aside(place)
			}
		case key, ok := <-keys:
			if !ok {
				return nil
			}
			if time.Since(back) < 300*time.Millisecond { // the rest of what was pasted there presses nothing here
				back = time.Now()
				more <- struct{}{}
				continue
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
				back, wide = time.Now(), 0
				app.Ran(err)
				aside(place)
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
	r := keyReader{in: in}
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
	in      io.Reader
	buf     [1024]byte
	pending []byte
	done    bool
	paste   strings.Builder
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
			if b = b[len(key):]; name != "" {
				r.pending = b
				return name, true
			}
		}
		kept = copy(buf, b)
	}
}
