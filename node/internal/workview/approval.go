package workview

import (
	"cmp"
	"slices"
	"strings"
)

func (v *View) approval(p *page) string {
	at := slices.IndexFunc(v.All.Approvals, func(a Approval) bool { return a.ID == v.at.approval })
	if at < 0 {
		p.prose(ink, "Nothing to decide here any more: it was decided or closed.")
		return "Waits for you"
	}
	a := v.All.Approvals[at]
	p.prose(ink, a.Why)
	p.heading("This would run")
	p.hang(code, a.Command, say(you, "  ┃ "), say(you, "  ┃ "))
	p.add()
	step := func(mark piece, what, value string) {
		p.hang(ink, value, say(mark.color, "  %s %s", mark.text, what), say(rule, "  │ %s", strings.Repeat(" ", textWidth(what))))
	}
	step(say(soft, "│"), "on       ", cmp.Or(a.Computer, "a computer it does not name")+", in "+cmp.Or(a.Project, "no project"))
	step(say(soft, "│"), "commit   ", cmp.Or(a.Commit, "none"))
	if a.Reviewed == "" {
		step(say(bad, "✗"), "reviewed ", "by nobody")
	} else {
		step(say(good, "✓"), "reviewed ", "by "+a.Reviewed)
	}
	p.add(say(rule, "  │"))
	p.add(strong(say(you, "  ◆ You decide")), say(soft, ", in the browser. Nothing runs before that.")) // the place for a key
	if a.Files != "" {
		p.heading("Files")
		for _, f := range strings.Split(clean(a.Files), "\n") {
			what, name, ok := strings.Cut(f, " ")
			if word := map[string]string{"A": "added", "M": "changed", "D": "deleted", "R": "renamed"}[what]; ok && word != "" {
				p.hang(ink, name, say(soft, "  %-9s", word), say(ink, "           "))
			} else {
				p.hang(ink, f, say(ink, "  "), say(ink, "  "))
			}
		}
	}
	if a.Diff != "" {
		p.heading(map[bool]string{true: "Changes (cut here: there is more)", false: "Changes"}[a.Cut])
		p.diff(a.Diff)
	}
	return a.Title
}

func (p *page) diff(s string) {
	for i, l := range strings.Split(clean(s), "\n") {
		sign, c, text := " ", soft, strings.TrimPrefix(l, " ")
		switch {
		case strings.HasPrefix(l, "+++ "):
			if i > 1 {
				p.add()
			}
			p.add(strong(say(code, "  %s", cut(strings.TrimPrefix(l[4:], "b/"), p.width-2))))
			continue
		case strings.HasPrefix(l, "--- "), strings.HasPrefix(l, "diff "), strings.HasPrefix(l, "index "):
			continue
		case strings.HasPrefix(l, "+"):
			sign, c, text = "+", good, l[1:]
		case strings.HasPrefix(l, "-"):
			sign, c, text = "-", bad, l[1:]
		}
		p.hang(c, text, say(c, "  │ %s ", sign), say(c, "  │   "))
	}
}
