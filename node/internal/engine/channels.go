package engine

import (
	"megamind/node/internal/channels"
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
