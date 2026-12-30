package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"megamind/node/internal/remote"
)

// What mm adds to hive_land and hive_check, which the hive only asks for, and
// the branch that gives a person the commit of their work on the hive's computer.

// RemoteBranch is the default branch of the project as its remote has it now, or
// "": the local origin/HEAD can be old.
func (e *Engine) RemoteBranch(ctx context.Context, company, project string) string {
	folder, code := e.projectFolder(e.activeAccount(), company, project)
	if code != "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, _ := gitInProject(ctx, folder, "ls-remote", "--symref", "origin", "HEAD")
	ref, _, _ := strings.Cut(string(out), "\tHEAD")
	branch, ok := strings.CutPrefix(ref, "ref: refs/heads/")
	if !ok || !worktreeRef.MatchString(branch) {
		return ""
	}
	return branch
}

// ShowLanding sends the changes of a landing that waits, so that a person sees
// what they say yes to: exactly the commits that go on main, or with before
// (of a revert) the way back from commit to it.
func (e *Engine) ShowLanding(ctx context.Context, command, project, id, commit, before string) error {
	r := e.teamRunCopy(command)
	if r == nil || !hubItemID.MatchString(id) || !gitCommitRule.MatchString(commit) || before != "" && !gitCommitRule.MatchString(before) {
		return errors.New("no such landing")
	}
	folder, code := e.projectFolder(r.Account, r.Company, project)
	if code != "" {
		return errors.New(code)
	}
	from, to := landBase(ctx, folder, commit), commit
	switch {
	case before != "":
		e.fetchProject(ctx, folder) // what mm landed is at the remote first
		from, to = commit, before
	case from == "": // as a landing does (replay)
		from = commit + "^"
	}
	files, diff, err := commitDiff(ctx, folder, from, to)
	if err != nil {
		return err
	}
	cut := len(diff) > teamDiffMax
	if cut {
		diff = strings.ToValidUTF8(diff[:teamDiffMax], "")
	}
	lease, err := e.teamLease(ctx, r)
	if err != nil {
		return err
	}
	defer lease.Close()
	return e.hub.TeamAct(lease.ctx, lease.Company, lease.bearer, id, map[string]any{"state": "changes", "files": files, "diff": diff, "cut": cut})
}

var workBranch = regexp.MustCompile(`^megamind/[a-z0-9]{1,40}$`)

func (a TeamAct) validBranch() bool {
	return workerName.MatchString(a.Team) && remote.ProjectID.MatchString(a.Project) && gitCommitRule.MatchString(a.Commit) &&
		workBranch.MatchString(a.Branch) && a.Command == "" && a.Before == "" && a.Landed == ""
}

// pushWork puts the accepted commit of a person's work where they can fetch it:
// their own computer does not have it. Never by force, so that nothing is lost
// that somebody added there.
func (e *Engine) pushWork(ctx context.Context, r *teamActRecord, a TeamAct) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, err := gitInProject(ctx, r.Folder, "-c", "core.hooksPath="+os.DevNull, "push", "--quiet", "--no-verify", "--no-signed", "--no-follow-tags", "--recurse-submodules=no", "origin", a.Commit+":refs/heads/"+a.Branch)
	if err == nil {
		r.State, r.Output = "done", "The commit is on the branch "+a.Branch+"."
		return
	}
	why := err.Error()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		why = oneLine(string(exit.Stderr), 300)
	}
	r.landFailed("The commit is not on the branch " + a.Branch + ", only on this computer: " + why)
}
