package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"unicode"

	"megamind/node/internal/mcp"
	"megamind/node/internal/remote"
)

// Personal agents of the account (the server's MCP address, docs/one-server.md)
// and what else the account, not a company, answers.

type siteTarget struct {
	access string
	site   *remote.Site
}

// siteTargetAt is an access token for one server of the active account.
func (e *Engine) siteTargetAt(ctx context.Context, address string) (siteTarget, error) {
	e.mu.Lock()
	account := e.st.Active
	var s *Server
	if a := e.st.Accounts[account]; a != nil {
		s = a.server(address)
	}
	signedIn := s != nil && s.SignedIn
	e.mu.Unlock()
	if !signedIn {
		return siteTarget{}, ErrSignedOut
	}
	ep, err := e.at(address)
	if err != nil {
		return siteTarget{}, err
	}
	access, err := e.accessToken(ctx, account, address)
	return siteTarget{access: access, site: ep.site}, err
}

// Agents lists the personal agents and the address to connect one, of the home
// first; Others has the other servers.
func (e *Engine) Agents(ctx context.Context) (remote.AgentList, error) {
	servers := e.signedInTo()
	if len(servers) == 0 {
		return remote.AgentList{}, ErrSignedOut
	}
	lists, errs := make([]remote.AgentList, len(servers)), make([]error, len(servers))
	var waiting sync.WaitGroup
	for i, address := range servers {
		waiting.Go(func() {
			t, err := e.siteTargetAt(ctx, address)
			if err == nil {
				lists[i], err = t.site.Agents(ctx, t.access)
			}
			if lists[i].Site, errs[i] = address, err; err != nil {
				lists[i].Error = err.Error()
			}
		})
	}
	waiting.Wait()
	if len(servers) == 1 {
		return lists[0], errs[0]
	}
	lists[0].Others = lists[1:]
	return lists[0], nil
}

// AgentDisconnect ends one agent's access at a server ("" is the home); the
// others stay.
func (e *Engine) AgentDisconnect(ctx context.Context, address, id string) error {
	if servers := e.signedInTo(); address == "" && len(servers) > 0 {
		address = servers[0]
	}
	t, err := e.siteTargetAt(ctx, address)
	if err != nil {
		return err
	}
	return t.site.AgentDisconnect(ctx, t.access, id)
}

// SkillWrite publishes a skill of a company on its server, or removes it when
// files is nil.
func (e *Engine) SkillWrite(ctx context.Context, slug, name string, files map[string][]byte) error {
	e.mu.Lock()
	address := ""
	if a := e.st.Accounts[e.st.Active]; a != nil {
		if c, ok := a.company(slug); ok {
			address = c.Origin()
		}
	}
	e.mu.Unlock()
	if address == "" {
		return fmt.Errorf("this account is not in a company %q (mm companies lists them)", slug)
	}
	t, err := e.siteTargetAt(ctx, address)
	if err != nil {
		return err
	}
	err = t.site.SkillWrite(ctx, t.access, slug, name, files)
	var refused *remote.StatusError
	if !errors.As(err, &refused) {
		return err
	}
	switch refused.Code {
	case "forbidden":
		return fmt.Errorf("only an owner of %s changes its skills", slug)
	case "no_skill", "invalid_skill", "skill_in_repository":
		return errors.New(printable(refused.Message))
	}
	if refused.Status == http.StatusNotFound || refused.Status == http.StatusMethodNotAllowed {
		return fmt.Errorf("the server of %s is older than this mm and cannot receive skills yet", slug)
	}
	return err
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
}

// Skills asks each server for the skills of its own companies.
func (e *Engine) Skills(ctx context.Context, method, uri string, companies []string) (mcp.Reply, error) {
	e.mu.Lock()
	var servers []string
	of := map[string][]string{}
	if a := e.st.Accounts[e.st.Active]; a != nil {
		for _, slug := range companies {
			c, ok := a.company(slug)
			if !ok || a.serving(c) == nil {
				continue
			}
			if of[c.Origin()] == nil {
				servers = append(servers, c.Origin())
			}
			of[c.Origin()] = append(of[c.Origin()], slug)
		}
	}
	e.mu.Unlock()
	ask := func(address string) (mcp.Reply, error) {
		t, err := e.siteTargetAt(ctx, address)
		if err != nil {
			return mcp.Reply{}, err
		}
		result, failure, err := t.site.Skills(ctx, t.access, method, uri, of[address])
		return mcp.Reply{Result: result, Error: failure}, err
	}
	if len(servers) == 0 {
		return mcp.Reply{}, ErrSignedOut
	}
	if len(servers) == 1 {
		return ask(servers[0])
	}
	if uri != "" { // one company's: only its server answers
		for _, address := range servers {
			if slices.ContainsFunc(of[address], func(slug string) bool { return strings.HasPrefix(uri, "skill://"+slug+"/") }) {
				return ask(address)
			}
		}
		return ask(servers[0]) // of none of them: its answer for what does not exist
	}
	replies, errs := make([]mcp.Reply, len(servers)), make([]error, len(servers))
	var waiting sync.WaitGroup
	for i, address := range servers {
		waiting.Go(func() { replies[i], errs[i] = ask(address) })
	}
	waiting.Wait()
	return joinSkills(servers, of, replies, errs)
}

// joinSkills puts the lists of several servers in one. A server only adds
// skills of its own companies; one that failed is left out.
func joinSkills(servers []string, of map[string][]string, replies []mcp.Reply, errs []error) (mcp.Reply, error) {
	var all map[string]json.RawMessage
	rows := map[string][]json.RawMessage{"skills": nil, "resources": nil}
	for i, address := range servers {
		var one map[string]json.RawMessage
		if errs[i] != nil || replies[i].Error != nil || json.Unmarshal(replies[i].Result, &one) != nil {
			continue
		}
		if all == nil {
			all = one
		}
		for key := range rows {
			var list []json.RawMessage
			_ = json.Unmarshal(one[key], &list)
			for _, row := range list {
				var item struct{ URI string }
				if json.Unmarshal(row, &item) == nil && slices.ContainsFunc(of[address], func(slug string) bool { return strings.HasPrefix(item.URI, "skill://"+slug+"/") }) {
					rows[key] = append(rows[key], row)
				}
			}
		}
	}
	if all == nil {
		return replies[0], errs[0]
	}
	for key, list := range rows {
		if all[key] != nil {
			all[key], _ = json.Marshal(append([]json.RawMessage{}, list...))
		}
	}
	result, err := json.Marshal(all)
	return mcp.Reply{Result: result}, err
}
