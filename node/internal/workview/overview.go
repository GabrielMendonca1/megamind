package workview

import (
	"fmt"
	"slices"
	"strings"
)

func (v *View) overview(p *page) {
	if len(v.All.Projects)+len(v.All.Tasks)+len(v.All.Approvals) == 0 {
		p.add(strong(say(ink, "Nobody worked on anything in the last 7 days.")))
		p.prose(soft, "Hand work to your Agent and it shows here.")
		return
	}
	list := []entry{}
	for _, a := range v.All.Approvals {
		if !v.finds(a.Title, a.Project) {
			continue
		}
		list = append(list, entry{to: place{kind: "approval", approval: a.ID}, name: clean(a.Title), facts: []piece{say(soft, "%s", clean(a.Project)), say(soft, "%s", clean(a.Computer))}})
	}
	if len(list) > 0 {
		if v.filter == "" {
			p.add(v.waits())
		} else { // how many there are in all is above
			p.add(strong(say(you, "◆ For you")))
		}
		p.list(list)
	}
	v.people(p)
	if list = nil; v.filter == "" || slices.ContainsFunc(v.All.Tasks, v.findsTask) {
		p.heading("Tasks")
	} else if len(p.lines) == 0 {
		p.prose(ink, "Nothing here has “"+v.filter+"”.")
	}
	if len(v.All.Tasks) == 0 && v.filter == "" {
		p.prose(soft, "None in the last 7 days.")
	}
	for _, t := range v.All.Tasks {
		if !v.findsTask(t) {
			continue
		}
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

// finds says if what the person looks for is in one of the texts.
func (v *View) finds(texts ...string) bool {
	return strings.Contains(strings.ToLower(strings.Join(texts, "\n")), strings.ToLower(strings.TrimSpace(v.filter)))
}

func (v *View) findsTask(t Listed) bool { return v.finds(t.Title, t.Project, t.By, t.State) }

// waits says how much the person has to decide.
func (v *View) waits() piece {
	if n := len(v.All.Approvals); n != 1 {
		return strong(say(you, "◆ %d things wait for you", n))
	}
	return strong(say(you, "◆ 1 thing waits for you"))
}

// people is the graph, below the same in words: who is on what now.
func (v *View) people(p *page) {
	works, used, busy := map[string]int{}, map[color]bool{}, false
	heads, clusters, links := []head{}, []cluster{}, []link{}
	who, projects := slices.Clone(v.All.People), slices.Clone(v.All.Projects) // those at work first
	projects = slices.DeleteFunc(projects, func(x Project) bool {
		names := x.Project
		for _, u := range who {
			if slices.ContainsFunc(x.Marks, func(m Mark) bool { return m.By == u.ID }) {
				names += "\n" + u.Name
			}
		}
		return !v.finds(names)
	})
	for _, x := range projects {
		for _, m := range x.Marks {
			works[m.By] = max(works[m.By], btoi(m.Live))
		}
	}
	slices.SortStableFunc(who, func(a, b Person) int { return works[b.ID] - works[a.ID] })
	slices.SortStableFunc(projects, func(a, b Project) int { return btoi(b.Working > 0) - btoi(a.Working > 0) })
	for _, u := range who {
		c := crowd + color(u.Color%people)
		for n := 0; used[c] && n < people; n++ { // the same one every time, but never one of somebody else here
			c = crowd + (c-crowd+1)%people
		}
		heads = append(heads, head{name: clean(u.Name), color: c, live: works[u.ID] > 0})
		used[c] = true
	}
	for _, lit := range []bool{true, false} { // each person has what goes on now at the top
		for i, x := range projects {
			if lit {
				c := cluster{name: clean(x.Project), note: say(soft, "%s", counted(x.Runs, x.Sessions))}
				if x.Working > 0 {
					c.note, busy = say(live, "%d working", x.Working), true
				}
				clusters = append(clusters, c)
			}
			for h, u := range who {
				n, on, l := [2]int{}, 0, link{from: h, to: i, live: lit}
				for _, m := range x.Marks {
					if m.By == u.ID {
						n[btoi(m.Session)]++
						on, l.dots = on+btoi(m.Live), append(l.dots, m.Live)
					}
				}
				if len(l.dots) == 0 || lit != (on > 0) {
					continue
				}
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
	if len(clusters) == 0 && v.filter != "" {
		return
	} else if len(p.lines) > 0 {
		p.add()
	}
	if len(clusters) == 0 {
		p.add(strong(say(ink, "Nobody worked on a project in the last 7 days.")))
		return
	}
	words := line{strong(say(live, "● "))}
	for h := range heads {
		on := []string{}
		for _, l := range links {
			if l.live && l.from == h {
				on = append(on, clusters[l.to].name)
			}
		}
		if len(on) == 0 {
			continue
		}
		if n := len(on); n > 3 {
			on = append(on[:2:2], fmt.Sprintf("%d more", n-2))
		}
		whole, gap := heads[h].title().text+" on "+strings.Join(on, ", ")+"and", "   " // each person on one line, if it has room
		if len(words) > 1 && words.width()+3+textWidth(whole) > p.width {
			p.add(words...)
			words, gap = line{say(ink, " ")}, " "
		} else if len(words) == 1 {
			gap = ""
		}
		words = append(words, say(ink, "%s", gap), heads[h].title(), say(ink, " on"))
		for i, name := range on {
			if i > 0 && i == len(on)-1 {
				name = "and " + name
			} else if i < len(on)-2 {
				name += ","
			}
			if words.width()+1+textWidth(name) > p.width {
				p.add(words...)
				words = line{say(ink, "   ")}
			}
			words = append(words, say(ink, " %s", name))
		}
	}
	if len(words) == 1 && busy {
		words = append(words, strong(say(ink, "Somebody is working now.")))
	} else if len(words) == 1 {
		words = line{strong(say(ink, "Nobody is working now.")), say(soft, " Below is the last 7 days.")}
	}
	p.add(words...)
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
