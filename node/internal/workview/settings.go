package workview

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Settings are those of the hive, of the person in this company, and of this computer.
type Settings struct {
	asker
	*Company
	SettingsDoor
	mine *Mine
	turn bool // ask for what turns the hive on, once the settings are here
}

// Mine is what only this computer knows.
type Mine struct {
	Projects struct {
		On        bool
		Folder    string
		All, Here int
		Failed    []string // which, and why
	}
	Version string
}

type SettingsDoor struct {
	Look   func(ctx context.Context) (Mine, error)
	Keep   func(ctx context.Context, on bool) error                  // the projects
	Finger InTerminal                                                // lets this computer approve; nil where it cannot
	Set    func(ctx context.Context, all Overview, to HiveSet) error // asks for the fingerprint
	Update InTerminal
}

// HiveSet is what an owner chooses of the hive. It is on after it.
type HiveSet struct {
	Device      string `json:"device"`
	Model       string `json:"model"`
	Reviewer    string `json:"reviewer"`
	LookMinutes int    `json:"look_minutes"`
	On          bool   `json:"on"`
}

func NewSettings(c *Company, door SettingsDoor) *Settings {
	return &Settings{asker: asker{Frame: Frame{Every: 15 * time.Second}}, Company: c, SettingsDoor: door}
}

// at is the line of another page where a person gives what the hive needs.
func (n need) at() Open {
	id := map[string]string{"A computer": "on", "The projects": "projects", "Your fingerprint": "finger", "Turn it on": "on", "GitHub": "github", "Claude": "claude", "ChatGPT": "chatgpt"}[n.name]
	return Open{n.tab, place{kind: pick(n.tab == "Accounts", "account", "set"), id: id}}
}

func (s *Settings) Load() Work {
	return both(s.Company, func(ctx context.Context) (func(), error) {
		mine, err := s.Look(ctx)
		if err != nil {
			return nil, err
		}
		return func() {
			s.mine = &mine
			s.begin()
		}, nil
	})
}

// visit is for the page of the hive, which sends an owner here.
func (s *Settings) visit(to place) {
	s.window, s.turn = window{on: to, follow: true}, to.id == "on"
	s.begin()
}

func (s *Settings) begin() {
	if s.turn && s.All != nil && s.mine != nil {
		if s.turn = false; s.All.Hive != nil && s.All.Hive.On {
			s.on.id = "computer"
			return
		}
		s.change("on")
	}
}

func (s *Settings) signs() bool {
	return s.All != nil && s.Signer != "" && s.Signer == s.All.ApprovalKey
}

func (s *Settings) Draw(p *page) {
	if s.ask != nil {
		s.ask.draw(p)
		return
	}
	if s.mine == nil || s.All == nil && s.Err == nil {
		if s.Err == nil {
			p.prose(soft, "Asking for the settings. This takes a moment.")
		}
		return
	}
	row := func(id, name, value, more string) entry {
		return entry{to: place{kind: "set", id: id}, name: name, facts: []piece{say(ink, clean(value)), say(soft, clean(more))}}
	}
	m, width := s.mine, pick(p.width < 60, 0, len("Approve with fingerprint"))
	list := func(title string, rows ...entry) {
		if len(p.lines) > 0 {
			p.add()
		}
		p.add(strong(ink, title))
		for i := range rows { // the columns of all three lists are one
			rows[i].name += pad(width - len(rows[i].name)).text
		}
		p.list(rows)
	}
	version := row("version", "Version of mm", m.Version, "")
	if s.All == nil { // no company, or no answer yet
		list("This computer", version)
		return
	}
	h := s.All.Hive
	if h.Owner() {
		if h.On {
			list("The hive", row("hive", "State", "on", ""), row("computer", "Computer", h.Computer, pick(h.There, "", "away now")), row("model", "Model", modelName(h.Model), ""),
				row("reviewer", "Checked by", modelName(h.Reviewer), ""), row("look", "Looks for something new", fmt.Sprintf("every %d minutes", h.LookMinutes), ""))
		} else {
			list("The hive", row("on", "State", "off", ""))
			p.add()
			p.prose(soft, "It notices what is open in the company, has it fixed and checked, and puts it on main, day and night.")
		}
		if !s.signs() {
			p.add()
			p.prose(soft, "To turn it on, or to change its computer or models, this computer has to know your fingerprint once: "+pick(s.Finger != nil, "choose “Approve with fingerprint” below, or run mm approve setup. The Teams page in the browser does the same.", "this one cannot. Use the Teams page in the browser."))
		}
	} else if h != nil && !s.V2 {
		p.add(strong(ink, "The hive"))
		p.prose(soft, "The server of "+s.All.Company+" is older: an owner changes the hive in the browser, under Teams.")
	}
	you := []entry{}
	if h != nil {
		you = append(you, row("quiet", "The hive writes to me", pick(h.Quiet, "no", "yes"), pick(h.Quiet, "", "to my open sessions, at the end of a turn")))
	}
	if s.Finger != nil {
		you = append(you, row("finger", "Approve with fingerprint", pick(s.signs(), "ready", "not set up"), ""))
	}
	if len(you) > 0 {
		list("You in "+clean(s.All.Company), you...)
	}
	kept := "off"
	if m.Projects.On {
		kept = fmt.Sprintf("on, %d of %d are here", m.Projects.Here, m.Projects.All)
	}
	list("This computer", row("projects", "Keep every project here", kept, pick(m.Projects.On && len(m.Projects.Failed) > 0, plural(len(m.Projects.Failed), "project")+" could not be copied", "")),
		version)
}

func (s *Settings) Key(key string) Action {
	if act, asked := s.answer(key); asked {
		return act
	}
	if key != "enter" && key != "right" && key != "l" || s.on.kind != "set" || s.mine == nil {
		return nil
	} else if s.on.id == "version" {
		return s.yes("Look for a newer mm?", "Yes, and install it", []string{"This is " + s.mine.Version + ". mm updates itself too; this does it now."}, func() Action { return s.Update })
	} else if s.All == nil {
		return nil
	}
	h := s.All.Hive
	switch s.on.id {
	case "hive":
		return Open{Tab: "Hive"}
	case "on", "computer", "model", "reviewer":
		return s.change(s.on.id)
	case "look":
		names, every := []string{}, []int{15, 30, 60}
		for _, n := range every {
			names = append(names, fmt.Sprintf("Every %d minutes%s", n, pick(n == h.LookMinutes, ", as now", "")))
		}
		return s.put(question{title: "How often does the hive look for something new?", about: []string{"It looks at GitHub, the chats and the emails it may read. Looking costs nothing: a model starts only when there is something."}, names: names, then: func(at int, _ string) Action {
			return s.tell("The hive looks every "+fmt.Sprint(every[at])+" minutes.", map[string]any{"look_minutes": every[at]})
		}})
	case "quiet":
		return s.tell(pick(h.Quiet, "The hive may write to your sessions again.", "The hive won't write to your sessions."), map[string]any{"quiet": !h.Quiet})
	case "finger":
		if s.signs() {
			s.Said = "This computer approves already, each time with your fingerprint or password."
			return Redraw
		}
		return s.finger("")
	case "projects":
		on := !s.mine.Projects.On
		about := []string{"The folders that are here stay. mm copies no new ones and brings no news to them."}
		if failed := s.mine.Projects.Failed; !on && len(failed) > 0 {
			about = append(about, "Not copied, mm tries again every hour:\n"+strings.Join(failed, "\n"))
		}
		if on {
			about[0] = "mm copies every project of " + s.All.Company + " from GitHub into " + s.mine.Projects.Folder + " and brings the news every hour. It takes room on the disk."
		}
		return s.yes(pick(on, "Keep every project here?", "Stop keeping every project here?"), pick(on, "Yes, keep them", "Yes, stop"), about, func() Action {
			return Aside{"Saving…", func(ctx context.Context) (func(), error) {
				err := s.Keep(ctx, on)
				return func() {
					s.Said = pick(err == nil, pick(on, "Copying goes on in the background.", "mm keeps no new projects."), "")
				}, err
			}}
		})
	}
	return nil
}

// yes asks with the harmless answer first.
func (s *Settings) yes(title, yes string, about []string, then func() Action) Action {
	return s.put(question{title: title, about: about, names: []string{"No, leave it as it is", yes}, then: func(at int, _ string) Action {
		if at != 1 {
			return Redraw
		}
		return then()
	}})
}

func (s *Settings) tell(said string, body map[string]any) Action {
	return Aside{"Sending…", func(ctx context.Context) (func(), error) {
		err := s.Tell(ctx, body)
		return func() { s.Said = pick(err == nil, said, "") }, err
	}}
}

func (s *Settings) finger(first string) Action {
	return s.put(question{title: "Let this computer approve with your fingerprint", about: []string{first + "The browser opens once, where you are signed in, and shows a code: it must be the one in this window. After that a yes here needs your finger or your password, so no Agent can say it for you."},
		names: []string{"Go on", "Not now"}, then: func(at int, _ string) Action { return pick[Action](at == 0, s.Finger, Redraw) }})
}

// change asks what it takes to turn the hive on or to change one thing of it, says what will happen, and only then for the fingerprint.
func (s *Settings) change(what string) Action {
	h := s.All.Hive
	if !h.Owner() {
		return Redraw
	} else if !s.signs() && s.Finger == nil {
		s.Said = "This computer cannot ask for your fingerprint. Change the hive in the browser, on the Teams page of " + clean(s.All.Company) + "."
		return Redraw
	} else if !s.signs() {
		return s.finger("The hive costs money, so a change needs you. ")
	} else if len(h.Computers) == 0 {
		s.Said = "None of your computers can run the hive now. It needs a Mac or a Linux computer that is on, with mm and the Agent."
		return Redraw
	}
	to, ask := HiveSet{Model: cmp.Or(h.Model, hiveModels[0]), Reviewer: cmp.Or(h.Reviewer, hiveModels[1]), LookMinutes: h.LookMinutes, On: true}, []string{what}
	// The server says the name of the hive's computer, not which one it is.
	same := slices.DeleteFunc(slices.Clone(h.Computers), func(c HiveComputer) bool { return c.Label != h.Computer })
	if len(same) == 1 {
		to.Device = same[0].ID
	}
	if what == "on" {
		ask = []string{"computer", "model", "reviewer"}
	} else if what != "computer" && to.Device == "" {
		ask = []string{"computer", what}
	}
	return s.next(to, ask)
}

// hiveModels are offered besides those the company uses, as in the browser.
var hiveModels = []string{"anthropic/claude-opus-5-6", "openai-codex/gpt-6.3-astra", "anthropic/claude-sonnet-5-6"}

func (s *Settings) next(to HiveSet, ask []string) Action {
	if len(ask) == 0 {
		return s.confirm(to)
	}
	names, about := []string{}, ""
	if ask[0] == "computer" {
		all := s.All.Hive.Computers
		for _, c := range all {
			names = append(names, c.Label+pick(c.Here, "  (this computer)", ""))
		}
		return s.put(question{title: "On which computer does the hive work?", about: []string{"It works there day and night, with the accounts connected there. Best is one that is always on."}, names: names, then: func(at int, _ string) Action {
			to.Device = all[at].ID
			return s.next(to, ask[1:])
		}})
	}
	models := append(slices.Clone(hiveModels), to.Model, to.Reviewer)
	if s.All.Spent != nil {
		for _, m := range s.All.Spent.Models {
			models = append(models, m.Model)
		}
	}
	title, now := "Which model does the work?", to.Model
	about = "Stronger models cost more. What each one cost here is on the page Quota."
	if ask[0] == "reviewer" {
		title, now, about = "Which model checks the work?", to.Reviewer, "Nothing goes on main before another model has checked it. Best is one of another company."
	}
	offer := []string{}
	for _, m := range models {
		made, name := modelMaker(m), modelName(m)
		if made == "" || slices.Contains(offer, m) || ask[0] == "reviewer" && name == modelName(to.Model) {
			continue
		}
		offer, names = append(offer, m), append(names, name+"  "+maker(made)+pick(m == now, ", as now", ""))
	}
	return s.put(question{title: title, about: []string{about}, names: names, then: func(at int, _ string) Action {
		if ask[0] == "reviewer" {
			to.Reviewer = offer[at]
		} else if to.Model = offer[at]; modelName(to.Model) == modelName(to.Reviewer) && !slices.Contains(ask, "reviewer") {
			ask = append(ask, "reviewer")
		}
		return s.next(to, ask[1:])
	}})
}

func (s *Settings) confirm(to HiveSet) Action {
	h, on := s.All.Hive, HiveComputer{}
	for _, c := range h.Computers {
		on = pick(c.ID == to.Device, c, on)
	}
	about := []string{"On " + on.Label + ", with " + modelName(to.Model) + ", checked by " + modelName(to.Reviewer) + ". It looks for something new every " + fmt.Sprint(to.LookMinutes) + " minutes.",
		"It works by itself, day and night, without asking first. There is no limit in money: it uses the AI accounts of that computer until somebody stops it."}
	if h.On && h.Computer != on.Label {
		about = append(about, "It stops on "+cmp.Or(h.Computer, "the computer it is on")+", and what it is working on there ends.")
	}
	if on.State != nil {
		for _, m := range []string{to.Model, to.Reviewer} {
			for _, a := range on.State.Accounts {
				if accountNames[a.Name] == maker(modelMaker(m)) && !a.Connected {
					about = append(about, accountNames[a.Name]+" is not connected on "+on.Label+" yet, so "+modelName(m)+" cannot work there. Connect it on that computer: mm, then Accounts.")
				}
			}
		}
	}
	all := *s.All
	return s.yes(pick(h.On, "Change the hive of ", "Turn on the hive of ")+s.All.Company+"?", "Yes, with my fingerprint", about, func() Action {
		return Aside{"Waiting for your fingerprint…", func(ctx context.Context) (func(), error) {
			err := s.Set(ctx, all, to)
			return func() { s.Said = pick(err == nil, pick(h.On, "The hive is changed.", "The hive is on."), "") }, err
		}}
	})
}

// modelMaker is the provider of a model, or "" when it does not say.
func modelMaker(m string) string {
	made, _, ok := strings.Cut(m, "/")
	return pick(ok, made, "")
}

func (s *Settings) Footer(width int) line {
	if s.ask != nil {
		return s.ask.footer(width)
	}
	return keys(width, [2]string{pick(s.on.kind == "set", "enter", ""), cmp.Or(map[string]string{"hive": "open its page", "on": "turn it on", "version": "look for a newer one"}[s.on.id], "change")})
}
