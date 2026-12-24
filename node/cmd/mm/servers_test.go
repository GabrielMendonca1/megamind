package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"megamind/node/internal/engine"
	"megamind/node/internal/fake"
	"megamind/node/internal/remote"
)

// The CLI against a running mm with two servers: every list says where each
// thing belongs, and one server can be left. With one, the output is the old one.
func TestCommandsWithTwoServers(t *testing.T) {
	const second = "acc_bbbbbbbbbbbbbbbbbbbb"
	a, b := fake.New(), fake.New()
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	a.Names["lumen"], b.Names["omni"] = "Lumen", "Omni"
	a.Members[docAcc], b.Members[second] = []string{"lumen"}, []string{"omni"}
	a.Agents = map[string][]map[string]any{docAcc: {{"id": "one", "name": "Claude", "alias": "duet"}}}
	b.Agents = map[string][]map[string]any{second: {{"id": "one", "name": "Claude", "alias": "duet"}}}
	startDaemon(t, a)
	said := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := run(args, &out); err != nil && !errors.Is(err, errNotReady) {
			t.Fatalf("mm %v: %v", args, err)
		}
		return out.String()
	}
	browser := func(site *fake.Server, account string) {
		// The daemon opens the browser; the fixture is the person in it.
		loginBrowser = func(u string) error { go func() { _ = site.Authorize(account, u) }(); return nil }
	}
	browser(a, docAcc)
	said("login", a.URL)
	if out := said("status"); !strings.Contains(out, "Site:       "+a.URL+"\n") || strings.Contains(out, "Servers:") || strings.Contains(out, " em ") {
		t.Fatalf("one server:\n%s", out)
	}
	if out := said("companies"); strings.Contains(out, a.URL) {
		t.Fatalf("one server:\n%s", out)
	}

	if out := said("home"); !strings.HasPrefix(out, "No server: ") || !strings.Contains(out, "stay on this computer") {
		t.Fatalf("mm chose a home: %q", out)
	}
	if out := said("status"); !strings.Contains(out, "stay on this computer (mm home ADDRESS") {
		t.Fatalf("status does not say where personal sessions are:\n%s", out)
	}
	said("home", a.URL)

	browser(b, second)
	out := said("login", strings.TrimPrefix(b.URL, "https://"))
	if !strings.Contains(out, "Signed in to "+b.URL+" as ") || !strings.Contains(out, second+"@example.test") || !strings.Contains(out, "mm logout "+b.URL) {
		t.Fatalf("login:\n%s", out)
	}
	hostA, hostB := strings.TrimPrefix(a.URL, "https://"), strings.TrimPrefix(b.URL, "https://")
	out = said("status")
	for _, want := range []string{"Servers:    " + a.URL, second + "@example.test", "personal sessions", "Personal em " + hostA, "Omni em " + hostB} {
		if !strings.Contains(out, want) {
			t.Fatalf("status lacks %q:\n%s", want, out)
		}
	}
	if out = said("companies"); !strings.Contains(out, "auto_open=projects) at "+b.URL) || !strings.Contains(out, "auto_open=projects) at "+a.URL) {
		t.Fatalf("companies:\n%s", out)
	}
	if out = said("home"); out != a.URL+"\n" {
		t.Fatalf("home: %q", out)
	}

	var list integrationList
	if err := json.Unmarshal([]byte(said("integrations", "--json")), &list); err != nil {
		t.Fatal(err)
	}
	urls := map[string]string{}
	for _, it := range list.Integrations {
		urls[it.Name] = it.URL
	}
	for name, url := range map[string]string{"agents": a.URL + "/mcp", "agents@" + hostB: b.URL + "/mcp", "agent-one@" + hostA: "", "agent-one@" + hostB: ""} {
		if got, ok := urls[name]; !ok || got != url {
			t.Fatalf("integrations: %q is %q in %v", name, got, urls)
		}
	}
	if len(list.Account.Companies) != 2 || list.Account.Companies[1].Server != b.URL {
		t.Fatalf("%+v", list.Account)
	}
	var out2 bytes.Buffer
	if err := run([]string{"integrations", "disconnect", "claude"}, &out2); err == nil || !strings.Contains(err.Error(), "agent-one@"+hostB) {
		t.Fatalf("two agents with one name: %v", err)
	}
	if out = said("integrations", "connect", "agents@"+hostB, "--no-wait"); !strings.Contains(out, b.URL+"/mcp") || strings.Contains(out, a.URL) {
		t.Fatalf("connect:\n%s", out)
	}
	said("integrations", "disconnect", "agent-one@"+hostB)
	if len(b.Agents[second]) != 0 || len(a.Agents[docAcc]) != 1 {
		t.Fatalf("ended the wrong one: %v %v", a.Agents, b.Agents)
	}

	if out = said("logout", a.URL); !strings.Contains(out, "mm home") {
		t.Fatalf("leaving home says nothing:\n%s", out)
	}
	if out = said("status"); !strings.Contains(out, "mm home") {
		t.Fatalf("no home:\n%s", out)
	}
	said("home", hostB)
	if out = said("home"); out != b.URL+"\n" {
		t.Fatalf("home: %q", out)
	}
	if out = said("home", "none"); !strings.HasPrefix(out, "No server: ") {
		t.Fatalf("home none: %q", out)
	}
	if err := run([]string{"logout", a.URL}, &out2); err == nil {
		t.Fatal("left a server twice")
	}
	if out = said("logout"); !strings.Contains(out, "Signed out. Agent company files removed.") {
		t.Fatalf("logout:\n%s", out)
	}
}

// One server that needs a sign-in: its company says which address, the others
// are ready, and Entrar (mm login) is offered.
func TestOneServerNeedsASignIn(t *testing.T) {
	in := doctorInput{daemonUp: true, status: engine.StatusView{SignedIn: true, Home: "https://a.example", Account: &remote.Identity{ID: "acc", Email: "g@example.com"},
		Servers: []engine.ServerView{{Site: "https://a.example", SignedIn: true}, {Site: "https://b.example"}}},
		companies: []engine.CompanyView{{Slug: "arca", Name: "ARCA", Origin: "https://a.example", Enrolled: true, Stream: "sse"}, {Slug: "omni", Name: "Omni", Origin: "https://b.example", Enrolled: true}}}
	r := diagnose(in)
	if r.State != stateSignedOut || r.Action != actionSignIn || r.Command != "mm login https://b.example" || !strings.Contains(r.Message, "Omni") || !r.SignedIn {
		t.Fatalf("%+v", r)
	}
	if r.Companies[0].State != stateReady || r.Companies[1].State != stateSignedOut {
		t.Fatalf("%+v", r.Companies)
	}
	a := accountFrom(in)
	if a.State != "connected" || a.Next != "mm login https://b.example" || !slices.Equal(a.Actions, []string{"login"}) || !strings.Contains(a.Summary, "Omni") {
		t.Fatalf("%+v", a)
	}
	if line := accountLine(a, nil); line != "Conta: g@example.com · empresas: ARCA em a.example, Omni em b.example · próximo: mm login https://b.example" {
		t.Fatalf("%q", line)
	}
	in.company = "arca"
	if r = diagnose(in); r.State != stateReady {
		t.Fatalf("%+v", r)
	}
}
