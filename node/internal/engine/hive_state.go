package engine

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"time"

	"megamind/node/internal/agentlogin"
	"megamind/node/internal/channels"
	"megamind/node/internal/remote"
)

// What this computer has for the hive, for the pages of its owner: which accounts
// are connected and what is left of them (docs/design/mm-app.md).

const hiveTellEvery = time.Minute // at most

// HiveChanged says that an account or a chat changed on this computer.
func (e *Engine) HiveChanged() { wake(e.hive.tell) }

func (e *Engine) sayHiveStates(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.hive.tell:
		}
		account := e.activeAccount()
		for _, c := range e.Companies() {
			if c.Enrolled && ctx.Err() == nil && slices.Contains(sessionFeatures(), HiveFeature) { // else it cannot run the hive
				e.sayHiveState(ctx, account, c)
			}
		}
		if !pause(ctx, hiveTellEvery, nil) { // what changes meanwhile is said after it
			return
		}
	}
}

func (e *Engine) sayHiveState(ctx context.Context, account string, c CompanyView) {
	if !slices.Contains(c.Features, HiveStateFeature) {
		return
	}
	lease, err := e.OpenHubProxy(ctx, account, c.Slug)
	if err != nil {
		return
	}
	defer lease.Close()
	ctx, cancel := context.WithTimeout(lease.ctx, 2*time.Minute)
	defer cancel()
	if c.Role != "owner" {
		if _, err := e.hiveTeam(ctx, lease); err != nil {
			return
		}
	}
	state := remote.HiveState{Accounts: e.hiveAccounts(ctx, account, c.Slug)}
	projects, err := e.HiveProjects(ctx, c.Slug)
	e.hiveTrouble("projects", err)
	state.Projects.On = projects.On
	for _, p := range projects.Projects {
		if p.Error != "" {
			state.Projects.Failed++
		} else if p.Folder != "" {
			state.Projects.Here++
		}
	}
	if file, err := os.Stat(e.hiveSeenFile(lease)); err == nil {
		state.LookedAt = file.ModTime().UTC().Format(time.RFC3339)
	}
	err = e.hub.HiveState(ctx, lease.Company, lease.bearer, state)
	if e.hiveTrouble("state for "+c.Slug, err); err != nil {
		wake(e.hive.tell) // again after the pause of a minute
	}
}

func (e *Engine) hiveAccounts(ctx context.Context, account, slug string) []remote.HiveAccount {
	out := []remote.HiveAccount{{Name: "github", Connected: GitHubSignedIn(ctx) == nil}}
	quota := func(w *agentlogin.Window) *remote.HiveQuota {
		if w == nil {
			return nil
		}
		return &remote.HiveQuota{Used: w.Used, Resets: w.Resets}
	}
	for _, p := range [][2]string{{"claude", "anthropic"}, {"chatgpt", "openai-codex"}} {
		one := remote.HiveAccount{Name: p[0]}
		// Only the login the Agent would use: a saved one that nobody chose does nothing.
		if rows, err := agentlogin.Quotas(ctx, p[1]); err == nil && len(rows) == 1 {
			one.Connected = rows[0].Reason != "no_login"
			one.Session, one.Week = quota(rows[0].Session), quota(rows[0].Weekly)
		}
		out = append(out, one)
	}
	client := channels.Client{Layout: e.opt.Layout, Account: account}
	for _, name := range []string{"whatsapp", "gmail"} {
		state, _ := client.State(ctx, name)
		one := remote.HiveAccount{Name: name, Connected: state.Connected}
		for _, chat := range state.Allowed {
			if slices.ContainsFunc(chat.Projects, func(p channels.Project) bool { return p.Company == slug }) {
				one.Allowed++
			}
		}
		out = append(out, one)
	}
	return out
}

// GitHubSignedIn asks the person's gh. An *exec.ExitError is a no; another error
// means that there is no gh.
func GitHubSignedIn(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "auth", "status", "--hostname", "github.com")
	cmd.WaitDelay = time.Second
	return cmd.Run()
}
