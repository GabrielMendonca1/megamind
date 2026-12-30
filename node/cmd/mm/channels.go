package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"megamind/node/internal/channels"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
)

// inputTerminal is a variable for the tests.
var inputTerminal = stdinTerminal

// agentShells mark the commands an Agent runs from its shell tool (as in
// engine/session_opener.go).
var agentShells = []string{"PI_SESSION_ID", "CLAUDECODE", "GEMINI_CLI", "CODEX_THREAD_ID"}

func runChannels(layout paths.Layout, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, channels.Usage)
		return nil
	}
	return channelCommand(layout, args, out, false)
}

func channelCommand(layout paths.Layout, args []string, out io.Writer, hive bool) error {
	// Not only allow: the list has names and numbers, and what an Agent prints
	// is in the transcript mm shows the server.
	agent := slices.ContainsFunc(agentShells, func(mark string) bool { return os.Getenv(mark) != "" })
	if agent || !inputTerminal() {
		return errors.New("mm channels is for the person, not for an Agent: run it yourself in a terminal you opened")
	}
	c, err := engine.LocalChannels(layout)
	if err != nil {
		return err
	}
	if account := os.Getenv("MEGAMIND_ACCOUNT"); account != "" && account != c.Account {
		return engine.ErrAccountChanged
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	c.Browser = func(url string) error {
		// xdg-open can be missing or return before the browser fails.
		tunnel(out, url)
		if !hive && sshTarget() == "" {
			_ = engine.OpenBrowser(url)
		}
		return nil
	}
	if terminal, ok := out.(*os.File); ok && len(args) == 0 {
		if _, _, screen := termSize(terminal); screen {
			return channelsMenu(ctx, c, newChooser(os.Stdin, terminal), out, hive)
		}
	}
	if hive {
		return errors.New("open mm hive connect in a terminal")
	}
	return c.Command(ctx, args, out)
}
