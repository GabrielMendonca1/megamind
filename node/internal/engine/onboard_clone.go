package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var githubCloneURL = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)$`)

func githubCloneName(url string) string {
	m := githubCloneURL.FindStringSubmatch(url)
	if m == nil {
		return ""
	}
	name := strings.TrimSuffix(m[2], ".git")
	for _, part := range []string{m[1], m[2], name} {
		if part == "" || part == "." || part == ".." {
			return ""
		}
	}
	return name
}

func (e *Engine) cloneOnboard(ctx context.Context, slug string, m OnboardMissing, owned map[string]onboardOwnership) error {
	if githubCloneName(m.CloneURL) == "" || m.Target == "" {
		return errors.New("project has no cloneable GitHub repository")
	}
	if ownedFolder(owned, slug, m.Target) {
		return errors.New("clone destination belongs to another company")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := prepareOnboardTarget(m.Target); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp(e.opt.Layout.State, "onboard-git-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	env := slices.DeleteFunc(os.Environ(), func(s string) bool { return strings.HasPrefix(strings.ToUpper(s), "GIT_") })
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir), "GIT_TERMINAL_PROMPT=0")
	// Read only the selected helper settings from the user's global config.
	// A rebuilt config cannot carry URL rewrites, includes or protocol settings.
	query := func(args ...string) []string {
		cmd := exec.CommandContext(ctx, "git", append([]string{"config", "--global", "--includes", "--null"}, args...)...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.Output()
		if err != nil || len(out) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	}
	helpers := query("--get-all", "credential.helper")
	for _, helper := range query("--get-urlmatch", "credential.helper", m.CloneURL) {
		if !slices.Contains(helpers, helper) {
			helpers = append(helpers, helper)
		}
	}
	var config strings.Builder
	config.WriteString("[credential]\n")
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\b", `\b`)
	for _, helper := range helpers {
		fmt.Fprintf(&config, "\thelper = \"%s\"\n", escape.Replace(helper))
	}
	global := filepath.Join(dir, "global.gitconfig")
	if err := os.WriteFile(global, []byte(config.String()), 0600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "http.followRedirects=false", "-c", "core.hooksPath=/dev/null", "clone", "--template=", "--no-recurse-submodules", "--", m.CloneURL, m.Target)
	cmd.Dir = dir
	cmd.Env = append(env, "GIT_CONFIG_GLOBAL="+global, "GIT_ALLOW_PROTOCOL=https")
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git clone failed: %w", err)
	}
	return nil
}
