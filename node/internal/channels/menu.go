package channels

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

// Choice is a chat or a label on the page of mm channels.
type Choice struct{ ID, Name string }

// State is what is known without asking the provider: if the channel is
// connected, if something of it is on this computer, and what may be read.
type State struct {
	Connected, Here bool
	Allowed         []Allowed
}

type Allowed struct {
	Choice
	Projects []Project // that may read it
}

// State has an error when the channel is here and does not work: the phone
// signed it out, its program is gone, or a sign-in was interrupted.
func (c Client) State(ctx context.Context, channel string) (s State, err error) {
	root, lock, err := c.lock()
	if err != nil {
		return s, err
	}
	defer lock.Unlock()
	dir := filepath.Join(root, channel)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	s.Here = true
	all, err := grants(dir)
	if errors.Is(err, os.ErrNotExist) {
		if channel == "gmail" { // a sign-in that never ended can begin again as it is
			return State{}, nil
		}
		return s, errLogin
	}
	for _, g := range all {
		i := slices.IndexFunc(s.Allowed, func(a Allowed) bool { return a.ID == g.Chat.ID })
		if i < 0 {
			i, s.Allowed = len(s.Allowed), append(s.Allowed, Allowed{Choice: Choice(g.Chat)})
		}
		s.Allowed[i].Projects = append(s.Allowed[i].Projects, g.Project)
	}
	if err == nil && channel == "whatsapp" {
		err = whatsapp{dir}.status(ctx)
	} else if err == nil {
		var g *gmail
		if g, err = c.openGmail(dir); err == nil {
			err = g.load()
		}
	}
	s.Connected = err == nil
	return s, err
}

// SignedOut says that the login has to be made again, after a disconnect.
func SignedOut(err error) bool { return errors.Is(err, errLogin) || errors.Is(err, errRevoked) }

// GoogleFile says what is wrong with the client file of a Google desktop app.
func GoogleFile(file string) error {
	_, err := readDesktop(file)
	return err
}

// Chats are all the chats or labels of a connected channel, for the person to
// choose from. No Agent tool gets to this list.
func (c Client) Chats(ctx context.Context, channel string) ([]Choice, error) {
	root, lock, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	dir, chats := filepath.Join(root, channel), []chat(nil)
	if channel == "whatsapp" {
		wa := whatsapp{dir}
		if err := wa.status(ctx); err != nil {
			return nil, err
		}
		if chats, err = wa.chats(ctx); err != nil {
			return nil, err
		}
	} else {
		g, err := c.openGmail(dir)
		if err != nil {
			return nil, err
		}
		if err := g.load(); err != nil {
			return nil, err
		}
		box, err := g.list(ctx, "", "", 0)
		if err != nil {
			return nil, err
		}
		chats = box.labels
	}
	var out []Choice
	for _, ch := range chats {
		out = append(out, Choice(ch))
	}
	return out, nil
}
