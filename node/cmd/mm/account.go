package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
)

// One account (docs/conta.md), signed in to one or more Megamind servers.
// mm login is the only place to sign in; companies, the personal agents and the
// personal area come from it. accountBlock is that account as mm sees it,
// with the exact next step; mm, mm status and mm integrations --json (the
// Desktop) all show the same thing.
type accountBlock struct {
	// State: connected, signed_out (the site ended the session: sign in
	// again), none (never signed in here), signing_in.
	State string `json:"state"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	Site  string `json:"site,omitempty"`
	// Summary is one short pt-BR line ready to show, without the command
	// (the Desktop has its Entrar button); Next is the exact command to run
	// ("" when nothing is needed), which the CLI prints.
	Summary string `json:"summary"`
	Next    string `json:"next,omitempty"`
	// Actions: "login" when the person must sign in (the Desktop's Entrar
	// runs mm login).
	Actions   []string         `json:"actions"`
	Companies []accountCompany `json:"companies"`
	// Readiness is the mm doctor state (ready, personal, signed_out, ...).
	Readiness string `json:"readiness"`
	Daemon    bool   `json:"daemon"`
}

type accountCompany struct {
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	State string `json:"state"` // mm doctor company state; signed_out while signed out
	// Server is its address, when the account has several.
	Server string `json:"server,omitempty"`
}

func readAccount(layout paths.Layout) (accountBlock, error) {
	in, err := readDoctorInput(layout)
	if err != nil {
		return accountBlock{}, err
	}
	return accountFrom(in), nil
}

func accountFrom(in doctorInput) accountBlock {
	r := diagnose(in)
	st := in.status
	a := accountBlock{Site: st.Site, Actions: []string{}, Companies: []accountCompany{}, Readiness: r.State, Daemon: in.daemonUp, Next: r.Command}
	if st.Account != nil {
		a.Name, a.Email = st.Account.Name, st.Account.Email
	}
	who := ""
	if a.Email != "" {
		who = " (" + a.Email + ")"
	}
	byslug := map[string]string{}
	for _, c := range r.Companies {
		byslug[c.Slug] = c.State
	}
	for _, c := range in.companies {
		state := byslug[c.Slug]
		if !r.SignedIn {
			state = stateSignedOut
		}
		company := accountCompany{Slug: c.Slug, Name: c.Name, State: state}
		if len(st.Servers) > 1 {
			company.Server = c.Origin
		}
		a.Companies = append(a.Companies, company)
	}
	switch {
	case r.State == stateSigningIn:
		a.State, a.Summary = "signing_in", "Entrando: termine no navegador."
	case !r.SignedIn && st.Account == nil:
		a.State, a.Summary = "none", "Sem conta neste computador."
		a.Next, a.Actions = "mm login", []string{"login"}
	case !r.SignedIn:
		a.State, a.Summary = "signed_out", "Conta desconectada"+who+"."
		a.Next, a.Actions = "mm login", []string{"login"}
	default:
		a.State = "connected"
		a.Summary = "Conta conectada" + who + ". " + readinessPT(r)
		if slices.ContainsFunc(st.Servers, func(s engine.ServerView) bool { return !s.SignedIn }) {
			a.Actions = []string{"login"}
		}
		if homeNote(st) != "" {
			a.Summary += " Sessões pessoais ficam só neste computador: escolha o servidor delas com mm home ENDEREÇO."
		}
	}
	return a
}

// readinessPT is the readiness of a signed-in account in one pt-BR phrase.
func readinessPT(r doctorReport) string {
	name := ""
	for _, c := range r.Companies {
		if c.State == r.State {
			name = c.Name + ": "
			break
		}
	}
	switch r.State {
	case stateReady:
		return "Tudo pronto."
	case statePersonal:
		return "Sem empresas: uso pessoal."
	case stateDaemonStopped:
		return "O mm está parado: abra o app Megamind ou rode mm daemon."
	case stateConnecting:
		return name + "conectando."
	case stateNotEnrolled:
		return name + "este computador ainda não entrou: rode " + orDoctor(r.Command) + "."
	case stateSignedOut:
		return name + "o servidor encerrou a sessão: rode " + r.Command + "."
	case stateFailed:
		return name + "não conectou: rode " + orDoctor(r.Command) + "."
	}
	return r.Message
}

func orDoctor(cmd string) string {
	if cmd == "" {
		return "mm doctor"
	}
	return cmd
}

// accountLine is the one line of mm and mm status: account, companies,
// integrations and the next step.
func accountLine(a accountBlock, items []integrationItem) string {
	var parts []string
	switch a.State {
	case "connected":
		who := a.Email
		if a.Name != "" && a.Email != "" {
			who = a.Name + " <" + a.Email + ">"
		}
		parts = append(parts, "Conta: "+who)
	case "signed_out":
		if a.Email != "" {
			parts = append(parts, "Conta desconectada ("+a.Email+")")
		} else {
			parts = append(parts, "Conta desconectada")
		}
	case "signing_in":
		parts = append(parts, "Conta: entrando")
	default:
		parts = append(parts, "Sem conta")
	}
	var names []string
	for _, c := range a.Companies {
		if c.Server != "" {
			c.Name += " em " + serverHost(c.Server)
		}
		names = append(names, c.Name)
	}
	if len(names) == 0 {
		names = []string{"nenhuma"}
	}
	parts = append(parts, "empresas: "+strings.Join(names, ", "))
	var on []string
	for _, it := range items {
		if it.State == "connected" && it.Name != "agents" { // each agent has its row
			on = append(on, it.Title)
		}
	}
	if items != nil {
		if len(on) == 0 {
			on = []string{"nenhuma"}
		}
		parts = append(parts, "integrações: "+strings.Join(on, ", "))
	}
	switch {
	case a.Next != "":
		parts = append(parts, "próximo: "+a.Next)
	case a.Readiness == stateReady || a.Readiness == statePersonal:
		parts = append(parts, "tudo pronto")
	default:
		parts = append(parts, strings.TrimSuffix(lowerFirst(readinessOnly(a.Summary)), "."))
	}
	return strings.Join(parts, " · ")
}

// serverHost is a server's address as a person says it.
func serverHost(site string) string { return strings.TrimPrefix(site, "https://") }

// readinessOnly drops the "Conta conectada (...)." lead of a summary.
func readinessOnly(summary string) string {
	if i := strings.Index(summary, ". "); i >= 0 && strings.HasPrefix(summary, "Conta conectada") {
		return summary[i+2:]
	}
	return summary
}

// overview is mm with no arguments: the one line, then where to go next.
func overview(layout paths.Layout, out io.Writer) error {
	a, err := readAccount(layout)
	if err != nil {
		return err
	}
	items := listIntegrations(newIntegrationEnv(layout, &a), integrationTable())
	fmt.Fprintln(out, accountLine(a, items))
	fmt.Fprintln(out, "Detalhes: mm status · mm integrations · mm doctor. Todos os comandos: mm help.")
	return nil
}

// accountSignedIn is whether the personal agents and the companies can be asked at all.
func accountSignedIn(a *accountBlock) bool { return a == nil || a.State == "connected" }
