package workview

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"megamind/node/internal/agentlogin"
)

// Quota is what is left of each AI account, and what the company spent.
type Quota struct {
	asker
	*Company
	QuotaDoor
	logins []agentlogin.Quota
	seen   bool
}

type QuotaDoor struct {
	Look   func(ctx context.Context) ([]agentlogin.Quota, error)
	Change func(ctx context.Context, all ...agentlogin.Change) error // one after the other
}

func NewQuota(c *Company, door QuotaDoor) *Quota {
	// The providers are asked each time, so not every five seconds.
	return &Quota{asker: asker{Frame: Frame{Every: 2 * time.Minute, Help: "r                        look again now\n"}}, Company: c, QuotaDoor: door}
}

func (q *Quota) Load() Work {
	return both(q.Company, func(ctx context.Context) (func(), error) {
		logins, err := q.Look(ctx)
		return func() {
			if err == nil {
				slices.SortStableFunc(logins, func(a, b agentlogin.Quota) int { return rank(a.Provider) - rank(b.Provider) })
			q.logins, q.seen = logins, true
			}
		}, err
	})
}

// rank puts those that most people have first.
func rank(provider string) int {
	return pick(provider == "anthropic", 0, pick(provider == "openai-codex", 1, 2))
}

// both asks this computer and, where there is a company, its server. What one of them says counts also when the other fails.
func both(c *Company, here Work) Work {
	if c.Get == nil {
		return here
	}
	return func(ctx context.Context) (func(), error) {
		var all func()
		done := make(chan error, 1)
		go func() {
			var err error
			all, err = c.Load()(ctx)
			done <- err
		}()
		mine, err := here(ctx)
		theirs := <-done
		if err == nil {
			err = theirs
		}
		return func() {
			for _, apply := range []func(){all, mine} {
				if apply != nil {
					apply()
				}
			}
		}, err
	}
}

var makers = map[string]string{"anthropic": "Claude", "openai-codex": "ChatGPT", "google": "Google", "openai": "OpenAI", "xai": "xAI", "openrouter": "OpenRouter"}

func maker(id string) string { return cmp.Or(makers[id], clean(id)) }

func (q *Quota) Draw(p *page) {
	if q.ask != nil {
		q.ask.draw(p)
		return
	}
	if !q.seen {
		if q.Err == nil {
			p.prose(soft, "Asking how much is left. This takes a moment.")
		}
		return
	}
	p.add(strong(ink, "On this computer"))
	was := ""
	for i, l := range q.logins {
		if l.Provider != was {
			was = l.Provider
			p.add()
			p.add(say(soft, maker(was)))
		}
		state := pick(l.Active, say(good, "in use"), say(soft, ""))
		at := len(p.lines)
		p.list([]entry{{to: place{kind: "login", id: fmt.Sprint(i)}, name: loginName(l.Name), facts: []piece{state}}})
		p.room(l.Session, l.Weekly)
		if why := noRoom(l); why != "" {
			p.hang(soft, why, pad(4), pad(4))
		}
		if p.chosen == at {
			p.show = [2]int{at, len(p.lines)}
		}
	}
	if len(q.logins) == 0 {
		p.add()
		p.prose(ink, "No AI account is connected here yet.")
		p.list([]entry{{to: place{kind: "accounts"}, name: "Connect Claude or ChatGPT"}})
	}
	if q.All == nil {
		return
	}
	if h := q.All.Hive; h.Owner() && (h.On || h.State != nil) {
		q.hive(p, h)
	}
	q.spent(p)
}

func loginName(name string) string { return pick(name == "", "login without a name", clean(name)) }

// noRoom says what the bars do not.
func noRoom(l agentlogin.Quota) string {
	if s, ok := map[string]string{
		"api_quota_unknown":    "An API key: every use is paid. What is left is not known here.",
		"expired":              "Not known now. The Agent renews this login when it uses it next.",
		"unavailable":          "The provider did not say. mm asks again in 2 minutes.",
		"login_changed":        "The Agent signed in again and has not saved it yet. Open it once, then look again.",
		"provider_limit":       "Full: nothing is left now.",
		"unsupported_provider": "This provider does not say what is left.",
	}[l.Reason]; ok {
		return s
	}
	return pick(l.Session == nil && l.Weekly == nil, "What is left is not known.", "")
}

// room has a bar for the session and one for the week.
func (p *page) room(session, week *agentlogin.Window) {
	for _, w := range []struct {
		name string
		*agentlogin.Window
	}{{"this session", session}, {"this week", week}} {
		if w.Window == nil {
			continue
		}
		full := w.Used >= 100
		resets := ""
		if w.Resets > 0 {
			resets = "resets " + when(time.UnixMilli(w.Resets), time.Now())
		}
		l := line{pad(4), say(soft, w.name)}.to(18)
		if size := min(32, p.width-18-9-textWidth(resets)); size >= 6 {
			l = append(append(l, gauge(w.Used/100, size)...), pad(2))
		}
		p.add(append(l, say(pick(full, bad, ink), fmt.Sprintf("%3.0f%%", w.Used)), say(soft, "   "+resets))...)
	}
}

// gauge is heavy up to where it is full, and thin after it: it reads without color too.
func gauge(part float64, size int) line {
	full := min(size, max(0, int(math.Ceil(part*float64(size)-0.01))))
	return line{say(pick(part < 1, live, bad), strings.Repeat("━", full)), say(rule, strings.Repeat("─", size-full))}
}

// when is a time to come: how long for today, else the day.
func when(at, now time.Time) string {
	d := at.Sub(now)
	switch {
	case d <= 0:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("in %d min", int(d.Minutes())+1)
	case d < 12*time.Hour:
		return fmt.Sprintf("in %d h %d min", int(d.Hours()), int(d.Minutes())%60)
	case d < 7*24*time.Hour:
		return at.Format("Mon 15:04")
	}
	return at.Format("2 Jan 15:04")
}

// since is a time that was.
func since(at, now time.Time) string {
	d := now.Sub(at)
	switch {
	case d < 90*time.Second:
		return "a moment ago"
	case d < 2*time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	}
	return plural(int(d.Hours()/24), "day") + " ago"
}

func (q *Quota) hive(p *page, h *Hive) {
	p.heading("The hive")
	if slices.ContainsFunc(h.Computers, func(c HiveComputer) bool { return c.Here && c.Label == h.Computer }) {
		p.prose(soft, "It runs on this computer, with the accounts in use above.")
		return
	}
	name := cmp.Or(clean(h.Computer), "its computer")
	if h.State == nil {
		p.prose(soft, name+" has not said yet what is left there.")
		return
	}
	p.prose(soft, "On "+name+", as it was "+since(h.State.At, time.Now())+".")
	for _, a := range h.State.Accounts {
		if a.Name != "claude" && a.Name != "chatgpt" {
			continue
		}
		p.add()
		p.add(say(ink, "  "+accountNames[a.Name]), say(soft, pick(a.Connected, "", "   not connected")))
		p.room((*agentlogin.Window)(a.Session), (*agentlogin.Window)(a.Week))
		if a.Connected && a.Session == nil && a.Week == nil {
			p.prose(soft, "    What is left is not known now.")
		}
	}
}

func (q *Quota) spent(p *page) {
	s := q.All.Spent
	p.heading("Spent in " + clean(q.All.Company))
	if s == nil {
		p.prose(soft, "Its server is older and does not say. Ask who runs it to update it.")
		return
	}
	p.add(say(ink, "  "+dollars(s.Today)), say(soft, " today   "), say(ink, dollars(s.Week)), say(soft, " in 7 days"), say(soft, pick(s.HiveWeek > 0, ", the hive "+dollars(s.HiveWeek)+" of it", "")))
	rows := []entry{}
	for _, m := range s.Models {
		rows = append(rows, entry{lead: line{pad(2)}, name: modelName(m.Model), facts: []piece{say(ink, fmt.Sprintf("%8s", dollars(m.Week))), say(soft, plural(m.Runs, "run"))}})
	}
	if len(rows) > 0 {
		p.add()
		p.list(rows)
	}
}

// modelName is a model without who makes it, which the name says.
func modelName(m string) string { return cmp.Or(clean(m[strings.LastIndex(m, "/")+1:]), "not known") }

func (q *Quota) Key(key string) Action {
	if act, asked := q.answer(key); asked {
		return act
	}
	switch key {
	case "r":
		return Load
	case "enter", "right", "l":
		if q.on.kind == "accounts" {
			return Open{Tab: "Accounts"}
		}
		if l, ok := q.chosen(); ok && !(l.Active && l.Name != "") {
			return q.use(q.logins, l.Provider, l.Name, q.Change)
		}
	}
	return nil
}

func (q *Quota) chosen() (l agentlogin.Quota, ok bool) {
	at := 0
	if _, err := fmt.Sscan(q.on.id, &at); err != nil || q.on.kind != "login" || at >= len(q.logins) {
		return l, false
	}
	return q.logins[at], true
}

func (q *Quota) Footer(width int) line {
	if q.ask != nil {
		return q.ask.footer(width)
	}
	do := ""
	if l, ok := q.chosen(); ok && !(l.Active && l.Name != "") {
		do = pick(l.Name == "", "give it a name", "use it")
	} else if q.on.kind == "accounts" {
		do = "connect"
	}
	return keys(width, [2]string{pick(do != "", "enter", ""), do}, [2]string{"r", "look again"})
}

// use asks before the Agent changes to another login. One in use without a name would be lost, so it gets one first.
func (a *asker) use(all []agentlogin.Quota, provider, name string, change func(context.Context, ...agentlogin.Change) error) Action {
	who, now, key := maker(provider), (*agentlogin.Quota)(nil), false
	for i, l := range all {
		if l.Provider == provider {
			now = pick(l.Active, &all[i], now)
			key = key || l.Name == name && l.Kind == "api_key"
		}
	}
	do := func(said string, changes ...agentlogin.Change) Action {
		return Aside{"Changing the login…", func(ctx context.Context) (func(), error) {
			err := change(ctx, changes...)
			return func() { a.Said = pick(err == nil, said, "") }, err
		}}
	}
	to := agentlogin.Change{Action: "use", Provider: provider, Name: name}
	if now != nil && now.Name == "" {
		q := question{title: "Name the " + who + " login that is in use now", about: []string{"One word, for example the company or the person it belongs to. With a name you can come back to it."}}
		q.then = func(_ int, text string) Action {
			save := agentlogin.Change{Action: "save", Provider: provider, Name: text}
			if name == "" {
				return do("Saved as "+text+".", save)
			}
			return do("The Agent uses "+name+" now.", save, to)
		}
		return a.put(q)
	}
	about := []string{"The Agent on this computer uses it from its next message, and so do new workers here."}
	names, yes := []string{"Yes, use " + name, "No, keep what is in use"}, 0
	if key {
		about = append(about, "It is an API key: every use is paid, not covered by a subscription.")
		names, yes = []string{names[1], names[0]}, 1
	}
	return a.put(question{title: "Use " + name + " for " + who + "?", about: about, names: names, then: func(at int, _ string) Action {
		if at != yes {
			return Redraw
		}
		return do("The Agent uses "+name+" now.", to)
	}})
}
