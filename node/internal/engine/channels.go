package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"megamind/node/internal/channels"
	"megamind/node/internal/fsx"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
)

// LocalChannels takes one snapshot of this computer's account and project
// maps. A channel command never needs a hub call, even to find a project.
func LocalChannels(layout paths.Layout) (channels.Client, error) {
	st, err := loadState(layout.StateFile())
	if err != nil {
		return channels.Client{}, err
	}
	account, a := st.active()
	c := channels.Client{Layout: layout, Account: account}
	if account == "" {
		return c, nil
	}
	if a == nil || !a.SignedIn {
		return channels.Client{}, ErrSignedOut
	}
	for _, company := range a.Companies {
		site := company.Origin()
		s, p := a.signedInAt(site), a.Prefs[company.Slug]
		if site == "" || s == nil || s.Identity.ID == "" || p == nil || p.Server != site {
			continue
		}
		for key, folder := range p.Projects {
			if folder != "" {
				c.Projects = append(c.Projects, channels.Project{Server: site, Person: s.Identity.ID, Company: company.Slug, Key: key})
			}
		}
	}
	return c, nil
}

// channelSession is for the person's own session in a mapped project, not a
// team checkout, a delegated session or one opened by a company command.
// Nothing here needs a hub call, including the check after a provider read.
func (e *Engine) channelSession(ctx context.Context, id string) *channels.Reader {
	s, err := e.findSession(ctx, id)
	if err != nil || s.project == "" || s.company == "" || s.isChild() || within(s.in.Cwd, e.teamsDir()) {
		return nil
	}
	e.mu.Lock()
	b, err := e.bindingLocked(s.account, s.company)
	if err != nil || b.dev != s.credentials[s.company].device {
		e.mu.Unlock()
		return nil
	}
	site := b.dev.Company.Origin()
	a := e.st.Accounts[s.account]
	person, prefs := a.signedInAt(site).Identity.ID, a.Prefs[s.company]
	mapped := prefs != nil && prefs.Server == site
	e.mu.Unlock()
	live := func() bool {
		account, company, project, _ := e.sessionRouting(s.in.Cwd)
		if account != s.account || company != s.company || project != s.project {
			return false
		}
		e.mu.Lock()
		now, err := e.bindingLocked(s.account, s.company)
		e.mu.Unlock()
		e.sessions.mu.Lock()
		defer e.sessions.mu.Unlock()
		// A task can outlive its launch arguments on a reload. Its opener
		// gets the last answer automatically (session_results.go).
		for _, task := range e.sessions.started {
			if task.Child == id {
				return false
			}
		}
		return err == nil && now == b && e.sessions.all[id] == s && !s.shellChild()
	}
	if !mapped || site == "" || person == "" || !live() {
		return nil
	}
	return &channels.Reader{Client: channels.Client{Layout: e.opt.Layout, Account: s.account},
		Project: channels.Project{Server: site, Person: person, Company: s.company, Key: s.project}, Live: live}
}

// MCPChannels exposes just the two operations, never the provider client.
func (e *Engine) MCPChannels(ctx context.Context, id string) *mcp.ChannelSession {
	r := e.channelSession(ctx, id)
	if r == nil {
		return nil
	}
	return &mcp.ChannelSession{Company: r.Project.Company, Project: r.Project.Key,
		Read: func(ctx context.Context, q mcp.ChannelRequest) (any, error) {
			page, err := r.Read(ctx, channels.Request(q))
			if err == nil && len(page.Items) > 0 {
				err = e.keepChannelsPrivate(id)
			}
			if err != nil || !r.Live() {
				return nil, errChannelsUnavailable
			}
			return page, nil
		},
		Issued: func(raw json.RawMessage) bool {
			var sources []channels.Source
			return json.Unmarshal(raw, &sources) == nil && r.Issued(sources)
		},
	}
}

var errChannelsUnavailable = errors.New("cannot show channels in this session")

// A client can include even a partial quote in a later answer, a note or
// its next title. Never rely on finding the same words again. The empty
// marker outlives reloads, restarts and revocation, as the conversation can.
func (e *Engine) channelMarker(id string) string {
	return filepath.Join(e.opt.Layout.State, "channel-sessions", id)
}

func (e *Engine) readChannelsBefore(id string) bool {
	_, err := os.Lstat(e.channelMarker(id))
	return !errors.Is(err, os.ErrNotExist)
}

// Do not give out even a chat name until its session is private.
func (e *Engine) keepChannelsPrivate(id string) error {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	s := e.sessions.all[id]
	if s == nil {
		return ErrSessionNotFound
	}
	file := e.channelMarker(id)
	if s.channelPrivate {
		// An unreadable marker also suppresses exports, but it is not
		// proof that a new read will stay private across restarts.
		if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() {
			return nil
		}
	}
	if err := fsx.ProtectDir(filepath.Dir(file)); err != nil {
		return err
	}
	if err := fsx.WriteFile(file, nil); err != nil {
		return err
	}
	s.channelPrivate, s.note = true, ""
	for _, req := range e.sessions.transcripts {
		if req.target == s {
			e.finishTranscriptLocked(req, transcriptResult{err: ErrNotYourSession})
		}
	}
	return nil
}
