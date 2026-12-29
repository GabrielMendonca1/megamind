package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"megamind/node/internal/channels"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
)

func runChannels(layout paths.Layout, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, channels.Usage)
		return nil
	}
	if len(args) > 0 && args[0] == "allow" && !inputTerminal() {
		return errors.New("run mm channels allow yourself in a terminal")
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
	c.Browser = engine.OpenBrowser
	return c.Command(ctx, args, out)
}
