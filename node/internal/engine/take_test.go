package engine

import (
	"slices"
	"testing"

	"megamind/node/internal/remote"
)

// A server that does not answer keeps its devices, but one that was being
// removed when mm stopped is removed, whoever answers.
func TestTakeFinishesARemovalWhileItsServerIsAway(t *testing.T) {
	const here, away = "https://one.example", "https://two.example"
	company := func(slug, site string) remote.Company {
		return remote.Company{Slug: slug, MCPURL: site + "/mcp/" + slug, APIPrefix: "/api/" + slug}
	}
	acme, globex, initech := company("acme", here), company("globex", away), company("initech", away)
	a := &Account{
		Servers:   []*Server{{Site: here, SignedIn: true}, {Site: away, SignedIn: true}},
		Companies: []remote.Company{acme, globex, initech},
		Devices:   map[string]*Device{"acme": {Company: acme}, "globex": {Company: globex}, "initech": {Company: initech, Retired: true}},
	}
	stale, _ := a.take(map[string]listing{here: {companies: []remote.Company{acme}}})
	if !slices.Equal(stale, []string{"initech"}) {
		t.Fatalf("to remove: %v, want only the retired one", stale)
	}
	if len(a.Companies) != 3 {
		t.Fatalf("a server that did not answer lost its companies: %v", a.Companies)
	}
}
