package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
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

// workDoor is how mm work asks a company's server, and answers it for the person.
type workDoor struct {
	hive   func(context.Context, int, map[string]any) error
	get    func(ctx context.Context, company, task string) (json.RawMessage, error)
	decide func(ctx context.Context, company int, all workview.Overview, w workview.Approval, yes bool) error
}

// runWork shows who works on what. In a terminal it stays open and up to date;
// elsewhere it prints once.
func runWork(layout paths.Layout, args []string, out io.Writer) error {
	fs, task := flag.NewFlagSet("work", flag.ContinueOnError), ""
	fs.SetOutput(io.Discard)
	company, asJSON, network := fs.String("company", "", ""), fs.Bool("json", false, ""), fs.Bool("network", false, "")
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		task, args = args[0], args[1:]
	}
	if fs.Parse(args) != nil || fs.NArg() > 0 || *network && task != "" {
		return errors.New("usage: mm work [TASK | --network] [--company SLUG] [--json]")
	}
	c, companies, at, err := workCompanies(layout, *company)
	if err != nil {
		return err
	}
	view, door := newWork(layout, c, companies, at)
	if view.Open(task); *network {
		view.Key("n")
	}
	return showWork(view, door, *asJSON, out)
}

func showWork(view *workview.View, door workDoor, asJSON bool, out io.Writer) error {
	task := view.Task()
	terminal, _ := out.(*os.File)
	if !asJSON {
		if shown, err := workShown(view, door, terminal); shown {
			return err
		}
	}
	raw, err := door.get(context.Background(), view.Companies[view.Company], task)
	if err != nil {
		return err
	} else if asJSON {
		if door.hive != nil {
			var all struct{ Hive json.RawMessage }
			if err := json.Unmarshal(raw, &all); err != nil {
				return err
			}
			raw = all.Hive
		}
		return writeJSON(out, raw)
	} else if err := workTake(view, task, raw); err != nil {
		return err
	}
	_, err = io.WriteString(out, view.Print(100))
	return err
}

func newWork(layout paths.Layout, c *api.Client, companies []engine.CompanyView, at int) (*workview.View, workDoor) {
	view := &workview.View{Company: at, Signer: keyCode((&approver{layout: layout}).key())}
	for _, x := range companies {
		view.Companies = append(view.Companies, x.Slug)
	}
	get := func(ctx context.Context, slug, task string) (raw json.RawMessage, err error) {
		path := strings.TrimSuffix("/v1/companies/"+url.PathEscape(slug)+"/work?"+url.Values{"task": {task}}.Encode(), "?task=")
		err = c.Do(ctx, http.MethodGet, path, nil, &raw)
		var e *api.Error
		if err != nil && ctx.Err() == nil && (!errors.As(err, &e) || e.Status == http.StatusUnauthorized) { // mm may have started again, at another address
			if again, dialed := api.Dial(layout); dialed == nil {
				err = again.Do(ctx, http.MethodGet, path, nil, &raw)
			}
		}
		return raw, workTrouble(err, slug)
	}

	decide := func(ctx context.Context, company int, all workview.Overview, w workview.Approval, yes bool) error {
		again, err := api.Dial(layout) // mm may have started again
		if err != nil {
			return workTrouble(err, "")
		}
		a, err := newApprover(again, layout, companies[company])
		if err == nil {
			err = a.decide(ctx, all, w, yes)
		}
		return approveError(err)
	}
	return view, workDoor{get: get, decide: decide}
}

// workShown keeps the view on the screen until the person leaves, and says
// false where there is no terminal that can.
func workShown(view *workview.View, door workDoor, terminal *os.File) (bool, error) {
	if _, _, screen := termSize(terminal); !screen {
		return false, nil
	}
	ground := os.Getenv("COLORFGBG") // until the terminal says it itself
	view.Look = workview.Look{Colors: os.Getenv("NO_COLOR") == "", Light: strings.HasSuffix(ground, ";15") || strings.HasSuffix(ground, ";7")}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop() // from here on, whatever ends it gives the terminal back
	restore, err := termRaw()
	if err != nil {
		return false, nil
	}
	defer restore()
	return true, workScreen(ctx, view, terminal, door)
}

// workCompanies are the companies of this computer and the one meant: slug, or
// that of this folder, or the first.
func workCompanies(layout paths.Layout, slug string) (c *api.Client, out []engine.CompanyView, at int, err error) {
	if c, err = api.Dial(layout); err != nil {
		return nil, nil, 0, workTrouble(err, "")
	}
	var all []engine.CompanyView
	if err := c.Do(context.Background(), http.MethodGet, "/v1/companies", nil, &all); err != nil {
		return nil, nil, 0, workTrouble(err, "mm")
	}
	here, _ := os.Getwd()
	folder, found := "", slug == ""
	for _, x := range all {
		if !x.Enrolled {
			continue
		}
		out = append(out, x)
		if x.Slug == slug {
			at, found = len(out)-1, true
		}
		for _, dir := range x.Projects {
			if rel, err := filepath.Rel(dir, here); slug == "" && err == nil && filepath.IsLocal(rel) && len(dir) > len(folder) {
				folder, at = dir, len(out)-1
			}
		}
	}
	switch {
	case len(out) == 0:
		err = workview.Trouble{What: "This computer is in no company yet.", Do: "Run mm login."}
	case !found:
		err = fmt.Errorf("%s is not a company of this computer", slug)
	}
	return c, out, at, err
}

func workTake(v *workview.View, task string, raw []byte) error {
	all, one := new(workview.Overview), new(workview.Task) // new ones: what an answer leaves out is not what was there before
	if task != "" && json.Unmarshal(raw, one) == nil {
		v.One, v.OneAt = one, time.Now()
	} else if task == "" && json.Unmarshal(raw, all) == nil {
		v.All, v.AllAt = all, time.Now()
	} else {
		return workview.Trouble{What: "The server sent something this mm cannot read.", Do: "Run mm update."}
	}
	return nil
}

// workTrouble says in plain words what happened, and the one thing to do.
func workTrouble(err error, company string) error {
	e, server := &api.Error{}, "The server of "+company
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	answered := errors.As(err, &e)
	for _, t := range []struct {
		is       bool
		what, do string
	}{
		{errors.Is(err, context.DeadlineExceeded) || e.Code == "hub_unavailable", server + " does not answer.", "Check your network. mm work goes on trying."},
		{!answered, "mm is not running on this computer.", "Open the Megamind app or run mm daemon."},
		{e.Code == "unsupported_feature", server + " is too old to show the work.", "Ask its owner to update it."},
		{e.Code == "not_enrolled" || e.Status == 401 || e.Code == "sign_in_required", "You are not signed in to " + company + " any more.", "Run mm login."},
		{e.Code == "vault_unavailable", "mm cannot reach your login: the keychain is locked.", "Unlock this computer. mm work goes on trying."},
		{e.Status == 403, "You may not see this work in " + company + ".", "Ask its owner."},
		{e.Status == 404 && e.Code != "", "This task is not in " + company + ", or you may not see it.", "Go back and choose another one."},
		{e.Status == 404, "The mm that runs here is older than this one.", "Restart the Megamind app or mm daemon."},
		{true, server + " has a problem.", "Wait a moment: mm work goes on trying. If it stays, tell its owner."},
	} {
		if t.is {
			return workview.Trouble{What: t.what, Do: t.do}
		}
	}
	return err
}

func workScreen(ctx context.Context, view *workview.View, out *os.File, door workDoor) error {
	// A screen of its own, no cursor, no line that goes on in the next one, the wheel, and the color of the ground, please.
	fmt.Fprint(out, "\x1b[?1049h\x1b[?2004h\x1b[?25l\x1b[?7l\x1b[?1000h\x1b[?1006h\x1b[2J\x1b]11;?\a")
	defer fmt.Fprint(out, "\x1b[?1006l\x1b[?1000l\x1b[?7h\x1b[?25h\x1b[?2004l\x1b[?1049l")
	answers, keys, asking, cancel := make(chan func()), make(chan string), false, context.CancelFunc(func() {})
	defer func() { cancel() }()
	broken := func() { // a panic aside ends the program here, where the terminal is given back
		if r := recover(); r != nil {
			trace := debug.Stack()
			answers <- func() { panic(fmt.Sprintf("%v\n%s", r, trace)) }
		}
	}
	go func() { defer broken(); readKeys(os.Stdin, keys) }()
	load := func() { // the last question is the one that counts
		cancel()
		one, stop := context.WithTimeout(ctx, 15*time.Second)
		slug, id := view.Companies[view.Company], view.Task()
		asking, cancel = true, stop
		go func() {
			defer broken()
			raw, err := door.get(one, slug, id)
			answers <- func() {
				if slug != view.Companies[view.Company] || id != view.Task() || errors.Is(err, context.Canceled) {
					return
				}
				if asking, view.Err = false, err; err == nil {
					view.Err = workTake(view, id, raw)
				}
			}
		}()
	}
	still := !view.Look.Colors || os.Getenv("MM_NO_MOTION") != ""
	beat := time.NewTicker(250 * time.Millisecond)
	defer beat.Stop()
	load()
	resized, last, wide, beats := termResized(), []string{}, 0, 0
	for changed := true; ; {
		if w, h, ok := termSize(out); ok && (changed || w != wide || h != len(last)) { // a long diff costs time to draw
			b, lines := "", strings.Split(view.Draw(w, h), "\r\n")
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
		case <-resized: // at once, and also when it is back at the size it had
			wide = 0
		case take := <-answers:
			take()
		case <-beat.C:
			beats, changed = beats+1, !still && view.Beat()
			if beats%20 == 0 && !asking { // every 5 seconds. A slow server gets its time to answer
				load()
			}
		case key, ok := <-keys:
			if action := view.Key(key); !ok || action == workview.Quit {
				return nil
			} else if action == workview.Load {
				load()
			} else if action == workview.Correct || action == workview.Stop {
				company, body, said := view.Company, map[string]any{"stop": true}, "Hive stopped."
				if action == workview.Correct {
					body, said = map[string]any{"signal": view.Signal, "say": strings.TrimSpace(view.Draft)}, "Correction sent."
				}
				view.Said = "Sending…"
				go func() {
					defer broken()
					err := door.hive(ctx, company, body)
					answers <- func() {
						if view.Company != company {
							return
						}
						if err != nil {
							said = err.Error()
						}
						view.Said = said
						load()
					}
				}()
			} else if action == workview.Approve || action == workview.Decline { // exactly what is on the screen now
				company, all, w, yes := view.Company, *view.All, *view.Asked(), action == workview.Approve
				view.Deciding = true
				go func() {
					defer broken()
					err := door.decide(ctx, company, all, w, yes)
					answers <- func() {
						on := view.Asked()
						if view.Deciding = false; view.Company != company || on != nil && on.ID != w.ID {
							return // the person went on: the list says what came of it
						} else if err != nil {
							view.Said = err.Error()
							return
						}
						view.Said = map[bool]string{true: "✓ Approved. It runs once, now.", false: "Declined. It will not run."}[yes]
						view.Drop(w.ID)
						load()
					}
				}()
			}
		}
	}
}

var keyNames = map[string]string{"\x1b": "esc", "\r": "enter", "\n": "enter", " ": "space", "\t": "tab", "\x03": "quit", "\x7f": "backspace", "\b": "backspace",
	"[A": "up", "[B": "down", "[C": "right", "[D": "left", "[5~": "pageup", "[6~": "pagedown", "[H": "home", "[F": "end", "[1~": "home", "[4~": "end", "[<64;": "wheelup", "[<65;": "wheeldown"}

var sequence = regexp.MustCompile(`^\x1b(?:\[M...|\[[0-?]*[ -/]*[@-~]|O.|\][^\a\x1b]*(?:\a|\x1b\\))`)

// readKeys names what the terminal sends. One read may bring several keys, and
// the last one may be cut: its rest comes with the next read.
func readKeys(in io.Reader, keys chan<- string) {
	defer close(keys)
	r := keyReader{in: in, bracketed: true}
	for {
		k, ok := r.next()
		if !ok {
			return
		}
		keys <- k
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
