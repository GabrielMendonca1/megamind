package workview

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Home is the first page: what waits for the person, who works, and what needs a look. Every line opens its page.
type Home struct {
	Frame
	*Company
	near  func(context.Context) *Limit
	wrong func(context.Context) *Wrong
	limit *Limit
	fix   *Wrong
}

// Limit is the AI account that is nearest its limit.
type Limit struct {
	Account string
	Week    bool // of the week, or of this session
	Use
}

// Wrong is what does not work on this computer, and the page that mends it, if one does.
type Wrong struct {
	Trouble
	Tab, Fix string
}

// NewHome is the page Home. near and wrong run beside the App.
func NewHome(c *Company, near func(context.Context) *Limit, wrong func(context.Context) *Wrong) *Home {
	return &Home{Company: c, near: near, wrong: wrong}
}

func (h *Home) frame() *Frame {
	h.At = h.AllAt
	return &h.Frame
}

func (h *Home) Load() Work {
	return func(ctx context.Context) (func(), error) {
		wrong, limit := h.wrong(ctx), h.near(ctx)
		take, err := h.Company.Load()(ctx)
		if wrong != nil { // it says more than the answer that did not come
			err = wrong.Trouble
		}
		return func() {
			if h.fix, h.limit = wrong, limit; take != nil {
				take()
			}
		}, err
	}
}

func (h *Home) Typing() bool { return false }

func (h *Home) Key(key string) Action {
	if key != "enter" && key != "l" && key != "right" || h.on == (place{}) {
		return nil
	}
	tab, to := "Work", h.on
	switch h.on.kind {
	case "signal":
		tab = "Hive"
	case "tab":
		tab, to = h.on.id, place{}
	}
	return Open{tab, to}
}

func (h *Home) Footer(width int) line {
	return keys(width, [2]string{pick(len(h.rows) > 0, "enter", ""), "open"})
}

func (h *Home) Draw(p *page) {
	if h.fix != nil && h.fix.Tab != "" {
		p.list([]entry{{to: place{kind: "tab", id: h.fix.Tab}, name: h.fix.Fix}})
		p.add()
	}
	if h.All == nil {
		if h.Err == nil {
			p.prose(soft, "Asking the server. This takes a moment.")
		}
		return
	}
	h.waiting(p)
	h.working(p)
	if e := h.hive(); e != nil {
		p.heading("Hive")
		p.list([]entry{*e})
	}
	if x := h.nearest(); x != nil {
		p.heading("Nearest its limit")
		p.list([]entry{{to: place{kind: "tab", id: "Quota"}, name: clean(x.Account), facts: []piece{say(ink, fmt.Sprintf("%.0f%% of ", x.Used)+pick(x.Week, "this week", "this session")), say(soft, x.again())}}})
	}
}

// nearest looks at the accounts of this computer and at those of the hive's.
func (h *Home) nearest() *Limit {
	near := h.limit
	if x := h.All.Hive; x != nil && x.State != nil {
		for _, a := range x.State.Accounts {
			for week, use := range map[bool]*Use{false: a.Session, true: a.Week} {
				if use != nil && (near == nil || use.Used > near.Used) {
					near = &Limit{accountNames[a.Name] + " on " + x.Computer, week, *use}
				}
			}
		}
	}
	return near
}

var accountNames = map[string]string{"megamind": "Megamind", "github": "GitHub", "claude": "Claude", "chatgpt": "ChatGPT", "whatsapp": "WhatsApp", "gmail": "Gmail"}

// again says when a limit begins again.
func (u Use) again() string {
	if u.Resets == 0 {
		return ""
	}
	at := time.UnixMilli(u.Resets)
	return "until " + at.Format(pick(time.Until(at) < 24*time.Hour, "15:04", "Mon 2 Jan 15:04"))
}

func (h *Home) waiting(p *page) {
	all := []entry{}
	add := func(to place, title, project, does string) {
		all = append(all, entry{to: to, lead: line{say(you, "◆ ")}, name: clean(title), facts: []piece{say(soft, does), say(soft, clean(project))}})
	}
	for _, a := range h.All.Approvals {
		add(place{kind: "approval", approval: a.ID}, a.Title, a.Project, "approve")
	}
	for _, s := range h.All.questions() {
		add(place{kind: "signal", signal: s.Key}, cmp.Or(s.Text, s.source()+" needs an answer"), s.Project, "answer")
	}
	if len(all) == 0 {
		p.prose(soft, "Nothing waits for you.")
		return
	}
	p.add(strong(you, "Waits for you"))
	p.list(all)
}

// working has who works now, and on what.
func (h *Home) working(p *page) {
	all := []entry{}
	for _, u := range h.All.People {
		on := []string{}
		for _, x := range h.All.Projects {
			if slices.ContainsFunc(x.Marks, func(m Mark) bool { return m.Live && m.By == u.ID }) {
				on = append(on, clean(x.Project))
			}
		}
		if len(on) > 0 {
			all = append(all, entry{to: place{kind: "tab", id: "Work", task: u.ID}, lead: line{say(live, "● ")}, name: clean(u.Name), facts: []piece{say(soft, strings.Join(on, ", "))}})
		}
	}
	p.heading("Working now")
	if len(all) == 0 {
		all = []entry{{to: place{kind: "tab", id: "Work"}, name: "Nobody", facts: []piece{say(soft, "see the last 7 days")}}}
	}
	p.list(all)
}

// hive is the hive in one line, or nil when there is none and the person cannot turn it on.
func (h *Home) hive() *entry {
	x := h.All.Hive
	if x == nil || !x.On && !x.Owner() {
		return nil
	}
	e := entry{to: place{kind: "tab", id: "Hive"}, lead: line{say(soft, "○ ")}, name: "Off"}
	busy := 0
	for _, s := range x.Signals {
		busy += pick(slices.Contains([]string{"closed", "dropped", "waiting"}, s.State), 0, 1)
	}
	missing := slices.ContainsFunc(x.steps(h.signs()), func(s need) bool { return !s.done })
	switch {
	case !x.On:
		e.facts = []piece{say(soft, "it can find and mend problems by itself")}
	case !x.There:
		e.lead, e.name, e.facts = line{say(bad, "✗ ")}, "On", []piece{say(bad, "its computer is away")}
	case missing:
		e.lead, e.name, e.facts = line{say(you, "● ")}, "On", []piece{say(you, "not all set up yet")}
	default:
		e.lead, e.name, e.facts = line{say(live, "● ")}, "On", []piece{say(soft, pick(busy == 0, "nothing to do now", plural(busy, "thing")+" in work"))}
	}
	return &e
}
