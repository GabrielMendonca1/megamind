package workview

import (
	"fmt"
	"slices"
	"strings"
)

func (v *View) overview(p *page) {
	list := []entry{}
	for _, a := range v.All.Approvals {
		list = append(list, entry{to: place{kind: "approval", approval: a.ID}, name: clean(a.Title), facts: []piece{say(soft, "%s", clean(a.Project)), say(soft, "%s", clean(a.Computer))}})
	}
	if len(list) > 0 {
		p.add(v.waits())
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
		mark := stateMark(t.State)
		e := entry{to: place{kind: "task", task: t.Task}, sign: mark, name: clean(t.Title)}
		for _, f := range []string{t.State, t.Project, t.At, t.By, dollars(t.Spent), plural(t.Workers, "worker")} {
			e.facts = append(e.facts, say(soft, "%s", clean(f)))
		}
		if mark.color != good {
			e.facts[0].color = mark.color
		}
		list = append(list, e)
	}
	slices.SortStableFunc(list, func(a, b entry) int { return btoi(b.sign.color == live) - btoi(a.sign.color == live) }) // what goes on now
	p.list(list)
}

// waits says how much the person has to decide.
func (v *View) waits() piece {
	if n := len(v.All.Approvals); n != 1 {
		return strong(say(you, "◆ %d things wait for you", n))
	}
	return strong(say(you, "◆ 1 thing waits for you"))
}

// people is the graph, below the same in words: who is on what now.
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
	now := make([][]string, len(heads)) // where each one works
	for i, x := range all.Projects {
		c, on := cluster{name: clean(x.Project)}, map[int]bool{}
		if x.Working > 0 {
			c.notes = append(c.notes, say(live, "%d working", x.Working))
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
			if lit {
				heads[h].live, now[h] = true, append(now[h], c.name)
			}
		}
		clusters = append(clusters, c)
	}
	if len(clusters) == 0 {
		p.add(strong(say(ink, "Nobody worked on a project in the last 7 days.")))
		return
	}
	words := line{strong(say(live, "● "))}
	for h, on := range now {
		if len(on) == 0 {
			continue
		}
		if n := len(on); n > 3 {
			on = append(on[:2:2], fmt.Sprintf("%d more", n-2))
		}
		where := strings.Join(on[:len(on)-1], ", ")
		if where != "" {
			where += " and "
		}
		one := line{heads[h].title(), say(ink, " on %s", where+on[len(on)-1])}
		if len(words) > 1 && words.width()+one.width() > p.width {
			p.add(words...)
			words = line{say(ink, "  ")}
		}
		words = append(append(words, one...), say(ink, "   "))
	}
	if len(words) == 1 {
		words = line{strong(say(ink, "Nobody is working now.")), say(soft, " Below is the last 7 days.")}
	}
	p.add(words...)
	p.add()
	p.graph(v.Beat, heads, clusters, links)
}
