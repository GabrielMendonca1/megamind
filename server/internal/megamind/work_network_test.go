//go:build testing

package megamind_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

type networkNode struct{ Person, Project, Worker string }

type network struct {
	People   []struct{ ID, Name string }
	Projects []struct{ Project string }
	Links    []struct {
		From, To networkNode
		Count    int
		At       string
	}
	Sources []struct {
		Channel, Project, Person string
		Count                    int
	}
	raw string
}

func (a *omniTestAPI) network(t *testing.T, credential string) (n network) {
	t.Helper()
	w := a.request("GET", "/api/omni/person/work", credential, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &n))
	n.raw = strings.TrimSpace(w.Body.String())
	for _, l := range n.Links { // each end has a name
		for _, id := range []string{l.From.Person, l.To.Person} {
			require.Contains(t, n.raw, `"id":"`+id+`"`)
		}
	}
	return n
}

// said is each link in a line: ana/shop > bob/site 2.
func (n network) said(names map[string]string) []string {
	out := []string{}
	node := func(e networkNode) string {
		return strings.TrimSuffix(names[e.Person]+"/"+e.Project+"/"+names[e.Worker], "/")
	}
	for _, l := range n.Links {
		out = append(out, fmt.Sprintf("%s > %s %d", node(l.From), node(l.To), l.Count))
	}
	return out
}

func (n network) used(names map[string]string) []string {
	out := []string{}
	for _, s := range n.Sources {
		out = append(out, fmt.Sprintf("%s %s/%s %d", s.Channel, names[s.Person], s.Project, s.Count))
	}
	return out
}

func (a *omniTestAPI) project(t *testing.T, key, owner string) {
	t.Helper()
	projects, err := a.app.FindCollectionByNameOrId("mm_projects")
	require.NoError(t, err)
	r := core.NewRecord(projects)
	r.Load(map[string]any{"key": key, "title": key, "status": "active", "synced_at": time.Now(), "private_owner": owner})
	require.NoError(t, a.app.Save(r))
}

// networkCase is a company of three with two projects all see, and one that
// only ana does.
type networkCase struct {
	*people
	names map[string]string
}

func newNetworkCase(t *testing.T) *networkCase {
	p := newPeople(t)
	p.project(t, "shop", "")
	p.project(t, "site", "")
	p.project(t, "vault", p.user.Id)
	return &networkCase{p, map[string]string{p.user.Id: "ana", p.bobID: "bob"}}
}

func (c *networkCase) says(credential string) []string {
	c.t.Helper()
	return c.network(c.t, credential).said(c.names)
}

func TestNetworkCountsWhatPeopleWrote(t *testing.T) {
	c := newNetworkCase(t)
	anaShop, anaSite, bobSite := c.session(c.ana, "project_id", "shop"), c.session(c.ana, "project_id", "site"), c.session(c.bob, "project_id", "site")
	require.Empty(t, c.says(c.eve))
	require.Contains(t, c.network(t, c.eve).raw, `"links":[]`)
	require.Contains(t, c.network(t, c.eve).raw, `"sources":[]`)

	c.send(t, c.ana, anaShop, map[string]any{"to": bobSite, "body": "one"})
	c.send(t, c.ana, anaShop, map[string]any{"to": bobSite, "body": "two"})
	c.send(t, c.ana, anaShop, map[string]any{"to": "@bob", "body": "three", "project": "site"})
	ask := c.delegate(t, c.ana, anaShop, map[string]any{"to": "@bob", "title": "four", "body": "please", "project": "site"})
	c.send(t, c.bob, bobSite, map[string]any{"to": anaShop, "body": "one back"})
	c.send(t, c.ana, anaShop, map[string]any{"to": anaSite, "body": "to my other project"})

	// None of these is something a person wrote to another.
	require.NotContains(t, c.mcpCall(c.bob, "reply_request", map[string]any{"session_id": bobSite, "id": ask["id"], "status": "done", "result": "done"}).Body.String(), `"isError":true`)
	second := c.session(c.ana, "project_id", "shop")
	c.send(t, c.ana, anaShop, map[string]any{"to": second, "body": "in the same project"})
	c.tool(t, c.bob, "claim_area", map[string]any{"session_id": bobSite, "task": "api", "areas": []string{"server/"}, "mode": "shared"})
	c.tool(t, c.ana, "claim_area", map[string]any{"session_id": anaSite, "task": "api too", "areas": []string{"server/"}, "mode": "shared"})
	require.Equal(t, "1", c.text("SELECT CAST(count(*) AS TEXT) FROM items WHERE json_extract(data, '$.notice') = 1"), "Megamind told bob of the overlap")
	c.tool(t, c.ana, "send_message", map[string]any{"session_id": anaShop, "to": "board", "body": "for all"})

	want := []string{"ana/shop > bob/site 4", "ana/shop > ana/site 1", "bob/site > ana/shop 1"}
	for name, credential := range map[string]string{"ana": c.ana, "bob": c.bob, "eve": c.eve} {
		require.ElementsMatch(t, want, c.says(credential), name)
	}
	require.Equal(t, "ana/shop > bob/site 4", c.says(c.eve)[0], "the most first")
	require.Equal(t, "just now", c.network(t, c.eve).Links[0].At)

	_, err := c.app.DB().NewQuery("UPDATE items SET created = {:at} WHERE body IN ('one', 'one back')").Bind(dbx.Params{"at": time.Now().Add(-8 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05.000Z")}).Execute()
	require.NoError(t, err)
	_, err = c.app.DB().NewQuery("UPDATE items SET created = {:at} WHERE from_person = {:ana} AND body != 'one'").Bind(dbx.Params{"ana": c.user.Id, "at": time.Now().Add(-125 * time.Second).UTC().Format("2006-01-02 15:04:05.000Z")}).Execute()
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"ana/shop > bob/site 3", "ana/shop > ana/site 1"}, c.says(c.eve), "7 days")
	require.Equal(t, "2m", c.network(t, c.eve).Links[0].At)
}

func (a *omniTestAPI) text(q string) (out string) {
	_ = a.app.DB().NewQuery(q).Row(&out)
	return out
}

// Whoever does not see a project gets, byte for byte, the answer they would get
// if nobody had ever worked in it.
func TestNetworkPrivateProjectLeavesNoTrace(t *testing.T) {
	c := newNetworkCase(t)
	anaShop, bobSite := c.session(c.ana, "project_id", "shop"), c.session(c.bob, "project_id", "site")
	c.send(t, c.ana, anaShop, map[string]any{"to": bobSite, "body": "open"})
	before := c.network(t, c.eve).raw

	vault := c.session(c.ana, "project_id", "vault")
	write := func(from, to, person, project string) {
		author := c.user.Id
		if from == bobSite {
			author = c.bobID
		}
		c.seedItem(t, "message", "", map[string]any{"from_person": author, "from_session": from, "to_person": person, "to_session": to, "project": project, "body": "secret",
			"expires_at": time.Now().Add(time.Hour), "client_id": uuid.NewString()})
	}
	write(vault, bobSite, c.bobID, "vault")
	write(vault, "", c.bobID, "site")
	write(vault, anaShop, c.user.Id, "vault")
	write(anaShop, "", c.bobID, "vault") // for a person, in a project only the sender sees
	write(anaShop, bobSite, c.bobID, "vault")
	write(bobSite, vault, c.user.Id, "site")
	c.seedItem(t, "note", "", map[string]any{"place": "board", "project": "vault", "from_person": c.user.Id, "body": "x", "data": map[string]any{"worker": "aaaaaaaaaaaaaaa", "to": "bbbbbbbbbbbbbbb"}})
	c.seedItem(t, "ask", "", map[string]any{"place": "board", "project": "vault", "from_person": c.user.Id, "state": "in_progress", "updated": time.Now(), "title": "Secret task",
		"data": map[string]any{"workers": true, "sources": []any{map[string]any{"channel": "gmail", "ref": ref(1), "at": time.Now().UTC().Format("2006-01-02 15:04:05.000Z")}}}})
	// Without a project at one end there is none to see: it is between the two.
	write("", "", c.bobID, "")
	write(uuid.NewString(), bobSite, c.bobID, "shop") // of a session nobody knows

	require.Equal(t, before, c.network(t, c.eve).raw)

	bobs := c.network(t, c.bob)
	require.ElementsMatch(t, []string{"ana/ > bob/site 3", "ana/shop > bob/site 2", "bob/site > ana/ 1", "ana/shop > bob/ 1", "ana/ > bob/ 1"}, bobs.said(c.names), "he knows what he wrote and got, and not where it came from")
	require.NotContains(t, bobs.raw, "vault")
	require.Empty(t, bobs.Sources)

	anas := c.network(t, c.ana)
	require.Contains(t, anas.said(c.names), "ana/vault > bob/site 2")
	require.Contains(t, anas.said(c.names), "ana/vault > ana/shop 1")
	require.Contains(t, anas.said(c.names), "bob/site > ana/vault 1")
	require.Equal(t, []string{"gmail ana/vault 1"}, anas.used(c.names))
}

// A session its owner keeps hidden is not on the map of anybody else.
func TestNetworkHiddenSession(t *testing.T) {
	c := newNetworkCase(t)
	hidden, bobSite := c.session(c.ana, "project_id", "shop"), c.session(c.bob, "project_id", "site")
	c.send(t, c.ana, hidden, map[string]any{"to": bobSite, "body": "x"})
	c.send(t, c.bob, bobSite, map[string]any{"to": hidden, "body": "y"})
	require.Len(t, c.says(c.eve), 2)
	_, err := c.app.DB().NewQuery("UPDATE mm_agents SET hidden = 1 WHERE session_id = {:s}").Bind(dbx.Params{"s": hidden}).Execute()
	require.NoError(t, err)
	require.Empty(t, c.says(c.eve))
	require.ElementsMatch(t, []string{"ana/ > bob/site 1", "bob/site > ana/ 1"}, c.says(c.bob))
	require.ElementsMatch(t, []string{"ana/shop > bob/site 1", "bob/site > ana/shop 1"}, c.says(c.ana))
}

func TestNetworkOfWorkers(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.com")
	task := c.start(reads("A"), reads("B"))
	runs := c.begun()
	first, second := c.opens(runs["A"]), c.opens(runs["B"])
	names := map[string]string{c.user.Id: "ana", worker(runs["A"]): "A", worker(runs["B"]): "B"}
	c.direct(first, worker(runs["B"]), "Totals live in sum.go")
	c.direct(first, worker(runs["B"]), "And in tax.go")
	c.direct(second, worker(runs["A"]), "Seen")
	c.direct(second, "board", "The tests need Go 1.26")
	c.call("correct_workers", map[string]any{"task": task, "text": "In cents"})
	want := []string{"ana/mainframe/A > ana/mainframe/B 2", "ana/mainframe/B > ana/mainframe/A 1"}
	require.Equal(t, want, c.network(t, c.credential).said(names))
	require.Equal(t, want, c.network(t, b.credential).said(names))
	require.NotContains(t, c.network(t, b.credential).raw, "sum.go")
	c.private("mainframe")
	require.Equal(t, want, c.network(t, c.credential).said(names))
	hidden := c.network(t, b.credential)
	require.Empty(t, hidden.Links)
	require.NotContains(t, hidden.raw, worker(runs["A"]))
	require.NotContains(t, hidden.raw, c.user.Id)
}

func TestNetworkSources(t *testing.T) {
	c := newWorkCase(t)
	b := reviewPeer(c, "bob@example.com")
	start := func(sources ...any) string {
		return c.call("start_workers", map[string]any{"project": "mainframe", "goal": "Answer", "workers": []any{reads("A")}, "sources": sources})["task"].(string)
	}
	task := start(source("whatsapp", 1), source("whatsapp", 2), source("gmail", 3))
	start(source("whatsapp", 1))
	names := map[string]string{c.user.Id: "ana"}
	want := []string{"whatsapp ana/mainframe 3", "gmail ana/mainframe 1"}
	for _, credential := range []string{c.credential, b.credential} {
		got := c.network(t, credential)
		require.Equal(t, want, got.used(names))
		require.NotContains(t, got.raw, "ref_")
		require.Contains(t, got.raw, `"id":"`+c.user.Id+`"`)
	}
	_, err := c.app.DB().NewQuery("UPDATE items SET data = json_set(data, '$.sources[0].at', '2020-01-01 00:00:00.000Z') WHERE id = {:id}").Bind(dbx.Params{"id": task}).Execute()
	require.NoError(t, err)
	require.Equal(t, []string{"whatsapp ana/mainframe 2", "gmail ana/mainframe 1"}, c.network(t, b.credential).used(names), "one was named long ago")
	c.private("mainframe")
	require.Empty(t, c.network(t, b.credential).Sources)
	require.Equal(t, []string{"whatsapp ana/mainframe 2", "gmail ana/mainframe 1"}, c.network(t, c.credential).used(names))
}

// A busy week, in one question for the links and with an end to the answer.
func TestNetworkOfABusyWeek(t *testing.T) {
	c := newNetworkCase(t)
	anaShop, bobSite, vault := c.session(c.ana, "project_id", "shop"), c.session(c.bob, "project_id", "site"), c.session(c.ana, "project_id", "vault")
	seed := func(q string) {
		t.Helper()
		_, err := c.app.DB().NewQuery("WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n < 5000) INSERT INTO items (id, kind, place, project, client_id, from_person, from_session, to_person, to_session, data, created, updated) " + q).
			Bind(dbx.Params{"ana": c.user.Id, "bob": c.bobID, "shop": anaShop, "site": bobSite, "vault": vault, "now": time.Now().UTC().Format("2006-01-02 15:04:05.000Z")}).Execute()
		require.NoError(t, err)
	}
	quick := func() network {
		t.Helper()
		began := time.Now()
		out := c.network(t, c.eve)
		took := time.Since(began)
		t.Log(took)
		require.Less(t, took, 5*time.Second) // some 50 ms; the race detector on a busy machine takes 30 times that
		return out
	}
	queries := countQueries(t, c.omniTestAPI)
	quick()
	few, _ := queries.take()
	seed("SELECT printf('m%014d', n), 'message', '', 'shop', printf('week-%d', n), {:ana}, IIF(n % 5 = 0, {:vault}, {:shop}), {:bob}, {:site}, '{}', {:now}, {:now} FROM rows")
	require.Equal(t, []string{"ana/shop > bob/site 4000"}, quick().said(c.names))
	many, by := queries.take()
	require.Equal(t, few, many, "%v", by)

	// More hidden links than the answer holds, each with more messages: what is
	// shown is the same.
	seed("SELECT printf('v%014d', n), 'note', 'board', 'vault', '', {:ana}, '', '', '', json_object('worker', printf('a%014d', n % 1000), 'to', 'bbbbbbbbbbbbbbb'), {:now}, {:now} FROM rows")
	require.Equal(t, []string{"ana/shop > bob/site 4000"}, quick().said(c.names))
	seed("SELECT printf('w%014d', n), 'note', 'board', 'site', '', {:ana}, '', '', '', json_object('worker', printf('a%014d', n), 'to', 'bbbbbbbbbbbbbbb'), {:now}, {:now} FROM rows")
	all := quick()
	require.Len(t, all.Links, 500)
	require.Equal(t, 4000, all.Links[0].Count, "the most stay")
}
