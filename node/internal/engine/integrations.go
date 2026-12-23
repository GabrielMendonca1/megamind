package engine

import (
	"context"

	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

// Personal agents of the account (the server's MCP address, docs/one-server.md)
// and what else the account, not a company, answers.

type siteTarget struct {
	access string
	site   *remote.Site
}

func (e *Engine) siteTarget(ctx context.Context) (siteTarget, error) {
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	if account == "" {
		return siteTarget{}, ErrSignedOut
	}
	_, site, err := e.issuer()
	if err != nil {
		return siteTarget{}, err
	}
	access, err := e.accessToken(ctx, account)
	if err != nil {
		return siteTarget{}, err
	}
	return siteTarget{access: access, site: site}, nil
}

// Agents lists the personal agents and the address to connect one.
func (e *Engine) Agents(ctx context.Context) (remote.AgentList, error) {
	t, err := e.siteTarget(ctx)
	if err != nil {
		return remote.AgentList{}, err
	}
	return t.site.Agents(ctx, t.access)
}

// AgentDisconnect ends one agent's access; the others stay.
func (e *Engine) AgentDisconnect(ctx context.Context, id string) error {
	t, err := e.siteTarget(ctx)
	if err != nil {
		return err
	}
	return t.site.AgentDisconnect(ctx, t.access, id)
}

// Skills asks the server for the skills of these companies.
func (e *Engine) Skills(ctx context.Context, method, uri string, companies []string) (mcp.Reply, error) {
	t, err := e.siteTarget(ctx)
	if err != nil {
		return mcp.Reply{}, err
	}
	result, failure, err := t.site.Skills(ctx, t.access, method, uri, companies)
	return mcp.Reply{Result: result, Error: failure}, err
}
