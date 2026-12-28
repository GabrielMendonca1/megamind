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

	// The versions stand above: the newest, and the older ones a worker still has.
	heads, at, clusters, links := []head{}, map[int]int{}, []cluster{}, []link{}
	for n := range max(1, t.Version) + 1 {
		if n > 0 && (n == t.Version || slices.ContainsFunc(t.Workers, func(w Worker) bool { return w.Version == n })) {
			h := head{fmt.Sprintf("version %d", n), soft, true}
			if n == t.Version {
				h.name, h.color = h.name+", the newest", live
			}
			at[n], heads = len(heads), append(heads, h)
		}
	}
	for i, w := range t.Workers {
		mark := stateMark(w.State)
		if h, ok := at[w.Version]; ok {
			links = append(links, link{h, i, w.working()})
		}
		clusters = append(clusters, cluster{name: clean(w.Title), to: place{kind: "worker", task: t.Task, worker: w.ID}, notes: []piece{
			say(mark.color, "%s %s", mark.text, clean(w.State)), say(soft, "%s", dollars(w.cost())), say(soft, "%s", model(w.Model)), say(soft, "%s", w.does())}})
	}
	p.graph(v.Beat, heads, clusters, links)
	if len(clusters) == 0 {
		p.prose(soft, "No worker yet.")
	}

	p.heading("What happened")
	mark = say(rule, "│ ")
	p.hang(ink, t.Goal, strong(say(live, "1 ")), mark)
	for _, c := range t.Corrections {
		p.add(mark)
		p.hang(ink, c.Text+" ("+c.By+")", strong(say(live, "%-2d", c.N+1)), mark)
	}
	if t.Result != "" {
		p.add(mark)
		end := stateMark(t.State)
		p.hang(ink, t.Result, strong(say(end.color, "%s ", end.text)), say(ink, "  "))
	}
	if t.Branch != "" {
		p.add()
		p.hang(code, t.Branch, say(soft, "  branch "), say(ink, "         "))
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
