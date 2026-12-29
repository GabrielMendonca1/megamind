package engine

import (
	"context"
	"encoding/json"

	"megamind/node/internal/channels"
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
			return r.Read(ctx, channels.Request(q))
		},
		Issued: func(raw json.RawMessage) bool {
			var sources []channels.Source
			return json.Unmarshal(raw, &sources) == nil && r.Issued(sources)
		},
	}
}
