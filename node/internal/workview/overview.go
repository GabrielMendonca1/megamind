package workview

import (
	"fmt"
)

func (v *View) overview(p *page) {
	list := []entry{}
	for _, a := range v.All.Approvals {
		list = append(list, entry{to: place{kind: "approval", approval: a.ID}, name: clean(a.Title), facts: []piece{say(soft, "%s", clean(a.Project)), say(soft, "%s", clean(a.Computer))}})
	}
	if n := len(list); n > 0 {
		p.add(strong(say(you, "◆ %s for you", map[bool]string{true: "1 thing waits", false: fmt.Sprintf("%d things wait", n)}[n == 1])))
		p.list(list)
		p.add()
	}
	v.people(p)
	p.heading("Tasks")
	if len(v.All.Tasks) == 0 {
		p.prose(soft, "None in the last 7 days. Hand work to your Agent and it shows here.")
	}
	list = nil
	for _, t := range v.All.Tasks {
		e := entry{to: place{kind: "task", task: t.Task}, sign: stateMark(t.State), name: clean(t.Title)}
		for _, f := range []string{t.State, t.Project, t.At, t.By, dollars(t.Spent), plural(t.Workers, "worker")} {
			e.facts = append(e.facts, say(soft, "%s", clean(f)))
		}
		list = append(list, e)
	}
	p.list(list)
}

// people is the graph, below one line that says it in words.
func (v *View) people(p *page) {
	all, index := v.All, map[string]int{}
	heads, clusters, links, used := []head{}, []cluster{}, []link{}, map[color]bool{}
	for i, u := range all.People {
		c := crowd + color(u.Color%people)
		for n := 0; used[c] && n < people; n++ { // the same one every time, but never one of somebody else here
			c = crowd + (c-crowd+1)%people
		}
		used[c], index[u.ID] = true, i
		heads = append(heads, head{name: clean(u.Name), color: c})
	}
	busy, atWork := 0, 0
	for i, x := range all.Projects {
		c, on := cluster{name: clean(x.Project)}, map[int]bool{}
		if x.Working > 0 {
			busy, c.notes = busy+1, append(c.notes, say(live, "%d working", x.Working))
		}
		if x.Runs > 0 || x.Sessions == 0 {
			c.notes = append(c.notes, say(soft, "%s", plural(x.Runs, "run")))
		}
		if x.Sessions > 0 {
			c.notes = append(c.notes, say(soft, "%s", plural(x.Sessions, "session")))
		}
		for _, m := range x.Marks {
			if h, ok := index[m.By]; ok {
				c.dots, on[h] = append(c.dots, dot{h, m.Live}), on[h] || m.Live
			}
		}
		for h, lit := range on {
			links = append(links, link{h, i, lit})
			if lit && !heads[h].live {
				heads[h].live, atWork = true, atWork+1
			}
		}
		clusters = append(clusters, c)
	}
	switch {
	case len(clusters) == 0:
		p.add(strong(say(ink, "Nobody worked on a project in the last 7 days.")))
		return
	case busy == 0:
		p.add(strong(say(ink, "Nobody is working now.")), say(soft, " This is the work of the last 7 days."))
	default:
		p.add(strong(say(live, "● ")), strong(say(ink, "%s at work on %s", map[bool]string{true: "1 person", false: fmt.Sprintf("%d people", atWork)}[atWork == 1], plural(busy, "project"))))
	}
	p.add()
	p.graph(v.Beat, heads, clusters, links)
}
