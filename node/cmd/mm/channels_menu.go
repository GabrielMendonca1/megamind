package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"megamind/node/internal/channels"
)

var errLeft = errors.New("left")

// channelsMenu is mm channels for a person: each choice runs the command they
// could also have typed, after they chose the chat and the project from lists.
func channelsMenu(ctx context.Context, c channels.Client, ask *chooser, out io.Writer) error {
	fmt.Fprintln(out, "Looking at your channels…")
	if err := c.Command(ctx, nil, out); err != nil {
		fmt.Fprintln(out, err)
	}
	for ctx.Err() == nil {
		names, steps := []string{}, []func() ([]string, error){}
		add := func(name string, step func() ([]string, error)) {
			names, steps = append(names, name), append(steps, step)
		}
		for _, ch := range []struct{ id, name, item string }{{"whatsapp", "WhatsApp", "chat"}, {"gmail", "Gmail", "label"}} {
			state, err := c.State(ch.id)
			if err != nil {
				fmt.Fprintln(out, err)
			}
			switch {
			case state.Connected:
				add(ch.name+": let a project read a "+ch.item, func() ([]string, error) { return allowSteps(ctx, c, ask, out, ch.id, ch.item) })
			case !state.Here && ch.id == "whatsapp":
				add("Connect WhatsApp (shows a QR code)", func() ([]string, error) { return []string{"connect", ch.id}, nil })
			case !state.Here || ch.id == "gmail":
				add("Connect Gmail (needs the client file from Google)", func() ([]string, error) {
					file, err := ask.line("The client file of a Google Desktop app. Drag it here, or type its path:")
					if file = dropped(file); file == "" {
						return nil, err
					}
					return []string{"connect", ch.id, "--client", file}, nil
				})
			}
			if len(state.Allowed) > 0 {
				add(ch.name+": stop a "+ch.item+" from being read", func() ([]string, error) {
					at, err := ask.pick("Which "+ch.item+" may no project read any more?", choiceNames(state.Allowed))
					if at < 0 {
						return nil, err
					}
					return []string{"deny", ch.id, state.Allowed[at].ID}, nil
				})
			}
			if state.Here {
				add(ch.name+": disconnect", func() ([]string, error) {
					at, err := ask.pick("Disconnect "+ch.name+"? Its login and what mm keeps of it here are deleted.", []string{"No, keep it", "Yes, disconnect"})
					if at != 1 {
						return nil, err
					}
					return []string{"disconnect", ch.id}, nil
				})
			}
		}
		at, err := ask.pick("What do you want to do?", append(names, "Leave"))
		if err != nil || at < 0 || at == len(steps) {
			return leaving(err)
		}
		args, err := steps[at]()
		if errors.Is(err, errLeft) {
			return nil
		} else if err == nil && args != nil {
			err = c.Command(ctx, args, out)
		}
		if err != nil {
			fmt.Fprintln(out, err)
		}
	}
	return nil
}

func leaving(err error) error {
	if errors.Is(err, errLeft) {
		return nil
	}
	return err
}

func allowSteps(ctx context.Context, c channels.Client, ask *chooser, out io.Writer, channel, item string) ([]string, error) {
	projects := slices.SortedFunc(slices.Values(c.Projects), func(a, b channels.Project) int {
		return strings.Compare(a.Company+"/"+a.Key, b.Company+"/"+b.Key)
	})
	if len(projects) == 0 {
		return nil, errors.New("no project has a folder on this computer yet: open one in the Megamind app, or use mm map")
	}
	fmt.Fprintf(out, "Reading your %ss. This takes a moment…\n", item)
	chats, err := c.Chats(ctx, channel)
	if err != nil {
		return nil, err
	} else if len(chats) == 0 {
		return nil, fmt.Errorf("there is no %s yet", item)
	}
	chat, err := ask.pick("Which "+item+"?", choiceNames(chats))
	if chat < 0 {
		return nil, err
	}
	names := []string{}
	for _, p := range projects {
		names = append(names, p.Company+"/"+p.Key)
	}
	at, err := ask.pick("Which project may read “"+choiceNames(chats)[chat]+"”?", names)
	if at < 0 {
		return nil, err
	}
	return []string{"allow", channel, chats[chat].ID, "--project", projects[at].Key, "--company", projects[at].Company}, nil
}

// choiceNames adds the ID where the name alone does not say which one it is.
func choiceNames(all []channels.Choice) []string {
	count, names := map[string]int{}, []string{}
	for _, x := range all {
		count[x.Name]++
	}
	for _, x := range all {
		name := x.Name
		if strings.TrimSpace(name) == "" {
			name = x.ID
		} else if count[x.Name] > 1 {
			name += "  (" + x.ID + ")"
		}
		names = append(names, name)
	}
	return names
}

// dropped is the path of a file dragged into a terminal, which quotes it.
func dropped(path string) string {
	if n := len(path); n > 1 && (path[0] == '\'' || path[0] == '"') && path[n-1] == path[0] {
		return path[1 : n-1]
	} else if strings.HasPrefix(path, "/") {
		return strings.ReplaceAll(path, `\`, "")
	}
	return path
}
