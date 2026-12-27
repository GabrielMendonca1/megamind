package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
)

func runMCP(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	harness := fs.String("harness", "gemini", "client harness: pi, claude-code, codex, gemini, antigravity")
	readOnly := fs.Bool("read-only", envBool("MEGAMIND_MCP_READ_ONLY"), "list only the read tools (env MEGAMIND_MCP_READ_ONLY)")
	toolsets := fs.String("toolsets", os.Getenv("MEGAMIND_MCP_TOOLSETS"), "list only these toolsets: read,write,sessions,board,spaces (env MEGAMIND_MCP_TOOLSETS)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || !mcp.ValidHarness(*harness) {
		return errors.New("usage: mm mcp [--harness pi|claude-code|codex|gemini|antigravity] [--read-only] [--toolsets read,write,sessions,board,spaces]")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client, err := ensureDaemon(ctx, layout)
	if err != nil {
		return err
	}
	// Unblock a read of stdin on termination so RunStdio can close the session.
	stopRead := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	defer stopRead()
	session := mcp.Session{Harness: *harness, CWD: cwd, PID: os.Getppid(), Space: os.Getenv("MEGAMIND_SPACE"), ReadOnly: *readOnly, Toolsets: *toolsets, Diagnostics: os.Stderr,
		// After a self-update the daemon listens on a new port with a new
		// token: find it again (it may take a few seconds to come back).
		Redial: func(ctx context.Context) (mcp.Endpoint, bool) {
			deadline := time.Now().Add(15 * time.Second)
			for {
				if c, err := api.Dial(layout); err == nil {
					return mcp.Endpoint{URL: c.Endpoint.URL, Token: c.Endpoint.Token}, true
				}
				if time.Now().After(deadline) || ctx.Err() != nil {
					return mcp.Endpoint{}, false
				}
				select {
				case <-ctx.Done():
					return mcp.Endpoint{}, false
				case <-time.After(250 * time.Millisecond):
				}
			}
		}}
	if *harness == "claude-code" {
		// Claude Code gives its MCP servers and hooks the same session id.
		session.ID = strings.ToLower(os.Getenv("CLAUDE_CODE_SESSION_ID"))
	}
	return mcp.RunStdio(ctx, mcp.Endpoint{URL: client.Endpoint.URL, Token: client.Endpoint.Token}, session, os.Stdin, out)
}

func ensureDaemon(ctx context.Context, layout paths.Layout) (*api.Client, error) {
	if client, err := api.Dial(layout); err == nil {
		return client, nil
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self, "daemon") // independent of this stdio client's lifetime
	engine.Detach(cmd)
	// No inherited stdio: the client sees only MCP frames and can close its
	// pipes even while the daemon remains running.
	// lint:childoutput what it says goes nowhere on purpose: a client may read stderr as an error
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start mm daemon: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(75 * time.Millisecond)
	defer tick.Stop()
	var startErr error
	for {
		if client, err := api.Dial(layout); err == nil {
			return client, nil
		}
		select {
		case <-ctx.Done():
			if startErr != nil {
				return nil, fmt.Errorf("mm daemon did not become reachable: %w", startErr)
			}
			return nil, fmt.Errorf("mm daemon did not become reachable: %w", ctx.Err())
		case startErr = <-exited:
			// Another client may have won the root lock and not yet published api.json.
			exited = nil
		case <-tick.C:
		}
	}
}

func envBool(key string) bool {
	v, _ := strconv.ParseBool(os.Getenv(key))
	return v
}
