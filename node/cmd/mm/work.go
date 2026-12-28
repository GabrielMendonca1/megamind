package main

import (
	"bytes"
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
	"strings"
	"syscall"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/workview"
)

const (
	workUsage = "usage: mm work [TASK] [--company SLUG] [--json]"
	workEvery = 5 * time.Second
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
		return errors.New("mm is not running on this computer: start it with mm daemon")
	}
	var companies []engine.CompanyView
	if err := c.Do(context.Background(), http.MethodGet, "/v1/companies", nil, &companies); err != nil {
		return err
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
		return errors.New("this computer is in no company yet (mm login)")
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
		if errors.As(err, &e) && e.Code == "unsupported_feature" {
			err = fmt.Errorf("the server of %s needs an update for mm work", slug)
		}
		return raw, err
	}

	terminal, isFile := out.(*os.File)
	screen := false
	if isFile {
		_, _, screen = termSize(terminal)
	}
	colors := screen && os.Getenv("NO_COLOR") == ""
	if screen && !*asJSON {
		if restore, err := termRaw(); err == nil {
			defer restore()
			return workScreen(view, task, terminal, colors, get)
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
	_, err = io.WriteString(out, view.Print(100, colors))
	return err
}

func workTake(v *workview.View, task string, raw []byte) error {
	if task == "" {
		return json.Unmarshal(raw, &v.All)
	}
	v.One = nil
	return json.Unmarshal(raw, &v.One)
}

func workScreen(v *workview.View, task string, out *os.File, colors bool, get func(context.Context, string, string) (json.RawMessage, error)) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	fmt.Fprint(out, "\x1b[?1049h\x1b[?25l\x1b[2J")
	defer fmt.Fprint(out, "\x1b[?25h\x1b[?1049l")

	type answer struct {
		company, task string
		raw           json.RawMessage
		err           error
	}
	answers, keys := make(chan answer, 1), make(chan string)
	go readKeys(os.Stdin, keys)
	view, cancel := v, context.CancelFunc(func() {})
	defer func() { cancel() }()
	load := func() { // the last question is the one that counts
		cancel()
		var one context.Context
		one, cancel = context.WithTimeout(ctx, 15*time.Second)
		slug, id := view.Companies[view.Company], view.Task()
		go func() {
			raw, err := get(one, slug, id)
			select {
			case answers <- answer{slug, id, raw, err}:
			case <-ctx.Done():
			}
		}()
	}
	last := ""
	draw := func() {
		w, h, ok := termSize(out)
		if !ok {
			w, h = 100, 30
		}
		if s := view.Draw(w, h, colors); s != last {
			last = s
			fmt.Fprint(out, "\x1b[?2026h\x1b[H"+strings.ReplaceAll(s, "\r\n", "\x1b[K\r\n")+"\x1b[J\x1b[?2026l")
		}
	}
	view.Open(task)
	load()
	draw()
	tick, size := time.NewTicker(workEvery), time.NewTicker(300*time.Millisecond)
	defer tick.Stop()
	defer size.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			load()
		case <-size.C: // a window that changed its size
			draw()
		case a := <-answers:
			if a.company != view.Companies[view.Company] || a.task != view.Task() || errors.Is(a.err, context.Canceled) {
				continue
			}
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

var keyNames = map[string]string{"\x1b": "esc", "\r": "enter", "\n": "enter", " ": "space", "\t": "tab", "\x03": "q", "\x7f": "left",
	"\x1b[A": "up", "\x1b[B": "down", "\x1b[C": "right", "\x1b[D": "left", "\x1bOA": "up", "\x1bOB": "down", "\x1bOC": "right", "\x1bOD": "left", "\x1b[5~": "pageup", "\x1b[6~": "pagedown"}

// readKeys names what the terminal sends. A sequence comes in one read; several
// keys may come in one too.
func readKeys(in io.Reader, keys chan<- string) {
	defer close(keys)
	buf := make([]byte, 256)
	for {
		n, err := in.Read(buf)
		for b := buf[:n]; len(b) > 0; {
			size := 1
			if len(b) > 2 && b[0] == 0x1b && (b[1] == '[' || b[1] == 'O') {
				size = 3
				if b[1] == '[' { // until its last byte
					if i := bytes.IndexFunc(b[2:], func(r rune) bool { return r >= '@' && r <= '~' }); i >= 0 {
						size = i + 3
					} else {
						size = len(b)
					}
				}
			}
			if name := keyNames[string(b[:size])]; name != "" {
				keys <- name
			} else if size == 1 {
				keys <- string(b[:1])
			}
			b = b[size:]
		}
		if err != nil {
			return
		}
	}
}
