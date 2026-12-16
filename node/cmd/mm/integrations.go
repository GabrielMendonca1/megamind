package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/setup"
)

// mm integrations: the agents and connectors that reach Megamind.
//
//	Duet   Claude's Megamind connector (broker): address, sign-in with the
//	       owner permission per company, its state, expiry and renewal.
//	Codex  mm as an MCP server (+ delivery hooks) in ~/.codex.
//	Muse   mm as an MCP server (+ delivery hooks) in Muse Code's settings.
const integrationsUsage = "usage: mm integrations [duet [--renew] | codex [--install] | muse [--install]] [--json]"

func integrations(layout paths.Layout, args []string, out io.Writer) error {
	which := "all"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		which, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("integrations", flag.ContinueOnError)
	fs.SetOutput(out)
	renew := fs.Bool("renew", false, "open the owner-permission page of each company (Duet)")
	install := fs.Bool("install", false, "register mm in the client (Codex, Muse)")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(integrationsUsage)
	}
	switch which {
	case "all", "duet", "codex", "muse":
	default:
		return errors.New(integrationsUsage)
	}
	if *install && (which == "all" || which == "duet") || *renew && which != "duet" {
		return errors.New(integrationsUsage)
	}
	report := map[string]any{}
	if which == "all" || which == "duet" {
		duet, err := duetStatus(layout)
		if err != nil {
			return err
		}
		report["duet"] = duet
		if *renew {
			for _, g := range duet.Grants {
				if err := engine.OpenBrowser(g.RenewURL); err != nil {
					fmt.Fprintf(out, "Abra no navegador: %s\n", g.RenewURL)
				}
			}
		}
		if !*asJSON {
			printDuet(out, duet, *renew)
		}
	}
	for _, client := range []string{"codex", "muse"} {
		if which != "all" && which != client {
			continue
		}
		opt, err := clientSetup(layout, *install)
		if err != nil {
			return err
		}
		results, runErr := opt.Run(client, !*install)
		state := clientState(results, *install)
		report[client] = map[string]any{"state": state, "files": results}
		if !*asJSON {
			printClient(out, client, state, results, runErr)
		}
	}
	if *asJSON {
		return writeJSON(out, report)
	}
	return nil
}

func duetStatus(layout paths.Layout) (engine.DuetStatus, error) {
	c, err := api.Dial(layout)
	if err != nil {
		return engine.DuetStatus{Connector: engine.DuetConnector}, nil // daemon off: show the steps only
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var st engine.DuetStatus
	if err := c.Do(ctx, http.MethodGet, "/v1/integrations/duet", nil, &st); err != nil {
		return engine.DuetStatus{Connector: engine.DuetConnector}, nil // older daemon
	}
	return st, nil
}

var grantStates = map[string]string{
	"active": "ativa", "expiring": "vence em breve", "expired": "vencida", "revoked": "revogada",
	"none": "não concedida", "unavailable": "não foi possível consultar",
}

func printDuet(out io.Writer, st engine.DuetStatus, renewed bool) {
	fmt.Fprintln(out, "Duet (Claude) · conector Megamind")
	fmt.Fprintf(out, "  1. No Claude: Settings > Connectors > Add custom connector, nome Megamind, endereço %s\n", st.Connector)
	fmt.Fprintln(out, "  2. No login do conector, vincule cada empresa e a Conta Megamind (sessões pessoais) e confirme.")
	fmt.Fprintln(out, "  3. Permissão de dono (o Duet age como você) em cada empresa:")
	if len(st.Grants) == 0 {
		fmt.Fprintln(out, "     sem empresas (ou o mm está parado): rode mm status")
	}
	for _, g := range st.Grants {
		line := fmt.Sprintf("     %s: %s", g.Company, grantStates[g.State])
		if !g.ExpiresAt.IsZero() && (g.State == "active" || g.State == "expiring") {
			line += fmt.Sprintf(", vence %s (%d dias)", g.ExpiresAt.Local().Format("02/01/2006"), g.DaysLeft)
		}
		fmt.Fprintln(out, line)
		if g.State != "active" {
			fmt.Fprintf(out, "       renovar: %s\n", g.RenewURL)
		}
	}
	if !renewed {
		fmt.Fprintln(out, "  Renovar: mm integrations duet --renew (abre a página de permissão de cada empresa)")
	}
}

func clientSetup(layout paths.Layout, install bool) (setup.Options, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return setup.Options{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return setup.Options{}, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	opt := setup.Options{Home: home, Command: exe, CodexHome: os.Getenv("CODEX_HOME"), Hooks: true, APIFile: layout.APIFile()}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		opt.MuseConfig = filepath.Join(xdg, "muse")
	}
	return opt, nil
}

func clientState(results []setup.Result, installed bool) string {
	if len(results) == 0 {
		return "unknown"
	}
	for _, r := range results {
		switch {
		case r.Action == "skipped":
			return "error"
		case !installed && r.Action != "unchanged":
			return "not_configured"
		}
	}
	return "configured"
}

func printClient(out io.Writer, client, state string, results []setup.Result, err error) {
	title := map[string]string{"codex": "Codex", "muse": "Muse Code"}[client]
	text := map[string]string{"configured": "configurado", "not_configured": "não configurado", "error": "erro", "unknown": "?"}[state]
	fmt.Fprintf(out, "%s · mm como servidor MCP: %s\n", title, text)
	for _, r := range results {
		fmt.Fprintf(out, "  %s", r.File)
		if r.Reason != "" {
			fmt.Fprintf(out, " (%s)", r.Reason)
		}
		fmt.Fprintln(out)
	}
	if err != nil {
		fmt.Fprintf(out, "  %v\n", err)
	}
	if state == "not_configured" {
		fmt.Fprintf(out, "  Configurar: mm integrations %s --install\n", client)
	}
}
