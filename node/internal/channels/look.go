package channels

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

// Sight is one allowed chat and what is new in it. Only opaque tags leave
// this package with it: no text, name, number or address.
type Sight struct {
	Channel, Chat string // Chat is what read_channels takes
	Project       string
	New           []Stamp // newest first
}

type Stamp struct {
	Ref string
	At  time.Time
}

const (
	lookLimit = 40 * time.Second // for one channel; a reader waits as long for the lock
	lookBack  = 20               // messages of a chat
)

// Look finds the messages that are not known yet, without a model. One sync
// serves every WhatsApp chat. A chat allowed for two projects is one, or it
// would be said twice. What one channel can not say does not hide the other.
func (r Reader) Look(ctx context.Context, known func(ref string) bool) ([]Sight, error) {
	var out []Sight
	var failed error
	for _, channel := range []string{"whatsapp", "gmail"} {
		seen, err := r.look(ctx, channel, known)
		out, failed = append(out, seen...), errors.Join(failed, err)
	}
	return out, failed
}

func (r Reader) look(ctx context.Context, channel string, known func(string) bool) ([]Sight, error) {
	root, lock, err := r.Client.lock()
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	ctx, cancel := context.WithTimeout(ctx, lookLimit)
	defer cancel()
	dir := filepath.Join(root, channel)
	all, err := grants(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var allowed []*grant
	changed := false
	for i := range all {
		g := &all[i]
		if !r.may(g.Project) || slices.ContainsFunc(allowed, func(o *grant) bool { return o.Chat.ID == g.Chat.ID }) {
			continue
		}
		if g.Key == "" {
			g.Key, changed = rand.Text(), true
		}
		allowed = append(allowed, g)
	}
	if len(allowed) == 0 {
		return nil, nil
	}
	if changed {
		if err := save(dir, all); err != nil {
			return nil, err
		}
	}
	stamps, err := r.Client.stamper(ctx, channel, dir)
	if err != nil {
		return nil, err
	}
	var out []Sight
	var failed error
	for _, g := range allowed {
		fresh, err := stamps(ctx, g.Chat.ID, func(id string) (string, bool) {
			ref := g.tag("ref", id)
			return ref, !known(ref)
		})
		if err != nil {
			failed = err // the next look tries again
			continue
		}
		out = append(out, Sight{Channel: channel, Chat: g.tag("chat", g.Chat.ID), Project: g.Project.Key, New: fresh})
	}
	if !r.Live() {
		return nil, errRead
	}
	return out, failed
}

// stamper lists what is new in one chat. want gives the tag of a message, and
// whether it is new.
type stamper func(ctx context.Context, chat string, want func(id string) (string, bool)) ([]Stamp, error)

func (c Client) stamper(ctx context.Context, channel, dir string) (stamper, error) {
	if channel == "whatsapp" {
		wa := whatsapp{dir}
		return wa.stamps, wa.sync(ctx)
	}
	g, err := c.openGmail(dir)
	if err != nil {
		return nil, err
	}
	return g.stamps, g.load()
}

func (w whatsapp) stamps(ctx context.Context, chat string, want func(string) (string, bool)) ([]Stamp, error) {
	messages, err := w.messages(ctx, chat, "", lookBack)
	var out []Stamp
	for _, m := range messages {
		at, bad := time.Parse(time.RFC3339, m.Date)
		if ref, fresh := want(m.ID); fresh && bad == nil {
			out = append(out, Stamp{ref, at})
		}
	}
	return out, err
}

// It asks for the dates of new mails, never for a header or a word.
func (g *gmail) stamps(ctx context.Context, label string, want func(string) (string, bool)) ([]Stamp, error) {
	if !googleID.MatchString(label) {
		return nil, errRead
	}
	var page struct {
		Messages []struct{ ID string } `json:"messages"`
	}
	if err := g.get(ctx, "messages", url.Values{"labelIds": {label}, "maxResults": {strconv.Itoa(lookBack)}}, &page); err != nil {
		return nil, err
	}
	var out []Stamp
	for _, m := range page.Messages {
		ref, fresh := want(m.ID)
		if !fresh || !googleID.MatchString(m.ID) {
			continue
		}
		var mail struct {
			ID     string   `json:"id"`
			Date   string   `json:"internalDate"` // milliseconds; Google's, not the sender's
			Labels []string `json:"labelIds"`
		}
		err := g.get(ctx, "messages/"+m.ID, url.Values{"format": {"minimal"}, "fields": {"id,internalDate,labelIds"}}, &mail)
		if errors.Is(err, errGone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		at, err := strconv.ParseInt(mail.Date, 10, 64)
		if err == nil && mail.ID == m.ID && slices.Contains(mail.Labels, label) {
			out = append(out, Stamp{ref, time.UnixMilli(at)})
		}
	}
	return out, nil
}
