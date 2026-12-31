package engine

import (
	"cmp"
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
// merge nor checkout can run their filters, merge drivers or signing tools.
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
			"GIT_COMMITTER_NAME=Megamind", "GIT_COMMITTER_EMAIL=hive@teams.invalid", "GIT_AUTHOR_NAME=Megamind", "GIT_AUTHOR_EMAIL=hive@teams.invalid")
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

// workBase is the commit the work at ref began with, or "" when that mm did not
// record it. A guessed merge base can bring back commits that a force push removed.
func workBase(ctx context.Context, folder, ref string) string {
	out, err := gitInProject(ctx, folder, "--no-replace-objects", "show-ref", "--verify", "--hash", "refs/megamind/base/"+ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// landBase is where the changes begin that a landing of commit brings, and that
// a person is shown. Without a record only one commit is safe.
func landBase(ctx context.Context, folder, commit string) string {
	return cmp.Or(workBase(ctx, folder, commit), commit+"^")
}

// put makes the one commit that goes on the branch: its parent is tip. So what
// lies between before and landed is this landing, never the push of somebody else.
func (l landing) put(ctx context.Context, base, tip string, a TeamAct) (string, error) {
	git := func(args ...string) (string, error) { return l.git(ctx, l.build, args...) }
	if _, err := git("clone", "--shared", "--template=", "--no-checkout", "--no-tags", "--", l.dir, "."); err != nil {
		return "", errors.New("Could not make a private copy.")
	}
	how := l.merge
	if a.Act == "revert" {
		how = l.back
	}
	tree, message, author, err := how(ctx, base, tip, a)
	if err != nil {
		return "", err
	}
	if now, err := git("rev-parse", "--verify", tip+"^{tree}"); err != nil || now == tree {
		return "", errors.New("Nothing changed on top of the branch.")
	}
	cmd := l.command(ctx, l.build, "commit-tree", "-p", tip, "-m", message, tree)
	cmd.Env = append(cmd.Env, author...)
	out, err := cmd.Output()
	id := strings.TrimSpace(string(out))
	if err != nil || !gitCommitRule.MatchString(id) {
		return "", errors.New("Could not make the new commit.")
	}
	if _, err := git("update-ref", "--no-deref", "HEAD", id); err != nil { // check clones it
		return "", errors.New("Could not keep the new commit.")
	}
	return id, nil
}

// merge brings all the work changed since base to tip, at once. Commit by commit
// Git leaves out one that was landed and taken back, and an experiment the work
// dropped again can undo what somebody else did meanwhile.
func (l landing) merge(ctx context.Context, base, tip string, a TeamAct) (tree, message string, author []string, err error) {
	git := func(args ...string) (string, error) { return l.git(ctx, l.build, args...) }
	fail := func(why string) (string, string, []string, error) { return "", "", nil, errors.New(why) }
	start, err := git("rev-parse", "--verify", base+"^{commit}")
	if err != nil || start == a.Commit || !l.ancestor(ctx, start, tip) || !l.ancestor(ctx, start, a.Commit) {
		return fail("The work does not start in the branch's history.")
	}
	if merges, err := git("rev-list", "--merges", "-1", start+".."+a.Commit); err != nil || merges != "" {
		return fail("Expected a linear history without merges.")
	}
	out, err := git("log", "--reverse", "--date=raw", "--format=%s%x00%an%x00%ae%x00%ad", start+".."+a.Commit, "--")
	if err != nil || out == "" {
		return fail("Could not read the commits of the work.")
	}
	var subjects, last []string
	for line := range strings.SplitSeq(out, "\n") {
		last = strings.Split(line, "\x00")
		subjects = append(subjects, last[0])
	}
	if len(last) != 4 {
		return fail("Could not read the author of the work.")
	}
	out, err = git("merge-tree", "--write-tree", "--name-only", "--no-messages", "--merge-base="+start, tip, a.Commit)
	tree, files, _ := strings.Cut(out, "\n")
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return fail("Conflict in:\n" + files)
	}
	if err != nil {
		return fail("Could not merge the work (this needs Git 2.41 or newer).")
	}
	message = cmp.Or(plainTitle(a.Title), last[0])
	if len(subjects) > 1 || message != last[0] {
		message += "\n\n* " + strings.Join(subjects, "\n* ")
	}
	return tree, message, []string{"GIT_AUTHOR_NAME=" + last[1], "GIT_AUTHOR_EMAIL=" + last[2], "GIT_AUTHOR_DATE=@" + last[3]}, nil
}

// back takes a landing back, only while it is the newest of the branch: the work
// of others is never undone with it. The files are then those of before.
func (l landing) back(ctx context.Context, _, tip string, a TeamAct) (tree, message string, author []string, err error) {
	git := func(args ...string) (string, error) { return l.git(ctx, l.build, args...) }
	fail := func(why string) (string, string, []string, error) { return "", "", nil, errors.New(why) }
	if tip != a.Landed {
		return fail("Something else came on the branch after this landing, so Megamind does not take it back: that would touch the work of others. Repair it with a new work, or ask a person.")
	}
	if parent, err := git("rev-parse", "--verify", a.Landed+"^"); err != nil || parent != a.Before {
		return fail("This is not one landing: there is more between the two commits.")
	}
	if tree, err = git("rev-parse", "--verify", a.Before+"^{tree}"); err != nil {
		return fail("Could not read what was there before.")
	}
	subject, err := git("log", "-1", "--format=%s", a.Landed, "--")
	if err != nil {
		return fail("Could not read the landing.")
	}
	return tree, "Take back: " + subject + "\n\nThis reverts commit " + a.Landed + ".", nil, nil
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
			r.landFailed("Could not make a folder for the new commit.")
			return
		}
		id, err := l.put(ctx, base, tip, a)
		if err != nil {
			r.landFailed(err.Error())
			return
		}
		if a.Act == "revert" {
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
		// Nothing is asked in between: with the boundary Git itself refuses the
		// push when the branch is not exactly at tip.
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
// other repository knows the commit even if it never reached origin.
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
