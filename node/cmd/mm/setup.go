package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
	"megamind/node/internal/setup"
)

// Setup, integrations, MCP and its hooks treat printing help as success.
func flagError(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func runSetup(layout paths.Layout, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	flags.SetOutput(out)
	client := flags.String("client", "all", "all, claude-code, codex, gemini, antigravity, muse, or pi")
	dry := flags.Bool("dry-run", false, "show proposed changes without writing")
	noHooks := flags.Bool("no-hooks", false, "configure only the MCP server, not the delivery hooks")
	if err := flags.Parse(args); err != nil {
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return errors.New("usage: mm setup [--client all|claude-code|codex|gemini|antigravity|muse|pi] [--dry-run] [--no-hooks]")
	}
	opt, err := clientSetup(layout)
	if err != nil && *client != "pi" {
		return err
	}
	opt.Hooks, opt.APIFile = !*noHooks, layout.APIFile()
	opt.Probe = func() ([]string, error) { return setupProbe(layout.APIFile()) }
	if !*dry && *client != "pi" {
		fmt.Fprintln(out, "Close Claude Code, Codex, Gemini and Antigravity before applying; they rewrite these files while running.")
	}
	results, err := opt.Run(*client, *dry)
	for _, r := range results {
		backup := cmp.Or(r.Backup, "none")
		fmt.Fprintf(out, "%s: %s — %s (%s); backup: %s\n", r.Client, r.File, r.Action, r.Reason, backup)
		if r.Diff != "" {
			fmt.Fprint(out, r.Diff)
		}
	}
	return err
}

// Unlike starting the daemon, probing it is read-only. Refuse any endpoint
// outside the loopback contract before sending the bearer.
func setupProbe(path string) ([]string, error) {
	snapshot, err := (setup.OSFS{}).Read(path)
	if err != nil {
		return nil, errors.New("cannot read api.json")
	}
	var ep api.Endpoint
	if json.Unmarshal(snapshot.Data, &ep) != nil || ep.Token == "" {
		return nil, errors.New("invalid api.json")
	}
	if !mcp.Loopback(ep.URL) {
		return nil, errors.New("invalid loopback endpoint in api.json")
	}
	client := api.Client{Endpoint: ep, HTTP: &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	defer client.HTTP.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var status struct{ Features []string }
	if err := client.Do(ctx, http.MethodGet, "/v1/status", nil, &status); err != nil {
		return nil, errors.New("daemon did not answer status")
	}
	return status.Features, nil
}
