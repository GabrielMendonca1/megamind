package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	Command string `json:"command"`
	Digest  string `json:"digest"`
}

func (a TeamAct) valid() bool {
	if !hubItemID.MatchString(a.ID) || !teamNameRule.MatchString(a.Team) || strings.TrimSpace(a.Command) == "" ||
		len(a.Command) > 8192 || strings.ContainsRune(a.Command, 0) || !utf8.ValidString(a.Command) {
		return false
	}
	if a.Project == "" {
		return a.Commit == ""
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
	Folder  string `json:"folder,omitempty"`
	Work    string `json:"work,omitempty"`
	Exit    int    `json:"exit,omitempty"`
	Output  string `json:"output,omitempty"`
	unsaved bool   // retry a failed disk write before contacting the server
}

func (e *Engine) teamActsDir() string {
	return filepath.Join(e.opt.Layout.State, "team-acts")
}

func (e *Engine) startTeamAct(account, slug, device string, a TeamAct) string {
	// Same bytes as approvalDigest on the server, including the exact whitespace.
	raw, _ := json.Marshal([]string{slug, a.Project, device, a.Commit, a.Command})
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
	if a.Project != "" {
		folder, code := e.projectFolder(account, slug, a.Project)
		if code != "" {
			return code
		}
		r.Folder = folder
	}
	e.mu.Lock()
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
	if state == "done" || state == "failed" {
		body["exit"], body["output"] = r.Exit, r.Output
	}
	return e.hub.TeamAct(lease.ctx, lease.Company, lease.bearer, r.ID, body)
}

func (e *Engine) beginTeamAct(ctx context.Context, r teamActRecord) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		err := e.postTeamAct(ctx, r, "started")
		if err == nil {
			return ctx.Err()
		}
		switch remote.HTTPStatus(err) {
		case http.StatusConflict, http.StatusNotFound, http.StatusForbidden:
			return err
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
	if err := e.beginTeamAct(ctx, r); err == nil {
		e.executeTeamAct(ctx, &r, a)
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
	e.removeTeamWorktree(r)
	e.reportTeamAct(ctx, r)
}

func (e *Engine) executeTeamAct(ctx context.Context, r *teamActRecord, a TeamAct) {
	dir, err := os.MkdirTemp(e.teamActsDir(), r.ID+"-")
	if err != nil {
		r.neverRan("mm could not make a temporary folder.")
		return
	}
	r.Work = filepath.Base(dir)
	if !e.saveTeamAct(*r) {
		r.neverRan("mm could not save the temporary folder.")
		return
	}
	if r.Folder != "" && !teamWorktree(ctx, r.Folder, dir, a.Commit) {
		r.neverRan("mm could not check out a clean copy of the approved commit (this needs Git 2.41 or newer).")
		return
	}
	// After this fsync a crash means unknown, even if it preceded exec.
	r.State = "running"
	if ctx.Err() != nil || !e.saveTeamAct(*r) {
		r.neverRan("mm stopped or could not record the start.")
		return
	}
	r.State, r.Exit, r.Output = runTeamShell(ctx, dir, a.Command)
}

func teamWorktree(ctx context.Context, folder, dir, commit string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	top, err := gitInProject(ctx, folder, "rev-parse", "--show-toplevel")
	if err != nil || !samePath(strings.TrimRight(string(top), "\r\n"), folder) {
		return false
	}
	// As in createWorktree, neither checkout nor the clean-tree check may
	// invoke a filter named by the approved revision.
	empty, err := gitInProject(ctx, folder, "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return false
	}
	git := func(cwd string, args ...string) ([]byte, error) {
		config := []string{"--attr-source=" + strings.TrimSpace(string(empty)), "--no-replace-objects",
			"-c", "core.hooksPath=" + os.DevNull, "-c", "core.attributesFile=" + os.DevNull,
			"-c", "core.sparseCheckout=false", "-c", "submodule.recurse=false"}
		return gitInProject(ctx, cwd, append(config, args...)...)
	}
	if _, err := git(folder, "worktree", "add", "--detach", "--", dir, commit); err != nil {
		return false
	}
	head, err := git(dir, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(string(head)) != commit {
		return false
	}
	status, err := git(dir, "status", "--porcelain", "--untracked-files=all")
	return err == nil && len(status) == 0
}

func (e *Engine) removeTeamWorktree(r teamActRecord) {
	if !strings.HasPrefix(r.Work, r.ID+"-") || filepath.Base(r.Work) != r.Work {
		return
	}
	dir := filepath.Join(e.teamActsDir(), r.Work)
	// Git resolves symlinks. Never follow a replacement to another worktree.
	info, err := os.Lstat(dir)
	if r.Folder != "" && err == nil && info.IsDir() {
		if err := removeActTree(r.Folder, dir); err == nil {
			return
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		e.logf("mm: remove temporary folder for %s: %v", r.ID, err)
		return
	}
	// remove also prunes a missing tree's registration. worktree prune has
	// no path argument and could forget somebody else's worktree.
	if r.Folder != "" {
		if err := removeActTree(r.Folder, dir); err != nil && info != nil {
			e.logf("mm: remove worktree for %s: %v", r.ID, err)
		}
	}
}

func removeActTree(folder, dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := gitInProject(ctx, folder, "-c", "core.hooksPath="+os.DevNull, "worktree", "remove", "--force", "--force", "--", dir)
	return err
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
	groupAgent(cmd)
	cmd.Cancel = func() error { return stopAgentTree(ctx, cmd.Process, 0) }
	cmd.WaitDelay = time.Second
	var out teamActOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err == nil {
		return "done", 0, out.String()
	}
	if cmd.ProcessState == nil {
		return "failed", -1, "It never ran: " + err.Error()
	}
	if ctx.Err() != nil {
		return "failed", -1, out.String() + "\nmm stopped the command: " + ctx.Err().Error()
	}
	return "failed", cmd.ProcessState.ExitCode(), out.String()
}

// Keep the beginning and end even when a command writes for half an hour.
type teamActOutput struct {
	head, tail []byte
	cut        bool
}

func (o *teamActOutput) Write(p []byte) (int, error) {
	n := len(p)
	h := min(n, 2048-len(o.head))
	o.head = append(o.head, p[:h]...)
	p = p[h:]
	if len(o.tail)+len(p) > 4096 {
		o.cut = true
	}
	if len(p) >= 4096 {
		o.tail = append(o.tail[:0], p[len(p)-4096:]...)
	} else {
		if drop := len(o.tail) + len(p) - 4096; drop > 0 {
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
	case "running", "accepted":
		if r.State == "running" {
			r.State = "unknown"
		} else {
			r.neverRan("mm stopped before starting the command.")
		}
		r.unsaved = !e.saveTeamAct(r)
	case "done", "failed", "unknown":
	default:
		return
	}
	e.removeTeamWorktree(r)
	e.teamActQueue().add(r)
}

func (e *Engine) reportTeamAct(ctx context.Context, r teamActRecord) {
	if !r.unsaved && ctx.Err() == nil {
		err := e.postTeamAct(ctx, r, r.State)
		if status := remote.HTTPStatus(err); err == nil || (status >= 400 && status < 500) {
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
			if r.unsaved {
				r.unsaved = !e.saveTeamAct(r)
				if !r.unsaved && r.Account == "" {
					continue
				}
			}
			e.reportTeamAct(ctx, r)
		}
		q.mu.Lock()
		q.sending = false
		q.mu.Unlock()
	})
}
