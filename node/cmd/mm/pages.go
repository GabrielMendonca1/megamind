package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"megamind/node/internal/agentlogin"
	"megamind/node/internal/api"
	"megamind/node/internal/channels"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/workview"
)

// How the pages Quota, Accounts and Settings read and change this computer.

func quotaPage(layout paths.Layout, shared *workview.Company, company engine.CompanyView) workview.Tab {
	if company.Slug == "" { // the accounts of this computer are there without one
		shared = &workview.Company{}
	}
	return workview.Tab{Name: "Quota", Page: workview.NewQuota(shared, workview.QuotaDoor{
		Look:  func(ctx context.Context) ([]agentlogin.Quota, error) { return agentlogin.Quotas(ctx, "") },
		Check: func(provider, name string) error { return loginTrouble(agentlogin.CheckName(provider, name)) },
		Change: func(ctx context.Context, all ...agentlogin.Change) error {
			defer accountsChanged(layout)
			for _, one := range all {
				if err := agentlogin.Manage(ctx, one); err != nil {
					return loginTrouble(err)
				}
			}
			return nil
		},
	})}
}

// loginTrouble says in plain words why the Agent's logins did not change.
func loginTrouble(err error) error {
	for is, say := range map[error]string{
		agentlogin.ErrChange:      "A name is one word: letters, numbers and . _ - @ +",
		agentlogin.ErrName:        "Another login has this name. Choose another one.",
		agentlogin.ErrGone:        "This login is not here any more.",
		agentlogin.ErrInUse:       "It is in use. Use another login first: page Quota.",
		agentlogin.ErrDrift:       "The Agent signed in again and has not saved it yet. Open the Agent once, then try again.",
		agentlogin.ErrUnconfirmed: "The Agent did not make the change. Open it and type /accounts to see its logins.",
	} {
		if errors.Is(err, is) {
			return errors.New(say)
		}
	}
	return err
}

// accountsChanged tells mm, which tells the owner's pages. Without mm there is nobody to tell.
func accountsChanged(layout paths.Layout) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := api.Dial(layout); err == nil {
		_ = c.Do(ctx, http.MethodPost, "/v1/accounts/changed", nil, nil)
	}
}

// outside runs something that needs the terminal. What it said stays until the person has read it, when it failed or
// stay is true: the full screen would take it away.
func outside(layout paths.Layout, title string, stay bool, do func(ctx context.Context, in io.Reader, out io.Writer) error) workview.InTerminal {
	return func(ctx context.Context, in io.Reader, out io.Writer) error {
		fmt.Fprintf(out, "\n\x1b[1m%s\x1b[0m\n\n", title) // what other logins said may be above
		err := do(ctx, in, out)
		accountsChanged(layout)
		if ctx.Err() != nil {
			return errors.New("Stopped. Nothing was changed.")
		}
		if err != nil {
			fmt.Fprintf(out, "\n%v\n", err)
		}
		if err != nil || stay {
			fmt.Fprint(out, "\nPress enter to go back to mm. ")
			for b := []byte{0}; b[0] != '\n' && b[0] != '\r'; {
				if n, bad := in.Read(b); n == 0 || bad != nil {
					break
				}
			}
		}
		return err
	}
}

var aiProviders = map[string]string{"claude": "anthropic", "chatgpt": "openai-codex"}

func accountsPage(layout paths.Layout) workview.Tab {
	command := func(ctx context.Context, args ...string) error {
		c, err := personChannels(layout, io.Discard)
		if err == nil {
			err = c.Command(ctx, args, io.Discard)
		}
		accountsChanged(layout)
		return err
	}
	return workview.Tab{Name: "Accounts", Page: workview.NewAccounts(workview.AccountsDoor{
		Look: func(ctx context.Context) ([]workview.Account, error) { return lookAccounts(ctx, layout) },
		Connect: func(id, with string) workview.InTerminal {
			return outside(layout, "Connect "+workview.AccountName(id), false, func(ctx context.Context, in io.Reader, out io.Writer) error {
				return connectAccount(ctx, layout, id, with, in, out)
			})
		},
		Check: func(id, with string) error {
			if id == "gmail" {
				return channels.GoogleFile(dropped(with))
			}
			return loginTrouble(agentlogin.CheckName(aiProviders[id], with))
		},
		SignOutGitHub: outside(layout, "Sign out of GitHub", false, func(ctx context.Context, in io.Reader, out io.Writer) error {
			return runGH(ctx, in, out, "auth", "logout", "--hostname", "github.com") // it asks which one when there are several
		}),
		Disconnect: func(ctx context.Context, id, login string) error {
			if id == "megamind" {
				return logout(layout, nil, io.Discard)
			} else if provider := aiProviders[id]; provider != "" {
				defer accountsChanged(layout)
				return loginTrouble(agentlogin.Manage(ctx, agentlogin.Change{Action: "remove", Provider: provider, Name: login}))
			}
			return command(ctx, "disconnect", id)
		},
		Chats: func(ctx context.Context, id string) (out []workview.Chat, err error) {
			c, err := personChannels(layout, io.Discard)
			if err != nil {
				return nil, err
			}
			all, err := c.Chats(ctx, id)
			for _, x := range all {
				out = append(out, workview.Chat{ID: x.ID, Name: x.Name})
			}
			return out, err
		},
		Allow: func(ctx context.Context, id, chat, project string) error {
			company, key, _ := strings.Cut(project, "/")
			return command(ctx, "allow", id, chat, "--project", key, "--company", company)
		},
		Deny: func(ctx context.Context, id, chat string) error { return command(ctx, "deny", id, chat) },
		Projects: func() (names []string) {
			c, _ := engine.LocalChannels(layout)
			for _, p := range c.Projects {
				names = append(names, p.Company+"/"+p.Key)
			}
			slices.Sort(names)
			return names
		},
	})}
}

func connectAccount(ctx context.Context, layout paths.Layout, id, with string, in io.Reader, out io.Writer) error {
	away := sshTarget() != "" // the browser is on another computer
	switch id {
	case "megamind":
		if away {
			return loginUntil(ctx, layout, []string{"--no-browser"}, out)
		}
		return loginUntil(ctx, layout, nil, out)
	case "github":
		fmt.Fprintln(out, "Enter the GitHub code at https://github.com/login/device")
		if err := runGH(ctx, in, out, "auth", "login", "--hostname", "github.com", "--git-protocol", "https", "--web"); err != nil {
			return err
		}
		return runGH(ctx, in, out, "auth", "setup-git")
	case "claude", "chatgpt":
		if away {
			return agentlogin.Connect(aiProviders[id], with, out)
		}
		return agentlogin.Run([]string{"login", aiProviders[id], with}, out)
	}
	c, err := personChannels(layout, out)
	if err != nil {
		return err
	}
	args := []string{"connect", id}
	if id == "gmail" {
		args = append(args, "--client", dropped(with))
	}
	return c.Command(ctx, args, out)
}

func runGH(ctx context.Context, in io.Reader, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "gh", args...)
	if sshTarget() != "" {
		cmd.Env = append(os.Environ(), "GH_BROWSER=echo") // print the address even without xdg-open
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, out
	err := cmd.Run()
	if errors.Is(err, exec.ErrNotFound) {
		return errNoGH
	} else if err != nil {
		return errors.New("GitHub did not finish. Try again.")
	}
	return nil
}

var errNoGH = errors.New("The program gh is missing. Get it at https://cli.github.com, then try again.")

// lookAccounts asks all of them at once.
func lookAccounts(ctx context.Context, layout paths.Layout) ([]workview.Account, error) {
	if err := personOnly(); err != nil {
		return nil, workview.Trouble{What: "Accounts are for you, not for an Agent.", Do: "Open mm yourself, in a terminal you opened."}
	}
	all := []workview.Account{{ID: "megamind"}, {ID: "claude"}, {ID: "chatgpt"}, {ID: "github"}, {ID: "whatsapp"}, {ID: "gmail"}}
	var wait sync.WaitGroup
	for i := range all {
		a := &all[i]
		wait.Go(func() {
			switch a.ID {
			case "megamind":
				lookMegamind(layout, a)
			case "claude", "chatgpt":
				lookLogins(a)
			case "github":
				err := engine.GitHubSignedIn(ctx)
				if a.Connected, a.Here = err == nil, err == nil; errors.Is(err, exec.ErrNotFound) {
					a.Trouble = "needs the program gh: cli.github.com"
				}
			}
		})
	}
	wait.Go(func() { // one after the other: both take the lock of the channels
		for i := range all {
			if a := &all[i]; a.ID == "whatsapp" || a.ID == "gmail" {
				lookChannel(ctx, layout, a)
			}
		}
	})
	wait.Wait()
	return all, ctx.Err()
}

func lookMegamind(layout paths.Layout, a *workview.Account) {
	block, err := readAccount(layout)
	if err != nil {
		a.Trouble = err.Error()
		return
	}
	a.Connected, a.SignedOut = block.State == "connected", block.State == "signed_out"
	for _, c := range block.Companies {
		a.Companies = append(a.Companies, c.Name)
	}
	switch {
	case a.SignedOut:
		a.Trouble = "The server ended the login. Connect again."
	case !block.Daemon:
		a.Trouble = "mm is not running: open the Megamind app, or run mm daemon."
	}
	a.Here = a.Connected // after a sign-out by the server, connecting again is enough
}

func lookLogins(a *workview.Account) {
	providers, err := agentlogin.Providers()
	if err != nil {
		a.Trouble = "mm cannot read the logins of the Agent."
		return
	}
	for _, p := range providers {
		for _, x := range p.Accounts {
			if p.ID == aiProviders[a.ID] {
				a.Logins = append(a.Logins, workview.AccountLogin{Name: x.Name, InUse: x.Default || x.Name == ""})
			}
		}
	}
	a.Connected = len(a.Logins) > 0
	a.Here = a.Connected
	if a.Connected && !slices.ContainsFunc(a.Logins, func(l workview.AccountLogin) bool { return l.InUse }) {
		a.Trouble = "None of its logins is marked as in use: see page Quota."
	}
}

func lookChannel(ctx context.Context, layout paths.Layout, a *workview.Account) {
	c, err := personChannels(layout, io.Discard)
	if errors.Is(err, engine.ErrSignedOut) {
		a.Trouble = "Connect Megamind first."
		return
	} else if err != nil {
		a.Trouble = err.Error()
		return
	}
	state, err := c.State(ctx, a.ID)
	a.Connected, a.Here, a.SignedOut = state.Connected, state.Here, channels.SignedOut(err)
	if a.SignedOut {
		a.Trouble = "Connect it again."
		if a.ID == "whatsapp" { // it never mixes two logins
			a.Trouble = "Disconnect it, then connect it again."
		}
	} else if err != nil {
		a.Trouble = err.Error()
	}
	for _, x := range state.Allowed {
		by := map[string]bool{}
		for _, p := range x.Projects {
			by[strings.TrimPrefix(p.Company+"/"+p.Key, "/")] = true
		}
		a.Chats = append(a.Chats, workview.Chat{ID: x.ID, Name: x.Name, Projects: slices.Sorted(maps.Keys(by))})
	}
}

// dropped is the path of a file dragged into a terminal, which quotes it.
func dropped(path string) string {
	if n := len(path); n > 1 && (path[0] == '\'' || path[0] == '"') && path[n-1] == path[0] {
		return path[1 : n-1]
	} else if strings.HasPrefix(path, "/") {
		return strings.ReplaceAll(path, `\`, "")
	}
	return path
}

// printable: a name comes from outside, and must not move the cursor.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, text)
}
