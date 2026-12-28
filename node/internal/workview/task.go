package workview

import (
	"fmt"
	"slices"
	"strings"
)

func (w Worker) cost() (cost float64) {
	for _, r := range w.Runs {
		cost += r.Cost
	}
	return cost
}

func (w Worker) working() bool {
	return slices.ContainsFunc(w.Runs, func(r Run) bool { return r.Live })
}

func (w Worker) does() string {
	if w.Access == "change" {
		return "changes files"
	}
	return "only reads"
}

// now is the state in few words, for a column. The screen of the worker has all of them.
func (w Worker) now() string {
	switch w.State {
	case "waits for a person to approve":
		return "waits for approval"
	case "waits: another worker changes this project now":
		return "waits for another worker"
	}
	if by, ok := strings.CutPrefix(w.State, "in review by "); ok {
		return "in review by " + model(by)
	}
	return clean(w.State)
}

// run says which one goes on now, or how many there were.
func (w Worker) run() string {
	for i, r := range w.Runs {
		if r.Live {
			return fmt.Sprintf("%s, run %d", clean(r.Run), i+1)
		}
	}
	return plural(len(w.Runs), "run")
}

func model(s string) string { return clean(s[strings.LastIndex(s, "/")+1:]) }

func (v *View) task(p *page) {
	t := v.One
	mark := stateMark(t.State)
	p.add(strong(mark), strong(say(mark.color, " %s", clean(t.State))), say(soft, "   %s   by %s", clean(t.Project), clean(t.By)))
	if t.FrozenBy != "" {
		p.add(strong(say(bad, "✗ The project is frozen by %s.", clean(t.FrozenBy))), say(soft, " Nothing in it can be approved."))
	}
	spent := line{strong(say(ink, "%s", dollars(t.Spent))), say(soft, " spent")}
	if t.Budget > 0 {
		size := max(10, min(40, p.width-24))
		full := max(0, min(size, int(t.Spent/t.Budget*float64(size)+0.5)))
		c := live
		if t.Spent >= t.Budget {
			c = bad
		}
		spent = line{strong(say(ink, "%s", dollars(t.Spent))), say(soft, " of %s  ", dollars(t.Budget)), say(c, "%s", strings.Repeat("━", full)), say(rule, "%s", strings.Repeat("─", size-full))}
	}
	p.add(spent...)
	p.add()

	// Each worker hangs on the version it has, the newest first.
	heads, clusters, links := []head{}, []cluster{}, []link{}
	for n := max(1, t.Version); n >= 0; n-- {
		h := head{fmt.Sprintf("version %d", n), soft, true}
		if n == 0 {
			h.name = "not begun"
		} else if n == t.Version {
			h.name, h.color = h.name+", the newest", live
		}
		for _, w := range t.Workers {
			if w.Version == n {
				mark := stateMark(w.State)
				links = append(links, link{from: len(heads), to: len(clusters), live: w.working(), open: place{kind: "worker", task: t.Task, worker: w.ID}, facts: []piece{say(mark.color, "%s %s", mark.text, w.now()), say(soft, "%s", dollars(w.cost())), say(soft, "%s", w.run()),
					say(soft, "%s", model(w.Model)), say(soft, "%s", w.does())}})
				clusters = append(clusters, cluster{name: clean(w.Title)})
			}
		}
		if none := len(links) == 0 || links[len(links)-1].from < len(heads); !none || n == t.Version {
			if none {
				h.name += ": no worker has it yet"
			}
			heads = append(heads, h)
		}
	}
	p.graph(v.Beat, heads, clusters, links)
	if len(clusters) == 0 {
		p.prose(soft, "No worker yet.")
	}

	p.heading("What happened")
	mark = say(rule, "│  ")
	p.marked(t.Goal, strong(say(live, "v1 ")), mark)
	for _, c := range t.Corrections {
		p.add(mark)
		p.marked(c.Text+" ("+c.By+")", strong(say(live, "v%-2d", c.N+1)), mark)
	}
	if t.Result != "" {
		p.add(mark)
		end := stateMark(t.State)
		p.marked(t.Result, strong(say(end.color, "%s  ", end.text)), say(ink, "   "))
	}
	if t.Branch != "" {
		p.add()
		p.hang(code, t.Branch, say(soft, "   branch "), say(ink, "          "))
	}
}

func (v *View) worker(p *page) string {
	at := slices.IndexFunc(v.One.Workers, func(w Worker) bool { return w.ID == v.at.worker })
	if at < 0 {
		p.prose(ink, "This worker is not in the task any more.")
		return "Worker"
	}
	w := v.One.Workers[at]
	mark := stateMark(w.State)
	p.add(strong(mark), strong(say(mark.color, " %s", clean(w.State))), say(soft, "   %s", w.does()))
	if w.Version > 0 {
		p.add(say(soft, "has version %d of %d", w.Version, max(w.Version, v.One.Version)))
	}
	p.add()
	for _, r := range w.Runs {
		knot, name := say(soft, "○ "), say(ink, "%-8s", clean(r.Run))
		if r.Live {
			knot, name = strong(say(live, "● ")), strong(say(live, "%-8s", clean(r.Run)))
		}
		p.add(knot, name, say(soft, "%s   %s", dollars(r.Cost), model(r.Model)))
	}
	if w.AcceptedBy != "" {
		p.add(strong(say(good, "✓ ")), say(ink, "accepted by %s", model(w.AcceptedBy)))
	}
	p.heading("Report")
	if w.Result == "" {
		p.prose(soft, "Nothing yet.")
	}
	p.report(w.Result)
	return w.Title
}
