package engine

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"megamind/node/internal/box"
	"megamind/node/internal/remote"
)

func (a TeamAct) validLanding() bool {
	if a.Team != "hive" || !remote.ProjectID.MatchString(a.Project) || !gitCommitRule.MatchString(a.Commit) || a.Rev < 0 ||
		!worktreeRef.MatchString(a.Branch) || a.Branch == "HEAD" || strings.Contains(a.Branch, "..") ||
		a.Command != "" && strings.TrimSpace(a.Command) == "" || localSecret(a.Command) {
		return false
	}
	if a.Web {
		first, rest, _ := strings.Cut(a.Command, "\n")
		if strings.TrimSpace(first) == "" || strings.TrimSpace(rest) == "" {
			return false
		}
	}
	return a.Act == "land" && a.Before == "" && a.Landed == "" ||
		a.Act == "revert" && gitCommitRule.MatchString(a.Before) && a.Commit == a.Landed
}

// Only the empty transport repository has the person's settings. Neither
// replay nor checkout can run their filters, merge drivers or signing tools.
type landing struct {
	dir, build, empty string
}

func (l landing) git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := l.command(ctx, dir, args...)
	out, err := cmd.Output()
	return strings.TrimSuffix(string(out), "\n"), err
}

func (l landing) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	config := []string{"--attr-source=" + l.empty, "--no-replace-objects", "-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull, "-c", "core.attributesFile=" + os.DevNull,
		"-c", "submodule.recurse=false", "-c", "remote.origin.mirror=false", "-c", "transfer.fsckObjects=true"}
	cmd := exec.CommandContext(ctx, "git", append(config, args...)...)
	cmd.Dir = dir
	cmd.Env = append(environWithout(gitVariable), "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if dir != l.dir {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_COMMITTER_NAME=Megamind", "GIT_COMMITTER_EMAIL=hive@teams.invalid", "GIT_EDITOR=false")
	}
	cmd.WaitDelay = time.Second
	return cmd
}

func (l landing) fetch(ctx context.Context, branch string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := l.git(ctx, l.dir, "fetch", "--no-tags", "--no-prune", "--no-recurse-submodules", "--no-auto-maintenance", "--refmap=", "origin", "refs/heads/"+branch); err != nil {
		return "", errors.New("Could not fetch the branch from origin.")
	}
	tip, err := l.git(ctx, l.dir, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil || !gitCommitRule.MatchString(tip) {
		return "", errors.New("Could not read the fetched commit.")
	}
	return tip, nil
}

func (l landing) head(ctx context.Context, branch string) (string, error) {
	out, err := l.git(ctx, l.dir, "ls-remote", "--symref", "origin", "HEAD")
	ref, head, _ := strings.Cut(out, "\n")
	id, ok := strings.CutSuffix(head, "\tHEAD")
	if err != nil || ref != "ref: refs/heads/"+branch+"\tHEAD" || !ok || !gitCommitRule.MatchString(id) {
		return "", errors.New("Could not confirm the rule's branch is the default on origin.")
	}
	return id, nil
}

func (l landing) ancestor(ctx context.Context, from, to string) bool {
	_, err := l.git(ctx, l.dir, "merge-base", "--is-ancestor", from, to)
	return err == nil
}

// same: both commits have the same files.
func (l landing) same(ctx context.Context, a, b string) bool {
	one, err := l.git(ctx, l.build, "rev-parse", "--verify", a+"^{tree}")
	two, err2 := l.git(ctx, l.build, "rev-parse", "--verify", b+"^{tree}")
	return err == nil && err2 == nil && one == two
}

// Replaying everything since a guessed merge base can bring back commits
// removed by a force push. Use the worker's starting point, not a guess.
func landBase(ctx context.Context, folder, ref string) string {
	out, err := gitInProject(ctx, folder, "--no-replace-objects", "show-ref", "--verify", "--hash", "refs/megamind/base/"+ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (l landing) replay(ctx context.Context, base, tip string, a TeamAct) (string, error) {
	git := func(args ...string) (string, error) { return l.git(ctx, l.build, args...) }
	if _, err := git("clone", "--shared", "--template=", "--no-checkout", "--no-tags", "--", l.dir, "."); err != nil {
		return "", errors.New("Could not make a private copy.")
	}
	start, end := base, a.Commit
	if a.Act == "revert" {
		start, end = a.Before, a.Landed
	} else if start == "" { // older mm did not record a base: only one commit is safe
		start, _ = git("rev-parse", "--verify", end+"^")
	}
	if !gitCommitRule.MatchString(start) || !l.ancestor(ctx, start, tip) || !l.ancestor(ctx, start, end) || start == end {
		return "", errors.New("The work does not start in the branch's history.")
	}
	merges, err := git("rev-list", "--merges", "-1", start+".."+end)
	if err != nil || merges != "" {
		return "", errors.New("Expected a linear history without merges.")
	}
	if a.Act == "revert" {
		if !l.ancestor(ctx, end, tip) {
			return "", errors.New("The landing to revert is not on this branch.")
		}
		if _, err = git("checkout", "--detach", tip, "--"); err == nil {
			_, err = git("revert", "--no-commit", start+".."+end)
		}
		if err == nil {
			_, err = git("-c", "user.name=Megamind", "-c", "user.email=hive@teams.invalid", "commit", "--no-gpg-sign", "-m", "Revert landing "+end)
		}
	} else if _, err = git("checkout", "--detach", end, "--"); err == nil {
		_, err = git("rebase", "--no-autosquash", "--no-gpg-sign", "--no-rebase-merges", "--no-fork-point", tip)
	}
	if err != nil {
		if files, _ := git("diff", "--name-only", "--diff-filter=U", "--"); files != "" {
			return "", errors.New("Conflict in:\n" + files)
		}
		return "", errors.New("Could not replay the commits.")
	}
	id, err := git("rev-parse", "--verify", "HEAD")
	if err != nil || !gitCommitRule.MatchString(id) {
		return "", errors.New("Could not read the new commit.")
	}
	if _, err := git("merge-base", "--is-ancestor", tip, id); err != nil {
		return "", errors.New("The result is not a fast-forward.")
	}
	if changed, err := git("diff", "--name-only", tip, id, "--"); err != nil || changed == "" {
		return "", errors.New("Nothing changed on top of the branch.")
	}
	return id, nil
}

func (o *teamActOutput) landOutput() string {
	text := o.String()
	// A cut may leave the value of a credential without its name.
	if o.cut {
		head := string(o.head)
		_, tail, _ := strings.Cut(string(o.tail), "\n")
		text = head[:strings.LastIndexByte(head, '\n')+1] + "[...]\n" + tail
	}
	var out teamActOutput
	out.Write([]byte(resultText(strings.ToValidUTF8(text, "?"))))
	return out.String()
}

// A shallow, non-local clone: no hard links, borrowed objects, other refs
// or history. After the first shell starts mm never runs Git in it again.
func (l landing) check(ctx context.Context, id string, a TeamAct) (int, string) {
	if a.Command == "" {
		return 0, "No check was configured."
	}
	dir, err := os.MkdirTemp(filepath.Dir(l.dir), "check-")
	if err != nil {
		return -1, "Could not make the check folder."
	}
	home, tmp := dir+"-home", dir+"-tmp"
	for _, path := range []string{home, tmp} {
		if os.Mkdir(path, 0700) != nil {
			return -1, "Could not make the check folder."
		}
	}
	for _, args := range [][]string{
		{"clone", "--no-local", "--template=", "--depth=1", "--no-tags", "--no-checkout", "--", l.build, "."},
		{"remote", "remove", "origin"}, {"checkout", "--detach", id, "--"},
	} {
		if _, err := l.git(ctx, dir, args...); err != nil {
			return -1, "Could not make the check clone."
		}
	}
	self, err := os.Executable()
	if err != nil {
		return -1, "Could not find mm."
	}
	steps := []string{a.Command}
	if a.Web {
		steps = strings.SplitN(a.Command, "\n", 2)
	}
	p := box.Policy{Home: home, Tmp: tmp, Write: []string{dir, home, tmp}, Web: a.Web}
	var out teamActOutput
	for _, step := range steps {
		cmd, err := box.Command(ctx, self, p, dir, "/bin/sh", "-c", step)
		if err != nil {
			return -1, "Could not start the check in the box."
		}
		began := time.Now()
		state, exit := runActCommand(ctx, cmd, &out)
		if cmd.Process != nil {
			killGroup(ctx, cmd.Process.Pid, began)
		}
		if state != "done" {
			if exit == 0 {
				exit = -1
			}
			return exit, out.landOutput()
		}
		p.Web = false
	}
	return 0, out.landOutput()
}

func (r *teamActRecord) landFailed(why string) {
	var out teamActOutput
	out.Write([]byte(why))
	r.State, r.Exit, r.Output = "failed", -1, out.landOutput()
}

func openLanding(ctx context.Context, dir string) (landing, error) {
	empty, err := gitInProject(ctx, dir, "hash-object", "-t", "tree", "--stdin")
	return landing{dir: dir, build: filepath.Join(filepath.Dir(dir), "build"), empty: strings.TrimSpace(string(empty))}, err
}

func (e *Engine) land(ctx context.Context, r *teamActRecord, a TeamAct) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	lock, err := lockLanding(r.Folder)
	if err != nil {
		r.landFailed("Could not lock the project for landing.")
		return
	}
	defer lock.Close()
	root, err := os.MkdirTemp(e.teamActsDir(), r.ID+"-")
	if err != nil {
		r.landFailed("Could not make a landing folder.")
		return
	}
	r.Work, r.Branch = filepath.Base(root), a.Branch
	dir := filepath.Join(root, "transport")
	if !e.saveTeamAct(*r) || os.Mkdir(dir, 0700) != nil || initTeamActRepo(ctx, r.Folder, dir) != nil {
		r.landFailed("Could not prepare the landing repository.")
		return
	}
	l, err := openLanding(ctx, dir)
	if err != nil {
		r.landFailed("Could not read the landing repository.")
		return
	}
	url, err := l.git(ctx, dir, "remote", "get-url", "--all", "origin")
	pushURL, pushErr := l.git(ctx, dir, "remote", "get-url", "--push", "--all", "origin")
	if err != nil || pushErr != nil || url == "" || strings.ContainsAny(url, "\r\n") || pushURL != url {
		r.landFailed("Expected one origin for both fetch and push.")
		return
	}
	base := landBase(ctx, r.Folder, a.Commit)
	last, _ := gitInProject(ctx, r.Folder, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+a.Branch)
	previous := strings.TrimSpace(string(last))
	for range 4 {
		tip, err := l.fetch(ctx, a.Branch)
		if err != nil {
			r.landFailed(err.Error())
			return
		}
		if previous != "" && !l.ancestor(ctx, previous, tip) {
			r.landFailed("The branch history was rewritten.")
			return
		}
		previous = tip
		head, err := l.head(ctx, a.Branch)
		if err != nil {
			r.landFailed(err.Error())
			return
		}
		if head != tip {
			continue
		}
		if os.Mkdir(l.build, 0700) != nil {
			r.landFailed("Could not make a replay folder.")
			return
		}
		id, err := l.replay(ctx, base, tip, a)
		if err != nil {
			r.landFailed(err.Error())
			return
		}
		if a.Act == "revert" && l.same(ctx, a.Before, id) {
			// What was there may fail the check itself: often that is why the hive changed it.
			r.Exit, r.Output = 0, "The branch is exactly as it was before the landing. No check ran."
		} else if r.Exit, r.Output = l.check(ctx, id, a); r.Exit != 0 {
			r.State = "failed"
			return
		}
		// Without this boundary a plain fast-forward could silently restore
		// old main if origin rewound just as push opened its connection.
		boundary := filepath.Join(root, "boundary")
		if err := os.WriteFile(boundary, []byte(tip+"\n"), 0600); err != nil {
			r.landFailed("Could not pin the branch tip.")
			return
		}
		r.State, r.Before, r.Landed = "pushing", tip, id
		if !e.saveTeamAct(*r) {
			r.landFailed("Could not save the push.")
			return
		}
		if !e.landGate(ctx, r, "pushing") {
			return
		}
		// A normal push refuses divergence, but not a rewind to an ancestor.
		head, err = l.head(ctx, a.Branch)
		if err != nil {
			r.landFailed(err.Error())
			return
		}
		if head == tip {
			cmd := l.command(ctx, dir, "push", "--no-verify", "--no-signed", "--no-follow-tags", "--recurse-submodules=no", "origin", id+":refs/heads/"+a.Branch)
			cmd.ExtraFiles = []*os.File{lock}
			cmd.Env = append(cmd.Env, "GIT_SHALLOW_FILE="+boundary, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+filepath.Join(l.build, ".git/objects"))
			if err := cmd.Run(); err == nil {
				r.State = "done"
				return
			}
			// A lost reply is not a failed push. Look before deciding to retry.
			if !l.moved(ctx, r) {
				return
			}
		}
		if !e.landGate(ctx, r, "checking") {
			return
		}
		r.State = "accepted"
		if !e.saveTeamAct(*r) || os.RemoveAll(l.build) != nil {
			r.landFailed("Could not prepare the retry.")
			return
		}
	}
	r.landFailed("The branch kept moving. Stopped after three retries.")
}

func (e *Engine) landGate(ctx context.Context, r *teamActRecord, state string) bool {
	if err := e.postTeamAct(ctx, *r, state); err != nil {
		if remote.HTTPStatus(err) == http.StatusConflict {
			r.State = "closed" // a correction or a stop already closed it
		} else {
			r.landFailed("Could not confirm permission to push.")
		}
		return false
	}
	return true
}

// Recovery never runs a check or pushes. Even if the reply was lost before
// the push started, the only question left is what is on the branch now.
func (e *Engine) settleLanding(ctx context.Context, r *teamActRecord) bool {
	lock, err := lockLanding(r.Folder)
	if err != nil {
		return false
	}
	defer lock.Close()
	l, err := openLanding(ctx, filepath.Join(e.teamActsDir(), r.Work, "transport"))
	if err != nil {
		return false
	}
	if l.moved(ctx, r) {
		r.landFailed("The push was interrupted. The commit is not on the branch.")
	}
	return r.State != "pushing"
}

// Only a definite negative on a different tip allows another attempt. The
// replay repository knows the commit even if it never reached origin.
func (l landing) moved(ctx context.Context, r *teamActRecord) bool {
	tip, err := l.fetch(ctx, r.Branch)
	if err != nil {
		return false // leave pushing on disk
	}
	_, err = l.git(ctx, l.build, "merge-base", "--is-ancestor", r.Landed, tip)
	if err == nil {
		r.State = "done"
		return false
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
		return false
	}
	if tip == r.Before {
		r.landFailed("The push did not reach the branch.")
		return false
	}
	return true
}
