package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"megamind/node/internal/fsx"
	"megamind/node/internal/remote"
)

// TeamAct comes only from the company's open command, never from a session.
type TeamAct struct {
	ID      string `json:"id"`
	Team    string `json:"team"`
	Project string `json:"project"`
	Commit  string `json:"commit"`
	Branch  string `json:"branch"`
	Command string `json:"command"`
	Digest  string `json:"digest"`
	Act     string `json:"act,omitempty"`
	Web     bool   `json:"web,omitempty"`
	Live    bool   `json:"live,omitempty"`
	Rev     int    `json:"rev,omitempty"`
	Before  string `json:"before,omitempty"`
	Landed  string `json:"landed,omitempty"`
	Title   string `json:"title,omitempty"` // of the work: words for the commit, not part of the digest
}

var actTaskID = regexp.MustCompile(`^[a-z0-9]{1,40}$`)

func (a TeamAct) valid() bool {
	if !hubItemID.MatchString(a.ID) || !teamNameRule.MatchString(a.Team) ||
		len(a.Command) > 8192 || strings.ContainsRune(a.Command, 0) || !utf8.ValidString(a.Command) {
		return false
	}
	if a.Act == "branch" {
		return a.validBranch()
	}
	if a.Act != "" {
		return a.validLanding()
	}
	if strings.TrimSpace(a.Command) == "" || a.Web || a.Live || a.Rev != 0 || a.Before != "" || a.Landed != "" {
		return false
	}
	if a.Project == "" {
		return a.Commit == "" && a.Branch == ""
	}
	if a.Branch != "" {
		task, ok := strings.CutPrefix(a.Branch, "team/"+a.Team+"/")
		if !ok || !actTaskID.MatchString(task) {
			return false
		}
	}
	return remote.ProjectID.MatchString(a.Project) && gitCommitRule.MatchString(a.Commit)
}

// There is deliberately no command on disk. After a restart mm can only report.
type teamActRecord struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Account string `json:"account,omitempty"`
	Slug    string `json:"slug,omitempty"`
	Device  string `json:"device,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Work    string `json:"work,omitempty"`
	Exit    int    `json:"exit,omitempty"`
	Output  string `json:"output,omitempty"`
	Branch  string `json:"branch,omitempty"`
	Before  string `json:"before,omitempty"`
	Landed  string `json:"landed,omitempty"`
	Folder  string `json:"folder,omitempty"`
	unsaved bool   // retry a failed disk write before contacting the server
}

func (e *Engine) teamActsDir() string {
	return filepath.Join(e.opt.Layout.State, "team-acts")
}

func (e *Engine) startTeamAct(account, slug, device string, a TeamAct) string {
	// Same bytes as approvalDigest on the server, including the exact whitespace.
	fields := []string{slug, a.Project, device, a.Commit, a.Command}
	if a.Act != "" {
		fields = append(fields, a.Act, a.Branch, strconv.FormatBool(a.Web), strconv.Itoa(a.Rev), a.Before, a.Landed, strconv.FormatBool(a.Live))
	}
	raw, _ := json.Marshal(fields)
	sum := sha256.Sum256(raw)
	if a.Digest != hex.EncodeToString(sum[:]) {
		return "digest_mismatch"
	}
	if device == "" || !a.valid() {
		return "invalid_request"
	}
	if runtime.GOOS == "windows" {
		return "unsupported"
	}
	r := teamActRecord{ID: a.ID, State: "accepted", Account: account, Slug: slug, Device: device}
	if a.Act != "" {
		r.Branch = a.Branch
	}
	if a.Project != "" {
		folder, code := e.projectFolder(account, slug, a.Project)
		if code != "" {
			return code
		}
		r.Folder = folder
	}
	e.mu.Lock()
	if a.Act != "" && !slices.Contains(e.statusLocked(account, slug).features, "hive_v1") {
		e.mu.Unlock()
		return "unsupported"
	}
	b, err := e.bindingLocked(account, slug)
	if err == nil && b.dev.DeviceID == device {
		r.Origin = b.dev.Company.Origin()
	}
	e.mu.Unlock()
	if r.Origin == "" {
		return "workspace_profile_mismatch"
	}
	if err := e.claimTeamAct(r); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "already_started"
		}
		e.logf("mm: record approval %s: %v", a.ID, err)
		return "execution_failed"
	}
	ctx, cancel := e.teamActContext()
	e.bg.Go(func() {
		defer cancel()
		e.runTeamAct(ctx, r, a)
	})
	return ""
}

func (e *Engine) claimTeamAct(r teamActRecord) error {
	dir := e.teamActsDir()
	if err := fsx.ProtectDir(dir); err != nil {
		return err
	}
	// Publish a complete record without ever replacing a previous claim.
	tmp := filepath.Join(dir, "."+randomHex(16))
	data, _ := json.Marshal(r)
	if err := fsx.WriteFile(tmp, data); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, filepath.Join(dir, r.ID+".json")); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (e *Engine) saveTeamAct(r teamActRecord) bool {
	data, _ := json.Marshal(r)
	if err := fsx.WriteFile(filepath.Join(e.teamActsDir(), r.ID+".json"), data); err != nil {
		e.logf("mm: save approval %s: %v", r.ID, err)
		return false
	}
	return true
}

// The inbox runner can change on bearer rotation. Only stopAll, which Run
// calls before waiting for bg, should interrupt an approved command.
func (e *Engine) teamActContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	enabled := func() bool {
		e.runners.mu.Lock()
		defer e.runners.mu.Unlock()
		return e.runners.enabled
	}
	if !enabled() {
		if e.commands.Load() != 0 {
			cancel() // stopAll raced the inbox handler
		}
		return ctx, cancel
	}
	// Keep self-update from cutting a command short after its handler returns.
	e.commands.Add(1)
	e.bg.Go(func() {
		defer e.commands.Add(-1)
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for enabled() {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
		cancel()
	})
	return ctx, cancel
}

func (e *Engine) postTeamAct(ctx context.Context, r teamActRecord, state string) error {
	lease, err := e.OpenHubProxy(ctx, r.Account, r.Slug)
	if err != nil {
		return err
	}
	defer lease.Close()
	// A later enrollment, even of the same slug, must not receive this output.
	if lease.dev.DeviceID != r.Device || lease.Company.Origin() != r.Origin {
		return ErrHubProxyAccountChanged
	}
	body := map[string]any{"state": state}
	if state == "pushing" {
		body["before"], body["landed"] = r.Before, r.Landed
	}
	if state == "done" || state == "failed" {
		body["exit"], body["output"] = r.Exit, r.Output
	}
	return e.hub.TeamAct(lease.ctx, lease.Company, lease.bearer, r.ID, body)
}

func (e *Engine) beginTeamAct(ctx context.Context, r teamActRecord) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	uncertain := false
	for {
		err := e.postTeamAct(ctx, r, "started")
		if err == nil {
			return ctx.Err()
		}
		status := remote.HTTPStatus(err)
		switch {
		case status == http.StatusConflict && uncertain:
			// The server may have accepted our own earlier claim.
			return errors.New("unconfirmed start")
		case status == http.StatusConflict || status == http.StatusNotFound || status == http.StatusForbidden || status/100 == 2:
			return err
		case status == 0 || status/100 == 5:
			uncertain = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (r *teamActRecord) neverRan(why string) {
	r.State, r.Exit, r.Output = "failed", -1, "It never ran: "+why
}

func (e *Engine) runTeamAct(ctx context.Context, r teamActRecord, a TeamAct) {
	var refs map[string]actRef
	if err := e.beginTeamAct(ctx, r); err == nil {
		if a.Act == "branch" {
			e.pushWork(ctx, &r, a)
		} else if a.Act != "" {
			e.land(ctx, &r, a)
			if r.State == "closed" {
				if e.saveTeamAct(teamActRecord{ID: r.ID, State: "closed"}) {
					e.removeTeamActFolder(r)
				}
				return
			}
			if r.State == "pushing" { // lost the answer and cannot see the branch yet
				e.teamActQueue().add(r)
				return
			}
		} else {
			refs = e.executeTeamAct(ctx, &r, a)
		}
	} else if remote.HTTPStatus(err) != 0 {
		// The server refused the claim. There is no result to send.
		if err := fsx.Remove(filepath.Join(e.teamActsDir(), r.ID+".json")); err != nil {
			e.logf("mm: forget approval %s: %v", r.ID, err)
		}
		return
	} else {
		r.neverRan("mm could not confirm the start with the server.")
	}
	// A slow cleanup must not leave a known result looking unknown on disk.
	r.unsaved = !e.saveTeamAct(r)
	if r.State == "done" && refs != nil {
		kept, err := syncTeamActRefs(ctx, r.Folder, filepath.Join(e.teamActsDir(), r.Work), refs)
		if err != nil {
			e.logf("mm: update project refs after approval %s: %v", r.ID, err)
		}
		if len(kept) > 0 {
			var out teamActOutput
			fmt.Fprintf(&out, "[Megamind: in the project's folder these branches stay as they were, because they are checked out there, have other commits or differ only in case from another: %s]\n%s", strings.Join(kept, ", "), r.Output)
			r.Output = out.String()
			r.unsaved = !e.saveTeamAct(r)
		}
	}
	if !r.unsaved {
		e.removeTeamActFolder(r)
	}
	e.reportTeamAct(ctx, r)
}

func (e *Engine) executeTeamAct(ctx context.Context, r *teamActRecord, a TeamAct) map[string]actRef {
	dir, err := os.MkdirTemp(e.teamActsDir(), r.ID+"-")
	if err != nil {
		r.neverRan("mm could not make a temporary folder.")
		return nil
	}
	r.Work = filepath.Base(dir)
	if !e.saveTeamAct(*r) {
		r.neverRan("mm could not save the temporary folder.")
		return nil
	}
	var refs map[string]actRef
	if r.Folder != "" {
		refs, err = checkoutTeamAct(ctx, r.Folder, dir, a)
		if err != nil {
			e.logf("mm: check out approval %s: %v", r.ID, err)
			r.neverRan("mm could not check out a clean copy of the approved commit (this needs Git 2.41 or newer).")
			return nil
		}
	}
	// After this fsync a crash means unknown, even if it preceded exec.
	r.State = "running"
	if ctx.Err() != nil || !e.saveTeamAct(*r) {
		r.neverRan("mm stopped or could not record the start.")
		return nil
	}
	r.State, r.Exit, r.Output = runTeamShell(ctx, dir, a.Command)
	return refs
}

// A worktree shares branches. Borrow only objects, so taking another run's
// commits cannot change what the approved branch names.
func initTeamActRepo(ctx context.Context, folder, dir string) error {
	if !isGitRoot(ctx, folder) {
		return errors.New("not a project root")
	}
	info, err := gitInProject(ctx, folder, "rev-parse", "--show-object-format", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	format, common, _ := strings.Cut(strings.TrimSuffix(string(info), "\n"), "\n")
	if !filepath.IsAbs(common) || strings.ContainsAny(common, "\r\n") {
		return errors.New("invalid Git directory")
	}
	if _, err := gitInProject(ctx, dir, "-c", "core.hooksPath="+os.DevNull, "-c", "init.defaultRefFormat=files", "init", "--template=", "--object-format="+format); err != nil {
		return err
	}
	dot := filepath.Join(dir, ".git")
	objects := filepath.Join(common, "objects") + "\n"
	if err := os.WriteFile(filepath.Join(dot, "objects/info/alternates"), []byte(objects), 0o600); err != nil {
		return err
	}
	if shallow, err := os.ReadFile(filepath.Join(common, "shallow")); err == nil {
		if err := os.WriteFile(filepath.Join(dot, "shallow"), shallow, 0o600); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Keep the person's settings, remotes and hooks, but never check out into their folder.
	path := filepath.Join(dot, "config")
	config, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	settings, err := actSettings(ctx, folder, dir)
	if err != nil {
		return err
	}
	config = append(append(config, '\n'), settings...)
	config = fmt.Appendf(config, "[core]\n\tbare = false\n\tworktree = ..\n")
	if _, err := gitInProject(ctx, folder, "config", "--get", "core.hooksPath"); err != nil {
		config = fmt.Appendf(config, "\thooksPath = %q\n", filepath.Join(common, "hooks"))
	}
	// Git LFS keeps its files beside the repository, not among the objects.
	set, _ := gitInProject(ctx, folder, "config", "--get", "lfs.storage")
	storage := cmp.Or(strings.TrimSpace(string(set)), "lfs")
	if !filepath.IsAbs(storage) {
		storage = filepath.Join(common, storage)
	}
	config = fmt.Appendf(config, "[lfs]\n\tstorage = %q\n", storage)
	return os.WriteFile(path, config, 0o600)
}

type gitSetting struct{ scope, origin, key, value string }

func gitSettings(ctx context.Context, dir string, git ...string) (out []gitSetting, err error) {
	list, err := gitInProject(ctx, dir, append(git, "config", "--list", "--includes", "--show-scope", "--show-origin", "--null")...)
	if err != nil {
		return nil, err
	}
	fields := strings.Split(string(list), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		key, value, ok := strings.Cut(fields[i+2], "\n")
		if !ok {
			value = "true" // a name alone
		}
		out = append(out, gitSetting{fields[i], fields[i+1], key, value})
	}
	return out, nil
}

// actSettings are, as Git resolved them in the project's folder, the settings
// Git would not find by itself in dir: the project's and the worktree's own, and
// the person's that an includeIf takes because of the folder or the branch.
func actSettings(ctx context.Context, folder, dir string) ([]byte, error) {
	there, err := gitSettings(ctx, folder)
	if err != nil {
		return nil, err
	}
	// Those the person has in any folder: read as if there were no repository.
	here, err := gitSettings(ctx, dir, "--git-dir="+filepath.Join(dir, "none"))
	if err != nil {
		return nil, err
	}
	var out []byte
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	add := func(key, value string) {
		section, name := key[:strings.Index(key, ".")], key[strings.LastIndex(key, ".")+1:]
		switch {
		case section == "include" || section == "includeif" || section == "extensions":
			return
		case section == "core" && slices.Contains([]string{"bare", "worktree", "repositoryformatversion", "sparsecheckout", "sparsecheckoutcone"}, name):
			return
		}
		if len(key) > len(section)+len(name)+1 {
			section += ` "` + quote.Replace(key[len(section)+1:len(key)-len(name)-1]) + `"`
		}
		out = fmt.Appendf(out, "[%s]\n\t%s = \"%s\"\n", section, name, quote.Replace(value))
	}
	again := map[string]bool{} // an includeIf sets it: all its values, in the person's order
	for i, s := range there {
		if s.scope != "local" && s.scope != "worktree" && !again[s.key] {
			if s.scope == "command" || slices.ContainsFunc(here, func(h gitSetting) bool { return h.origin == s.origin }) {
				continue
			}
			again[s.key] = true
			if strings.HasPrefix(s.key, "credential.") && strings.HasSuffix(s.key, ".helper") {
				add(s.key, "") // Git asks every helper; this forgets those it read before
			}
			for _, earlier := range there[:i] {
				if earlier.key == s.key {
					add(s.key, earlier.value)
				}
			}
		}
		add(s.key, s.value)
	}
	return out, nil
}

func checkoutTeamAct(ctx context.Context, folder, dir string, a TeamAct) (map[string]actRef, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := initTeamActRepo(ctx, folder, dir); err != nil {
		return nil, err
	}
	refs, err := teamActRefs(ctx, folder)
	if err != nil {
		return nil, err
	}
	if a.Branch != "" {
		refs["refs/heads/"+a.Branch] = actRef{id: a.Commit}
	}
	// In one file: as files of their own, two names that differ only in case are one on a Mac.
	var packed strings.Builder
	for name, ref := range refs {
		fmt.Fprintf(&packed, "%s %s\n", ref.id, name)
	}
	if packed.Len() > 0 {
		if err := os.WriteFile(filepath.Join(dir, ".git/packed-refs"), []byte(packed.String()), 0o600); err != nil {
			return nil, err
		}
	}
	// Neither checkout nor the clean-tree check may invoke a filter named
	// by the approved revision.
	empty, err := gitInProject(ctx, dir, "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return nil, err
	}
	git := func(args ...string) ([]byte, error) {
		config := []string{"--attr-source=" + strings.TrimSpace(string(empty)), "--no-replace-objects",
			"-c", "core.hooksPath=" + os.DevNull, "-c", "core.attributesFile=" + os.DevNull,
			"-c", "core.sparseCheckout=false", "-c", "submodule.recurse=false"}
		return gitInProject(ctx, dir, append(config, args...)...)
	}
	if _, err := git("checkout", "--detach", "--force", a.Commit, "--"); err != nil {
		return nil, err
	}
	head, err := git("rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(string(head)) != a.Commit {
		return nil, errors.New("wrong commit")
	}
	status, err := git("status", "--porcelain", "--untracked-files=all")
	if err != nil || len(status) != 0 {
		return nil, errors.New("checkout is not clean")
	}
	return refs, nil
}

func actGitInput(ctx context.Context, dir, input string, args ...string) error {
	config := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull}
	cmd := exec.CommandContext(ctx, "git", append(config, args...)...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(input)
	cmd.Env = append(environWithout(gitVariable), "GIT_ATTR_NOSYSTEM=1")
	return cmd.Run()
}

type actRef struct {
	id           string
	directCommit bool
}

// Git can also resolve a short team branch name through a tag or another ref.
var actTeamRef = regexp.MustCompile(`^refs/(heads|tags)/team/|^refs/remotes/.+/team/|/team/[^/]+/[^/]+$`)

func teamActRefs(ctx context.Context, dir string) (map[string]actRef, error) {
	out, err := gitInProject(ctx, dir, "for-each-ref", "--format=%(refname) %(objectname) %(objecttype) %(symref)",
		"refs/heads", "refs/remotes", "refs/tags")
	if err != nil {
		return nil, err
	}
	refs := make(map[string]actRef)
	for line := range strings.Lines(string(out)) {
		fields := strings.Split(strings.TrimSuffix(line, "\n"), " ")
		if len(fields) == 4 && !actTeamRef.MatchString(fields[0]) {
			refs[fields[0]] = actRef{id: fields[1], directCommit: fields[2] == "commit" && fields[3] == ""}
		}
	}
	return refs, nil
}

// syncTeamActRefs brings what the command changed to the project, and names the
// branches and tags it could not bring there.
func syncTeamActRefs(ctx context.Context, folder, dir string, before map[string]actRef) (kept []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	after, err := teamActRefs(ctx, dir)
	if err != nil {
		return nil, err
	}
	fetch := func(specs string) error {
		return actGitInput(ctx, folder, specs, "fetch", "--stdin", "--no-tags", "--no-prune",
			"--show-forced-updates", "--no-recurse-submodules", "--no-write-fetch-head", dir)
	}
	// Where names that differ only in case are one file, Git would move the other one.
	names := map[string]map[string]bool{}
	if fold, _ := gitInProject(ctx, folder, "config", "--type=bool", "--get", "core.ignorecase"); strings.TrimSpace(string(fold)) == "true" {
		now, err := teamActRefs(ctx, folder)
		if err != nil {
			return nil, err
		}
		for _, refs := range []map[string]actRef{before, after, now} {
			for name := range refs {
				low := strings.ToLower(name)
				if names[low] == nil {
					names[low] = map[string]bool{}
				}
				names[low][name] = true
			}
		}
	}
	// Don't restore untouched refs that moved in the project during the act.
	var specs strings.Builder
	for name, ref := range after {
		old := before[name]
		if len(names[strings.ToLower(name)]) > 1 {
			if old.id != ref.id && !strings.HasPrefix(name, "refs/remotes/") {
				kept = append(kept, name)
			}
			continue
		}
		// Fetch follows symbolic refs and only checks fast-forwards between commits.
		tracking := strings.HasPrefix(name, "refs/remotes/") && ref.directCommit && (old.id == "" || old.directCommit)
		newTag := strings.HasPrefix(name, "refs/tags/") && old.id == ""
		if old.id != ref.id && (tracking || newTag) {
			fmt.Fprintf(&specs, "%s:%s\n", name, name)
		}
		if strings.HasPrefix(name, "refs/heads/") && old.id != ref.id && fetch(name+":"+name+"\n") != nil {
			kept = append(kept, name)
		}
	}
	if specs.Len() > 0 {
		err = fetch(specs.String())
	}
	if len(kept) > 0 {
		// Git also refuses a branch that is there already.
		if now, nowErr := teamActRefs(ctx, folder); nowErr == nil {
			kept = slices.DeleteFunc(kept, func(name string) bool { return now[name].id == after[name].id })
		}
		for i := range kept {
			kept[i] = strings.TrimPrefix(kept[i], "refs/heads/")
		}
		slices.Sort(kept)
	}
	return kept, err
}

func (e *Engine) removeTeamActFolder(r teamActRecord) {
	if !strings.HasPrefix(r.Work, r.ID+"-") || filepath.Base(r.Work) != r.Work {
		return
	}
	if err := os.RemoveAll(filepath.Join(e.teamActsDir(), r.Work)); err != nil {
		e.logf("mm: remove temporary folder for %s: %v", r.ID, err)
	}
}

func runTeamShell(ctx context.Context, dir, command string) (string, int, string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = dir
	env := cmd.Environ()
	cmd.Env = env[:0]
	for _, pair := range env {
		if !strings.HasPrefix(pair, "MEGAMIND_") && !strings.HasPrefix(pair, "GIT_") {
			cmd.Env = append(cmd.Env, pair)
		}
	}
	var out teamActOutput
	state, exit := runActCommand(ctx, cmd, &out)
	return state, exit, out.String()
}

func runActCommand(ctx context.Context, cmd *exec.Cmd, out *teamActOutput) (string, int) {
	groupAgent(cmd)
	cmd.Cancel = func() error { return stopAgentTree(ctx, cmd.Process, 0) }
	cmd.WaitDelay = time.Second
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	if err == nil {
		return "done", 0
	}
	if cmd.ProcessState == nil {
		fmt.Fprintf(out, "It never ran: %v", err)
		return "failed", -1
	}
	if ctx.Err() != nil {
		fmt.Fprintf(out, "\nmm stopped the command: %v", ctx.Err())
		return "failed", -1
	}
	return "failed", cmd.ProcessState.ExitCode()
}

// Keep the beginning and end even when a command writes for half an hour. Both,
// and a line of mm's own, fit the 6000 characters the server takes.
const teamActTail = 3800

type teamActOutput struct {
	head, tail []byte
	cut        bool
}

func (o *teamActOutput) Write(p []byte) (int, error) {
	n := len(p)
	h := min(n, 2048-len(o.head))
	o.head = append(o.head, p[:h]...)
	p = p[h:]
	if len(o.tail)+len(p) > teamActTail {
		o.cut = true
	}
	if len(p) >= teamActTail {
		o.tail = append(o.tail[:0], p[len(p)-teamActTail:]...)
	} else {
		if drop := len(o.tail) + len(p) - teamActTail; drop > 0 {
			o.tail = o.tail[:copy(o.tail, o.tail[drop:])]
		}
		o.tail = append(o.tail, p...)
	}
	return n, nil
}

func (o *teamActOutput) String() string {
	sep := ""
	if o.cut {
		sep = "\n[...]\n"
	}
	return string(o.head) + sep + string(o.tail)
}

// The queue belongs to one state directory. Disk, not the queue, decides
// whether a command has run. An idle sweep need not open any files.
var teamActQueues sync.Map // directory -> *teamActQueue

type teamActQueue struct {
	mu      sync.Mutex
	pending []teamActRecord
	sending bool
	gc      time.Time
}

func (e *Engine) teamActQueue() *teamActQueue {
	q, _ := teamActQueues.LoadOrStore(e.teamActsDir(), &teamActQueue{})
	return q.(*teamActQueue)
}

func (q *teamActQueue) add(r teamActRecord) {
	q.mu.Lock()
	q.pending = append(q.pending, r)
	q.mu.Unlock()
}

func (e *Engine) loadTeamActs() {
	teamActQueues.Store(e.teamActsDir(), &teamActQueue{gc: e.opt.Now().Add(24 * time.Hour)})
	e.readTeamActs(true)
}

func (e *Engine) readTeamActs(startup bool) {
	dir := e.teamActsDir()
	if err := fsx.ProtectDir(dir); err != nil {
		e.logf("mm: team approvals: %v", err)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		e.logf("mm: read team approvals: %v", err)
		return
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !hubItemID.MatchString(id) || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		var r teamActRecord
		if err != nil || json.Unmarshal(raw, &r) != nil || r.ID != id {
			e.logf("mm: unreadable approval %s", id)
			continue
		}
		if r.Account != "" {
			if startup {
				e.recoverTeamAct(r)
			}
			continue
		}
		if info, err := entry.Info(); err == nil && e.opt.Now().Sub(info.ModTime()) >= 30*24*time.Hour {
			if err := fsx.Remove(path); err != nil {
				e.logf("mm: forget approval %s: %v", id, err)
			}
		}
	}
}

func (e *Engine) recoverTeamAct(r teamActRecord) {
	switch r.State {
	case "pushing":
		e.teamActQueue().add(r)
		return
	case "running", "accepted":
		if r.State == "running" {
			r.State = "unknown"
		} else if r.Branch != "" {
			r.landFailed("mm stopped before pushing.")
		} else {
			r.neverRan("mm stopped before starting the command.")
		}
		r.unsaved = !e.saveTeamAct(r)
	case "done", "failed", "unknown":
	default:
		return
	}
	e.removeTeamActFolder(r)
	e.teamActQueue().add(r)
}

func (e *Engine) reportTeamAct(ctx context.Context, r teamActRecord) {
	if !r.unsaved && ctx.Err() == nil {
		err := e.postTeamAct(ctx, r, r.State)
		status := remote.HTTPStatus(err)
		// The server waits for the end of a landing for ever, so only its own answer ends it.
		if err == nil || remote.ActOver(err) || r.Branch == "" && status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout {
			// Once answered, retry only the removal of private output.
			r = teamActRecord{ID: r.ID, State: r.State, unsaved: true}
			if e.saveTeamAct(r) {
				return
			}
		}
	}
	e.teamActQueue().add(r)
}

func (e *Engine) sendTeamActs(ctx context.Context) {
	q := e.teamActQueue()
	q.mu.Lock()
	defer q.mu.Unlock()
	now := e.opt.Now()
	gc := !now.Before(q.gc)
	if ctx.Err() != nil || q.sending || (!gc && len(q.pending) == 0) {
		return
	}
	if gc {
		q.gc = now.Add(24 * time.Hour)
	}
	due := q.pending
	q.pending, q.sending = nil, true
	e.bg.Go(func() {
		if gc {
			e.readTeamActs(false)
		}
		for _, r := range due {
			if r.State == "pushing" {
				if !e.settleLanding(ctx, &r) {
					q.add(r)
					continue
				}
				r.unsaved = true
			}
			if r.unsaved {
				r.unsaved = !e.saveTeamAct(r)
				if !r.unsaved {
					if r.Account == "" {
						continue
					}
					e.removeTeamActFolder(r)
				}
			}
			e.reportTeamAct(ctx, r)
		}
		q.mu.Lock()
		q.sending = false
		q.mu.Unlock()
	})
}
