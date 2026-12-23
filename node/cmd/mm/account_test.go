package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
)

func TestAccountStates(t *testing.T) {
	id := &remote.Identity{ID: "acc", Email: "g@example.com", Name: "Gabriel"}
	companies := []engine.CompanyView{{Slug: "omni", Name: "Omni", Enrolled: true, Stream: "sse"}, {Slug: "arca", Name: "ARCA", Enrolled: true, Stream: "sse"}}
	items := []integrationItem{{Title: "Duet", State: "connected"}, {Title: "Codex", State: "connected"}, {Title: "Muse", State: "unavailable"}}
	for _, tc := range []struct {
		name  string
		in    doctorInput
		state string
		next  string
		line  string
	}{
		{"none", doctorInput{daemonUp: true}, "none", "mm login", "Sem conta · empresas: nenhuma · integrações: Duet, Codex · próximo: mm login"},
		{"signed out", doctorInput{daemonUp: true, status: engine.StatusView{Account: id}, companies: companies}, "signed_out", "mm login",
			"Conta desconectada (g@example.com) · empresas: Omni, ARCA · integrações: Duet, Codex · próximo: mm login"},
		{"ready", doctorInput{daemonUp: true, status: engine.StatusView{Account: id, SignedIn: true}, companies: companies}, "connected", "",
			"Conta: Gabriel <g@example.com> · empresas: Omni, ARCA · integrações: Duet, Codex · tudo pronto"},
		{"personal", doctorInput{daemonUp: true, status: engine.StatusView{Account: id, SignedIn: true}}, "connected", "",
			"Conta: Gabriel <g@example.com> · empresas: nenhuma · integrações: Duet, Codex · tudo pronto"},
		{"daemon stopped", doctorInput{status: engine.StatusView{Account: id, SignedIn: true}, companies: companies}, "connected", "mm daemon",
			"Conta: Gabriel <g@example.com> · empresas: Omni, ARCA · integrações: Duet, Codex · próximo: mm daemon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := accountFrom(tc.in)
			if a.State != tc.state || a.Next != tc.next || a.Summary == "" || a.Actions == nil || a.Companies == nil {
				t.Fatalf("%+v", a)
			}
			if wantLogin := tc.next == "mm login"; wantLogin != slices.Contains(a.Actions, "login") {
				t.Fatalf("actions %v", a.Actions)
			}
			if got := accountLine(a, items); got != tc.line {
				t.Fatalf("line\n got %q\nwant %q", got, tc.line)
			}
		})
	}
}

// Signed out, the agents are not asked for: they wait for the account.
func TestAgentsWaitForTheAccount(t *testing.T) {
	integrationHome(t)
	a := accountBlock{State: "signed_out"}
	env := newIntegrationEnv(mustLayout(t), &a)
	it := agentItems(agentList(env))[0]
	if it.State != "unavailable" || len(it.Actions) != 0 || !strings.Contains(it.Summary, "mm login") {
		t.Fatalf("%+v", it)
	}
	if _, _, err := agentConnect(env, "duet", connectOptions{}); err == nil {
		t.Fatal("connect without account")
	}
}

// mm alone prints the one line; mm help keeps the usage; the JSON list has
// the account block.
func TestOverviewAndAccountBlock(t *testing.T) {
	integrationHome(t)
	var out bytes.Buffer
	if err := run(nil, &out); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 2 || !strings.HasPrefix(lines[0], "Sem conta · ") || !strings.Contains(lines[0], "próximo: mm login") {
		t.Fatalf("overview:\n%s", out.String())
	}
	out.Reset()
	if err := run([]string{"help"}, &out); err != nil || !strings.Contains(out.String(), "Usage:") {
		t.Fatalf("help: %v %s", err, out.String())
	}
	out.Reset()
	if err := run([]string{"integrations", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var list integrationList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil || list.Account == nil || list.Account.State != "none" || list.Account.Next != "mm login" {
		t.Fatalf("%v %s", err, out.String())
	}
}

func mustLayout(t *testing.T) paths.Layout {
	t.Helper()
	l, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	return l
}
