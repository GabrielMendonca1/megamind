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
	"megamind/node/internal/workview"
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
	c, err := personChannels(layout, out)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		if shown, err := runApp(layout, "", workview.Open{Tab: "Accounts"}, out); shown {
			return err
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	defer accountsChanged(layout)
	return c.Command(ctx, args, out)
}

// runHiveConnect is mm hive connect: the page Accounts, on the hive's computer.
func runHiveConnect(layout paths.Layout, out io.Writer) error {
	if err := personOnly(); err != nil {
		return err
	}
	shown, err := runApp(layout, "", workview.Open{Tab: "Accounts"}, out)
	if !shown {
		return errors.New("open mm hive connect in a terminal")
	}
	return err
}

// personOnly refuses an Agent. Not only a change: the list has names and numbers,
// and what an Agent prints is in the transcript mm shows the server.
func personOnly() error {
	if slices.ContainsFunc(agentShells, func(mark string) bool { return os.Getenv(mark) != "" }) || !inputTerminal() {
		return errors.New("this is for the person, not for an Agent: run it yourself in a terminal you opened")
	}
	return nil
}

func personChannels(layout paths.Layout, out io.Writer) (channels.Client, error) {
	if err := personOnly(); err != nil {
		return channels.Client{}, err
	}
	c, err := engine.LocalChannels(layout)
	if err != nil {
		return c, err
	}
	if account := os.Getenv("MEGAMIND_ACCOUNT"); account != "" && account != c.Account {
		return c, engine.ErrAccountChanged
	}
	c.Browser = func(url string) error {
		// xdg-open can be missing or return before the browser fails.
		tunnel(out, url)
		if sshTarget() == "" {
			_ = engine.OpenBrowser(url)
		}
		return nil
	}
	return c, nil
}
