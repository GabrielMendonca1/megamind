package channels

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// Choice is a chat or a label in the menu of mm channels.
type Choice struct{ ID, Name string }

// State is what the menu knows without asking the provider: if the channel is
// connected, if something of it is on this computer, and what may be read.
type State struct {
	Connected, Here bool
	Allowed         []Choice
}

func (c Client) State(channel string) (s State, err error) {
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
		return s, nil
	}
	seen := map[string]bool{}
	for _, g := range all {
		if !seen[g.Chat.ID] {
			s.Allowed = append(s.Allowed, Choice(g.Chat))
		}
		seen[g.Chat.ID] = true
	}
	s.Connected = err == nil
	return s, err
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
