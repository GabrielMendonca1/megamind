package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/paths"
	"megamind/node/internal/setup"
)

func runSetup(layout paths.Layout, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	flags.SetOutput(out)
	client := flags.String("client", "all", "all, claude-code, codex, gemini, antigravity, muse, or pi")
	dry := flags.Bool("dry-run", false, "show proposed changes without writing")
	noHooks := flags.Bool("no-hooks", false, "configure only the MCP server, not the delivery hooks")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: mm setup [--client all|claude-code|codex|gemini|antigravity|muse|pi] [--dry-run] [--no-hooks]")
	}
	opt := setup.Options{Hooks: !*noHooks, APIFile: layout.APIFile(), Probe: func() ([]string, error) { return setupProbe(layout.APIFile()) }}
	if *client != "pi" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		exe, err = filepath.Abs(exe)
		if err != nil {
			return err
		}
		exe, err = filepath.EvalSymlinks(exe)
		if err != nil {
			return err
		}
		opt.Home, opt.Command, opt.CodexHome = home, exe, os.Getenv("CODEX_HOME")
		if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
			opt.MuseConfig = filepath.Join(xdg, "muse")
		}
	}
	if !*dry && *client != "pi" {
		fmt.Fprintln(out, "Close Claude Code, Codex, Gemini and Antigravity before applying; they rewrite these files while running.")
	}
	results, err := opt.Run(*client, *dry)
	for _, r := range results {
		backup := r.Backup
		if backup == "" {
			backup = "none"
		}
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
	u, err := url.Parse(ep.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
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
