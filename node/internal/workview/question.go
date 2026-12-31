package workview

import (
	"strconv"
	"strings"
)

// question stands in place of a page until the person answers or goes back.
type question struct {
	title string
	about []string                // what will happen, or what to type
	names []string                // to choose from; none is a text to type
	text  string                  // what is typed: the answer, or a part of the name to find
	check func(text string) error // what is wrong with a text, before it is taken
	wrong error
	then  func(at int, text string) Action
	back  window
}

// asker is a page that asks.
type asker struct {
	Frame
	ask *question
}

func (a *asker) Typing() bool { return a.ask != nil }

func (a *asker) put(q question) Action {
	q.back, a.window = a.window, window{}
	a.ask = &q
	return Redraw
}

// answer takes a key while a question is there, and says if one is.
func (a *asker) answer(key string) (Action, bool) {
	q := a.ask
	if q == nil {
		return nil, false
	}
	leave := func() { a.ask, a.window = nil, q.back }
	text, writes := typed(q.text, key)
	writes = writes && (q.names == nil || q.finds())
	switch {
	case key == "esc" && q.text != "" && q.names != nil:
		q.text = ""
	case key == "esc":
		leave()
	case key == "enter" && q.names == nil:
		text := strings.TrimSpace(q.text)
		if q.check != nil && text != "" {
			q.wrong = q.check(text)
		}
		if text != "" && q.wrong == nil {
			leave()
			return q.then(-1, text), true
		}
	case key == "enter":
		if at, err := strconv.Atoi(a.on.id); err == nil {
			leave()
			return q.then(at, ""), true
		}
	case writes:
		q.text, q.wrong, a.window = text, nil, window{}
	default:
		return nil, true // up, down, a page
	}
	return Redraw, true
}

// finds says if what is typed looks for a name. In a short list j and k go down and up, as everywhere.
func (q *question) finds() bool { return len(q.names) > 5 }

func (q *question) draw(p *page) {
	p.hang(ink, q.title, piece{}, piece{})
	p.lines[0][1].bold = true
	for _, s := range q.about {
		p.add()
		p.prose(soft, s)
	}
	p.add()
	if q.names == nil || q.text != "" {
		p.hang(ink, q.text+"▏", strong(live, "> "), pad(2))
		p.add()
	}
	if q.wrong != nil {
		p.prose(ink, q.wrong.Error())
	}
	rows := []entry{}
	for i, name := range q.names {
		if strings.Contains(strings.ToLower(name), strings.ToLower(strings.TrimSpace(q.text))) {
			rows = append(rows, entry{to: place{kind: "answer", id: strconv.Itoa(i)}, name: clean(name)})
		}
	}
	if p.list(rows); q.names != nil && len(rows) == 0 {
		p.prose(ink, "Nothing here has “"+q.text+"”.")
	}
}

func (q *question) footer(width int) line {
	if q.names == nil {
		return keys(width, [2]string{"enter", "go on"}, [2]string{"esc", "back"})
	}
	l := keys(width, [2]string{"↑↓", "choose"}, [2]string{"enter", "take it"}, [2]string{"esc", pick(q.text == "", "back", "all")})
	return append(l, say(soft, pick(q.finds() && l.width()+12 <= width, "type to find", "")))
}
