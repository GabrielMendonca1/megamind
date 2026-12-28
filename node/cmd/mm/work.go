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

const (
	workUsage = "usage: mm work [TASK] [--company SLUG] [--json]"
	workEvery = 5 * time.Second
	workBeat  = 150 * time.Millisecond
)

// runWork shows who works on what. In a terminal it stays open and up to date;
// elsewhere it prints once.
func runWork(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("work", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	company := fs.String("company", "", "")
	asJSON := fs.Bool("json", false, "")
	task := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		task, args = args[0], args[1:]
	}
	if fs.Parse(args) != nil || fs.NArg() > 0 {
		return errors.New(workUsage)
	}
	c, err := api.Dial(layout)
	if err != nil {
		return workTrouble(err, "")
	}
	var companies []engine.CompanyView
	if err := c.Do(context.Background(), http.MethodGet, "/v1/companies", nil, &companies); err != nil {
		return workTrouble(err, "mm")
	}
	view, folder := &workview.View{}, ""
	here, _ := os.Getwd()
	for _, x := range companies {
		if !x.Enrolled {
			continue
		}
		view.Companies = append(view.Companies, x.Slug)
		for _, dir := range x.Projects { // the company of this folder comes first
			if rel, err := filepath.Rel(dir, here); *company == "" && err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && len(dir) > len(folder) {
				folder, view.Company = dir, len(view.Companies)-1
			}
		}
		if x.Slug == *company {
			view.Company = len(view.Companies) - 1
		}
	}
	if len(view.Companies) == 0 {
		return workview.Trouble{What: "This computer is in no company yet.", Do: "Run mm login."}
	}
	if *company != "" && view.Companies[view.Company] != *company {
		return fmt.Errorf("%s is not a company of this computer", *company)
	}
	get := func(ctx context.Context, slug, task string) (raw json.RawMessage, err error) {
		path := "/v1/companies/" + url.PathEscape(slug) + "/work"
		if task != "" {
			path += "?" + url.Values{"task": {task}}.Encode()
		}
		err = c.Do(ctx, http.MethodGet, path, nil, &raw)
		var e *api.Error
		if err != nil && ctx.Err() == nil && (!errors.As(err, &e) || e.Status == http.StatusUnauthorized) { // mm may have started again, at another address
			if again, dialed := api.Dial(layout); dialed == nil {
				err = again.Do(ctx, http.MethodGet, path, nil, &raw)
			}
		}
		return raw, workTrouble(err, slug)
	}

	terminal, isFile := out.(*os.File)
	screen := false
	if isFile {
		_, _, screen = termSize(terminal)
	}
	if ground := os.Getenv("COLORFGBG"); strings.HasSuffix(ground, ";15") || strings.HasSuffix(ground, ";7") {
		view.Look.Light = true // until the terminal says it itself
	}
	view.Look.Colors = screen && os.Getenv("NO_COLOR") == ""
	if screen && !*asJSON {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop() // from here on, whatever ends it gives the terminal back
		if restore, err := termRaw(); err == nil {
			defer restore()
			return workScreen(ctx, view, task, terminal, get)
		}
	}
	raw, err := get(context.Background(), view.Companies[view.Company], task)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(out, raw)
	}
	if err := workTake(view, task, raw); err != nil {
		return err
	}
	view.Open(task)
	_, err = io.WriteString(out, view.Print(100))
	return err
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
	var e *api.Error
	server := "The server of " + company
	switch {
	case err == nil, errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &e) && e.Code == "hub_unavailable":
		return workview.Trouble{What: server + " does not answer.", Do: "Check your network. mm work goes on trying."}
	case e == nil:
		return workview.Trouble{What: "mm is not running on this computer.", Do: "Open the Megamind app or run mm daemon."}
	case e.Code == "unsupported_feature":
		return workview.Trouble{What: server + " is too old to show the work.", Do: "Ask its owner to update it."}
	case e.Code == "not_enrolled", e.Status == http.StatusUnauthorized, e.Code == "sign_in_required":
		return workview.Trouble{What: "You are not signed in to " + company + " any more.", Do: "Run mm login."}
	case e.Code == "vault_unavailable":
		return workview.Trouble{What: "mm cannot reach your login: the keychain is locked.", Do: "Unlock this computer. mm work goes on trying."}
	case e.Status == http.StatusForbidden:
		return workview.Trouble{What: "You may not see this work in " + company + ".", Do: "Ask its owner."}
	case e.Status == http.StatusNotFound && e.Code != "":
		return workview.Trouble{What: "This task is not in " + company + ", or you may not see it.", Do: "Go back and choose another one."}
	case e.Status == http.StatusNotFound:
		return workview.Trouble{What: "The mm that runs here is older than this one.", Do: "Restart the Megamind app or mm daemon."}
	}
	return workview.Trouble{What: server + " has a problem.", Do: "Wait a moment: mm work goes on trying. If it stays, tell its owner."}
}

func workScreen(ctx context.Context, v *workview.View, task string, out *os.File, get func(context.Context, string, string) (json.RawMessage, error)) error {
	// A screen of its own, no cursor, no line that goes on in the next one, the wheel, and the color of the ground, please.
	fmt.Fprint(out, "\x1b[?1049h\x1b[?25l\x1b[?7l\x1b[?1000h\x1b[?1006h\x1b[2J\x1b]11;?\a")
	defer fmt.Fprint(out, "\x1b[?1006l\x1b[?1000l\x1b[?7h\x1b[?25h\x1b[?1049l")
	broken := make(chan any, 1)
	aside := func(do func()) { // a panic there ends the program here, where the terminal is given back
		go func() {
			defer func() {
				if r := recover(); r != nil {
					broken <- fmt.Sprintf("%v\n%s", r, debug.Stack())
				}
			}()
			do()
		}()
	}

	type answer struct {
		company, task string
		raw           json.RawMessage
		err           error
	}
	answers, keys := make(chan answer, 1), make(chan string)
	aside(func() { readKeys(os.Stdin, keys) })
	view, asking, cancel := v, false, context.CancelFunc(func() {})
	defer func() { cancel() }()
	load := func() { // the last question is the one that counts
		asking = true
		cancel()
		var one context.Context
		one, cancel = context.WithTimeout(ctx, 15*time.Second)
		slug, id := view.Companies[view.Company], view.Task()
		aside(func() {
			raw, err := get(one, slug, id)
			select {
			case answers <- answer{slug, id, raw, err}:
			case <-ctx.Done():
			}
		})
	}
	show := func(s string) { // at once, so that nobody sees half of it
		if s != "" {
			fmt.Fprint(out, "\x1b[?2026h"+s+"\x1b[?2026l")
		}
	}
	last, wide := []string{}, 0
	draw := func() { // only the lines that changed
		w, h, ok := termSize(out)
		if !ok {
			w, h = 100, 30
		}
		b := strings.Builder{}
		b.WriteString(view.Rest())
		lines := strings.Split(view.Draw(w, h), "\r\n")
		if len(lines) != len(last) || w != wide {
			last, wide = make([]string, len(lines)), w
			b.WriteString("\x1b[2J")
		}
		for i, l := range lines {
			if l != last[i] {
				fmt.Fprintf(&b, "\x1b[%d;1H%s", i+1, l)
			}
		}
		last = lines
		show(b.String())
	}
	view.Open(task)
	load()
	draw()
	tick, size := time.NewTicker(workEvery), time.NewTicker(300*time.Millisecond)
	defer tick.Stop()
	defer size.Stop()
	beat := time.NewTicker(workBeat)
	defer beat.Stop()
	still := !v.Look.Colors || os.Getenv("MM_NO_MOTION") != ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-broken:
			panic(r)
		case <-tick.C: // a slow server gets its time to answer
			if !asking {
				load()
			}
		case <-beat.C:
			if !still {
				show(view.Beat())
			}
		case <-size.C: // only a window that changed its size: a long diff costs time to draw
			if w, h, ok := termSize(out); ok && (w != wide || h != len(last)) {
				draw()
			}
		case a := <-answers:
			if a.company != view.Companies[view.Company] || a.task != view.Task() || errors.Is(a.err, context.Canceled) {
				continue
			}
			asking = false
			if view.Err = a.err; a.err == nil {
				view.Err = workTake(view, a.task, a.raw)
			}
			draw()
		case key, ok := <-keys:
			if !ok {
				return nil
			}
			switch view.Key(key) {
			case workview.Quit:
				return nil
			case workview.Load:
				load()
				draw()
			case workview.Redraw:
				draw()
			}
		}
	}
}

var keyNames = map[string]string{"\x1b": "esc", "\r": "enter", "\n": "enter", " ": "space", "\t": "tab", "\x03": "quit", "\x7f": "backspace", "\b": "backspace",
	"[A": "up", "[B": "down", "[C": "right", "[D": "left", "[5~": "pageup", "[6~": "pagedown", "[H": "home", "[F": "end", "[1~": "home", "[4~": "end"}

var sequence = regexp.MustCompile(`^\x1b(?:\[M...|\[[0-?]*[ -/]*[@-~]|O.|\][^\a\x1b]*(?:\a|\x1b\\))`)

// readKeys names what the terminal sends. One read may bring several keys, and
// the last one may be cut: its rest comes with the next read.
func readKeys(in io.Reader, keys chan<- string) {
	defer close(keys)
	buf, kept := make([]byte, 1024), 0
	for {
		n, err := in.Read(buf[kept:])
		b := buf[:kept+n]
		for len(b) > 0 {
			key, name := string(sequence.Find(b)), ""
			if key == "" && b[0] == 0x1b && (len(b) > 1 && strings.IndexByte("[O]", b[1]) >= 0 || kept+n == len(buf)) && len(b) < len(buf)/2 && err == nil {
				break // cut
			}
			if key == "" {
				r, size := utf8.DecodeRune(b)
				if key, name = string(b[:size]), keyNames[string(b[:size])]; name == "" && r != utf8.RuneError {
					name = key
				}
			} else if ground, ok := strings.CutPrefix(key, "\x1b]11;rgb:"); ok {
				name = map[bool]string{true: "light", false: "dark"}[len(ground) > 5 && ground[5] >= '8'] // its green says most
			} else if strings.HasPrefix(key, "\x1b[<64;") {
				name = "wheelup"
			} else if strings.HasPrefix(key, "\x1b[<65;") {
				name = "wheeldown"
			} else {
				name = keyNames[strings.Replace(key[1:], "O", "[", 1)]
			}
			if b = b[len(key):]; name != "" {
				keys <- name
			}
		}
		if kept = copy(buf, b); err != nil {
			return
		}
	}
}
