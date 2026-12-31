package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"megamind/node/internal/agentlogin"
)

func connectionLine(name string, connected bool) string {
	return fmt.Sprintf("%-10s %s", name, map[bool]string{true: "connected", false: "not connected"}[connected])
}

func hiveAccounts(ctx context.Context, ask *chooser, out io.Writer, add func(string, func() ([]string, error))) {
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	status := exec.CommandContext(check, "gh", "auth", "status", "--hostname", "github.com").Run()
	if _, signedOut := status.(*exec.ExitError); status != nil && !signedOut {
		fmt.Fprintf(out, "Cannot check GitHub: %v\n", status)
	}
	add(connectionLine("GitHub", status == nil), func() ([]string, error) {
		fmt.Fprintln(out, "Enter the GitHub code at https://github.com/login/device")
		for _, args := range [][]string{{"auth", "login", "--hostname", "github.com", "--git-protocol", "https", "--web"}, {"auth", "setup-git"}} {
			cmd := exec.CommandContext(ctx, "gh", args...)
			cmd.Env = append(os.Environ(), "GH_BROWSER=echo") // print the device URL even without xdg-open
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, out
			if err := cmd.Run(); err != nil {
				return nil, fmt.Errorf("GitHub: gh %s %s failed: %w", args[0], args[1], err)
			}
		}
		return nil, nil
	})
	providers, err := agentlogin.Providers()
	if err != nil {
		fmt.Fprintln(out, err)
	}
	for _, p := range []struct{ name, id string }{{"Claude", "anthropic"}, {"ChatGPT", "openai-codex"}} {
		connected := false
		for _, provider := range providers {
			if provider.ID == p.id {
				for _, a := range provider.Accounts {
					connected = connected || a.Default || a.Name == ""
				}
			}
		}
		add(connectionLine(p.name, connected), func() ([]string, error) {
			name, err := ask.line("Name for this " + p.name + " login (e.g. company):")
			if err != nil || name == "" {
				return nil, err
			}
			return nil, agentlogin.Connect(p.id, name, out)
		})
	}
}
