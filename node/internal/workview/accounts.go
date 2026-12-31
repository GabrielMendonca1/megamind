package workview

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Account is one of this computer: megamind, claude, chatgpt, github, whatsapp or gmail.
type Account struct {
	ID        string
	Connected bool
	Here      bool     // connected or not, something of it is here and has to go before it can connect again
	SignedOut bool     // its provider ended the login
	Trouble   string   // why it is not known, or does not work
	Companies []string // of megamind
	Logins    []AccountLogin
	Chats     []Chat // that a project may read; labels of Gmail
}

// AccountLogin is one of several of an AI account, with the name the person gave it.
type AccountLogin struct {
	Name  string
	InUse bool
}

type Chat struct {
	ID, Name string
	Projects []string
}

// AccountsDoor is how the page changes this computer.
type AccountsDoor struct {
	Look          func(ctx context.Context) ([]Account, error)
	Connect       func(id, with string) InTerminal // with is the name of an AI login or the file of Gmail
	Check         func(id, with string) error      // what is wrong with it
	SignOutGitHub InTerminal
	Disconnect    func(ctx context.Context, id, login string) error
	Chats         func(ctx context.Context, id string) ([]Chat, error) // all there are
	Allow         func(ctx context.Context, id, chat, project string) error
	Deny          func(ctx context.Context, id, chat string) error
	Projects      func() []string // that have a folder here, as company/project
}

// Accounts is what this computer is signed in to. The names of chats are on the screen: it is for the person only.
type Accounts struct {
	asker
	AccountsDoor
	all  []Account
	seen bool
	at   string // the account that is open, or none
	list window // of the list, while one is open
}

func NewAccounts(door AccountsDoor) *Accounts {
	return &Accounts{asker: asker{Frame: Frame{Every: time.Minute}}, AccountsDoor: door}
}

func (a *Accounts) Load() Work {
	return func(ctx context.Context) (func(), error) {
		all, err := a.Look(ctx)
		if err != nil {
			return nil, err
		}
		return func() {
			a.all, a.seen = all, true
			if x := a.find(a.at); x != nil && !x.Connected && !x.Here { // it was disconnected
				a.at, a.window = "", a.list
			}
		}, nil
	}
}

// AccountName is what people call it.
func AccountName(id string) string { return accountNames[id] }

var accountUses = map[string]string{
	"megamind": "The companies you work in. mm keeps their projects, work and messages in step on this computer.",
	"claude":   "The Agent and its workers think with it.",
	"chatgpt":  "The Agent and its workers think with it. With Claude and ChatGPT, one can check the work of the other.",
	"github":   "The hive reads issues and failed checks with it, and puts reviewed work on main.",
	"whatsapp": "Only the chats you choose here can be read, each one by the projects you choose. mm never writes to a chat.",
	"gmail":    "Only the labels you choose here can be read, each one by the projects you choose. mm never writes an email.",
}

func (a *Accounts) find(id string) *Account {
	if i := slices.IndexFunc(a.all, func(x Account) bool { return x.ID == id }); i >= 0 {
		return &a.all[i]
	}
	return nil
}

// channelItem is what can be read of a channel.
func channelItem(id string) string { return pick(id == "gmail", "label", "chat") }

func (a *Accounts) Draw(p *page) {
	one := a.find(a.at)
	switch {
	case a.ask != nil:
		a.ask.draw(p)
	case !a.seen:
		if a.Err == nil {
			p.prose(soft, "Looking at the accounts of this computer. This takes a moment.")
		}
	case one != nil:
		p.trail = []string{accountNames[one.ID]}
		a.one(p, one)
	default:
		p.prose(soft, "What this computer is signed in to. Your Agent uses it, and the hive when it runs here.")
		p.add()
		rows := []entry{}
		for _, x := range a.all {
			state, more := x.state(), ""
			switch {
			case x.Trouble != "":
				more = x.Trouble
			case len(x.Chats) > 0:
				more = plural(len(x.Chats), channelItem(x.ID)) + " can be read"
			case x.Connected && (x.ID == "whatsapp" || x.ID == "gmail"):
				more = "nothing can be read yet"
			case len(x.Companies) > 0:
				more = strings.Join(x.Companies, ", ")
			}
			for _, l := range x.Logins {
				more = strings.TrimPrefix(more+", "+l.Name+pick(l.InUse && len(x.Logins) > 1, " in use", ""), ", ")
			}
			rows = append(rows, entry{to: place{kind: "account", id: x.ID}, lead: line{x.mark(), pad(1)}, name: accountNames[x.ID], facts: []piece{state, say(soft, clean(more))}})
		}
		p.list(rows)
	}
}

func (x *Account) mark() piece {
	return pick(x.Connected, say(good, "✓"), pick(x.Here, say(bad, "✗"), say(soft, "○")))
}

func (x *Account) state() piece {
	return pick(x.Connected, say(ink, "connected"), pick(x.Here, say(bad, pick(x.SignedOut, "signed out", "not working")), say(soft, "not connected")))
}

func (a *Accounts) one(p *page, x *Account) {
	p.add(x.mark(), pad(1), x.state())
	if x.Trouble != "" {
		p.prose(ink, x.Trouble)
	}
	p.prose(soft, accountUses[x.ID])
	p.add()
	do := func(id, name string) entry { return entry{to: place{kind: "do", id: id}, name: name} }
	rows := []entry{}
	switch x.ID {
	case "whatsapp", "gmail":
		if x.Connected {
			rows = append(rows, do("allow", "Let a project read a "+channelItem(x.ID)))
		}
		if x.ID == "gmail" && !x.Connected {
			rows = append(rows, do("connect", "Connect it again"))
		}
		rows = append(rows, do("disconnect", "Disconnect"))
	case "claude", "chatgpt":
		rows = append(rows, do("connect", "Connect one more login"), do("quota", "See what is left, or use another login"))
	case "github":
		rows = append(rows, do("connect", "Sign in again"), do("disconnect", "Disconnect"))
	default:
		rows = append(rows, do("disconnect", "Sign out of Megamind"))
	}
	p.list(rows)
	names := func(title string, kind string, rows []entry) {
		if len(rows) > 0 {
			p.heading(title)
			p.list(rows)
		}
	}
	rows = nil
	for _, l := range x.Logins {
		rows = append(rows, entry{to: place{kind: "login", id: l.Name}, name: loginName(l.Name), facts: []piece{say(good, pick(l.InUse, "in use", ""))}})
	}
	names("Logins", "login", rows)
	rows = nil
	for _, ch := range x.Chats {
		rows = append(rows, entry{to: place{kind: "chat", id: ch.ID}, name: clean(ch.Name), facts: []piece{say(soft, "read by "+clean(strings.Join(ch.Projects, ", ")))}})
	}
	names(pick(x.ID == "gmail", "Labels", "Chats")+" that can be read", "chat", rows)
	rows = nil
	for _, c := range x.Companies {
		rows = append(rows, entry{name: "  " + clean(c)})
	}
	names("Companies", "", rows)
}

func (a *Accounts) enter(id string) {
	a.list, a.window, a.at = a.window, window{}, id
}

// visit is for another page that sends the person to an account.
func (a *Accounts) visit(to place) { a.at, a.window = "", window{on: to, follow: true} }

func (a *Accounts) Key(key string) Action {
	if act, asked := a.answer(key); asked {
		return act
	}
	x := a.find(a.at)
	switch key {
	case "enter", "right", "l":
		switch a.on.kind {
		case "account":
			if one := a.find(a.on.id); one != nil && (one.Connected || one.Here) {
				a.enter(one.ID)
				return Redraw
			}
			return a.connect(a.on.id)
		case "do":
			if x != nil {
				return a.do(x, a.on.id)
			}
		case "login":
			return a.disconnect(x, a.on.id)
		case "chat":
			return a.deny(x, a.on.id)
		}
	case "esc", "left", "h", "backspace":
		if a.at != "" {
			a.at, a.window = "", a.list
			return Redraw
		}
	}
	return nil
}

func (a *Accounts) do(x *Account, what string) Action {
	switch what {
	case "connect":
		return a.connect(x.ID)
	case "disconnect":
		return a.disconnect(x, "")
	case "quota":
		return Open{Tab: "Quota"}
	}
	return a.allow(x)
}

func (a *Accounts) connect(id string) Action {
	with, check := func(_ int, text string) Action { return a.Connect(id, text) }, func(text string) error { return a.Check(id, text) }
	switch id {
	case "claude", "chatgpt":
		return a.put(question{title: "Name this " + accountNames[id] + " login", then: with, check: check,
			about: []string{"One word, for example the company or the person it belongs to. Then you sign in, and mm comes back here."}})
	case "gmail":
		return a.put(question{title: "The Google client file", then: with, check: check,
			about: []string{"Gmail lets a program in with a file from Google Cloud: create an OAuth client of the kind “Desktop app” there and download its JSON file.", "Drag that file into this window, or type its path."}})
	}
	return a.Connect(id, "")
}

// aside changes something and says what came of it.
func (a *Accounts) aside(saying, said string, do func(ctx context.Context) error) Action {
	return Aside{saying, func(ctx context.Context) (func(), error) {
		err := do(ctx)
		return func() { a.Said = pick(err == nil, said, "") }, err
	}}
}

func (a *Accounts) disconnect(x *Account, login string) Action {
	if x == nil {
		return Redraw
	}
	name, about := accountNames[x.ID], "Its login and what mm keeps of it here are deleted. You can connect it again."
	switch {
	case x.ID == "megamind":
		about = "This computer leaves your companies: their files for the Agent go, your projects' folders stay. Work that runs here ends."
	case x.ID == "github":
		about = "The program gh signs out on this computer. The hive cannot read or send code without it."
	case x.Logins != nil:
		name = loginName(login)
		about = "The login is deleted from this computer. You can connect it again."
		if i := slices.IndexFunc(x.Logins, func(l AccountLogin) bool { return l.InUse && l.Name == login }); i >= 0 && len(x.Logins) > 1 {
			a.Said = "It is in use. Use another login first: page Quota."
			return Redraw
		}
	}
	return a.put(question{title: "Disconnect " + name + "?", about: []string{about}, names: []string{"No, keep it", "Yes, disconnect"}, then: func(at int, _ string) Action {
		if at != 1 {
			return Redraw
		} else if x.ID == "github" {
			return a.SignOutGitHub
		}
		return a.aside("Disconnecting…", name+" is disconnected.", func(ctx context.Context) error { return a.Disconnect(ctx, x.ID, login) })
	}})
}

func (a *Accounts) allow(x *Account) Action {
	projects := a.Projects()
	if len(projects) == 0 {
		a.Said = "No project has a folder on this computer yet. Open one in the Megamind app, or run mm map."
		return Redraw
	}
	it := channelItem(x.ID)
	return Aside{"Reading your " + it + "s…", func(ctx context.Context) (func(), error) {
		chats, err := a.Chats(ctx, x.ID)
		if err != nil {
			return nil, err
		}
		return func() {
			if a.at != x.ID || a.ask != nil {
				return // the person went on
			} else if len(chats) == 0 {
				a.Said = "There is no " + it + " yet."
				return
			}
			a.put(question{title: "Which " + it + "?", names: chatNames(chats), then: func(chat int, _ string) Action {
				name := chatNames(chats)[chat]
				return a.put(question{title: "Which project may read “" + name + "”?", names: projects, then: func(at int, _ string) Action {
					return a.aside("Saving…", projects[at]+" may read “"+name+"” now.", func(ctx context.Context) error { return a.Allow(ctx, x.ID, chats[chat].ID, projects[at]) })
				}})
			}})
		}, nil
	}}
}

func (a *Accounts) deny(x *Account, chat string) Action {
	if x == nil {
		return Redraw
	}
	for _, ch := range x.Chats {
		if ch.ID == chat {
			return a.put(question{title: "Stop “" + clean(ch.Name) + "” from being read?", about: []string{"No project reads it any more. What was read before is not taken back."}, names: []string{"No, leave it", "Yes, stop it"}, then: func(at int, _ string) Action {
				if at != 1 {
					return Redraw
				}
				return a.aside("Saving…", "No project reads it now.", func(ctx context.Context) error { return a.Deny(ctx, x.ID, chat) })
			}})
		}
	}
	return Redraw
}

// chatNames adds the ID where the name alone does not say which one it is.
func chatNames(all []Chat) (names []string) {
	count := map[string]int{}
	for _, x := range all {
		count[x.Name]++
	}
	for _, x := range all {
		name := clean(x.Name)
		if strings.TrimSpace(name) == "" {
			name = x.ID
		} else if count[x.Name] > 1 {
			name += "  (" + x.ID + ")"
		}
		names = append(names, name)
	}
	return names
}

func (a *Accounts) Footer(width int) line {
	if a.ask != nil {
		return a.ask.footer(width)
	}
	do := map[string]string{"do": "go on", "login": "disconnect", "chat": "stop"}[a.on.kind]
	if x := a.find(a.on.id); a.on.kind == "account" && x != nil {
		do = pick(x.Connected || x.Here, "open", "connect")
	}
	return keys(width, [2]string{pick(do != "", "enter", ""), do})
}
