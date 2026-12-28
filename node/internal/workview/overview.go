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
	index, used, busy := map[string]int{}, map[color]bool{}, []string{}
	heads, clusters, links, atWork := []head{}, []cluster{}, []link{}, []string{}
	who, projects := slices.Clone(v.All.People), slices.Clone(v.All.Projects) // those at work first
	for _, x := range projects {
		for _, m := range x.Marks {
			index[m.By] = max(index[m.By], btoi(m.Live))
		}
	}
	slices.SortStableFunc(who, func(a, b Person) int { return index[b.ID] - index[a.ID] })
	slices.SortStableFunc(projects, func(a, b Project) int { return btoi(b.Working > 0) - btoi(a.Working > 0) })
	for i, u := range who {
		c := crowd + color(u.Color%people)
		for n := 0; used[c] && n < people; n++ { // the same one every time, but never one of somebody else here
			c = crowd + (c-crowd+1)%people
		}
		heads = append(heads, head{name: clean(u.Name), color: c, live: index[u.ID] > 0})
		if used[c] = true; heads[i].live {
			atWork = append(atWork, heads[i].name)
		}
		index[u.ID] = i
	}
	for _, lit := range []bool{true, false} { // each person has what goes on now at the top
		for i, x := range projects {
			if lit {
				c := cluster{name: clean(x.Project), note: say(soft, "%s", counted(x.Runs, x.Sessions))}
				if x.Working > 0 {
					c.note, busy = say(live, "%d working", x.Working), append(busy, c.name)
				}
				for _, m := range x.Marks {
					if h, ok := index[m.By]; ok {
						c.dots = append(c.dots, dot{h, m.Live})
					}
				}
				clusters = append(clusters, c)
			}
			for h, u := range who {
				n := [2]int{}
				on := 0
				for _, m := range x.Marks {
					if m.By == u.ID {
						n[btoi(m.Session)]++
						on += btoi(m.Live)
					}
				}
				if n[0]+n[1] == 0 || lit != (on > 0) {
					continue
				}
				l := link{from: h, to: i, live: lit}
				if lit {
					l.facts = append(l.facts, say(live, "%d working", on))
				}
				if x.Runs+x.Sessions == len(x.Marks) { // the server sends no more than 60 marks
					l.facts = append(l.facts, say(soft, "%s", counted(n[0], n[1])))
				}
				links = append(links, l)
			}
		}
	}
	switch {
	case len(clusters) == 0:
		p.add(strong(say(ink, "Nobody worked on a project in the last 7 days.")))
		return
	case len(busy) == 0:
		p.add(strong(say(ink, "Nobody is working now.")), say(soft, " This was the last week:"))
	default:
		names := func(all []string, what string) string {
			n := len(all)
			if n > 1 {
				all = append(slices.Clone(all[:n-2]), all[n-2]+" and "+all[n-1])
			}
			if s := strings.Join(all, ", "); n < 4 && textWidth(s) <= p.width/2-6 {
				return s
			}
			return plural(n, what)
		}
		p.add(strong(say(live, "● ")), strong(say(ink, "%s at work on %s", names(atWork, "person"), names(busy, "project"))))
	}
	p.add()
	p.graph(v.Beat, heads, clusters, links)
}

func counted(runs, sessions int) string {
	if sessions == 0 {
		return plural(runs, "run")
	} else if runs == 0 {
		return plural(sessions, "session")
	}
	return plural(runs, "run") + ", " + plural(sessions, "session")
}
