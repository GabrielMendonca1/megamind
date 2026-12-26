package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// Local start_session: the owner's own sessions open another session in any
// folder of this computer, with no company project and no hub round trip.
// Only a holder of the daemon bearer reaches it (the OS user, §1); hub
// operator commands keep their company-folder rule in OperatorFolder.

var (
	ErrLocalStartFolder   = errors.New("cwd must be an existing absolute folder on this computer")
	ErrLocalStartHarness  = errors.New("only pi sessions start without the desktop app")
	ErrLocalStartLauncher = errors.New("no headless Agent launcher")
)

// LocalStart is the body of POST /v1/local/sessions/start.
type LocalStart struct {
	From     string        `json:"from_session_id"`
	Cwd      string        `json:"cwd"`
	Harness  string        `json:"harness,omitempty"`
	Prompt   string        `json:"prompt,omitempty"`
	Title    string        `json:"title,omitempty"`
	Worktree *WorktreeArgs `json:"worktree,omitempty"`
	WaitS    *int          `json:"wait_s,omitempty"`
	// message: Prompt is a message for an ended session, not a task.
	message bool
}

type LocalStarted struct {
	CommandID string `json:"command_id"`
	// Task is the id of the prompt's task: wait_for takes it, and the result
	// comes back in reply to it (session_results.go).
	Task    string             `json:"task_id,omitempty"`
	State   string             `json:"state"` // started or launched
	Cwd     string             `json:"cwd"`
	Session *LocalStartSession `json:"session,omitempty"`
}

type LocalStartSession struct {
	ID    string `json:"session_id"`
	Label string `json:"label"`
	Cwd   string `json:"cwd"`
}

const localStartDefaultWait = 20

func (e *Engine) StartLocalSession(ctx context.Context, in LocalStart) (LocalStarted, error) {
	in.From = strings.ToLower(in.From)
	if !originSessionID.MatchString(in.From) || utf8.RuneCountInString(in.Prompt) > 64000 || utf8.RuneCountInString(in.Title) > 256 {
		return LocalStarted{}, ErrSessionInput
	}
	if in.Harness == "" {
		in.Harness = "pi"
	}
	if in.Harness != "pi" {
		return LocalStarted{}, ErrLocalStartHarness
	}
	wait := localStartDefaultWait
	if in.WaitS != nil {
		if *in.WaitS < 0 || *in.WaitS > 50 {
			return LocalStarted{}, ErrSessionInput
		}
		wait = *in.WaitS
	}
	// The caller must be a live session of this daemon (and so of this account).
	from, err := e.findSession(ctx, in.From)
	if err != nil {
		return LocalStarted{}, err
	}
	if !filepath.IsAbs(in.Cwd) {
		return LocalStarted{}, ErrLocalStartFolder
	}
	cwd, err := CanonicalFolder(in.Cwd)
	if err != nil {
		return LocalStarted{}, ErrLocalStartFolder
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return LocalStarted{}, ErrLocalStartFolder
	}
	if e.opt.Launcher == nil && e.opt.Desk == nil {
		return LocalStarted{}, ErrLocalStartLauncher
	}
	id := "local-" + randomHex(12)
	if in.Worktree != nil {
		gitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		wt, code := e.localWorktree(gitCtx, cwd, id, *in.Worktree)
		cancel()
		if code != "" {
			return LocalStarted{}, &LocalStartError{Code: code}
		}
		cwd = wt
	}
	account, company, _, _ := e.sessionRouting(cwd)
	config := ""
	if company != "" {
		config = e.files.ConfigPath(account, company)
	}
	task := ""
	if !in.message && strings.TrimSpace(in.Prompt) != "" {
		if task, err = e.trackTask(id, account, from); err != nil {
			return LocalStarted{}, err
		}
	}
	e.rememberHandoff(account, company, id, OpenArgs{Cwd: cwd, Prompt: in.Prompt, Title: in.Title, OriginSession: in.From}, e.opt.Now().Add(10*time.Minute))
	started := e.opt.Now()
	if _, err := e.launchAgent(ctx, Launch{CommandID: id, Cwd: cwd, ConfigPath: config, Company: company, Account: account, Operator: true, OriginSession: in.From, Input: in.Prompt, Title: in.Title, Task: task}); err != nil {
		e.dropTask(task)
		e.logf("mm: local session_start: %v", err)
		return LocalStarted{}, &LocalStartError{Code: "execution_failed"}
	}
	out := LocalStarted{CommandID: id, Task: task, State: "launched", Cwd: cwd}
	if out.Session = e.awaitLaunched(ctx, id, cwd, started, time.Duration(wait)*time.Second); out.Session != nil {
		out.State = "started"
	}
	return out, nil
}

// awaitLaunched waits for the session of a launched Agent.
func (e *Engine) awaitLaunched(ctx context.Context, id, cwd string, since time.Time, wait time.Duration) *LocalStartSession {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if s := e.launchedSession(id, cwd, since); s != nil {
			return s
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// launchedSession finds the session the launched Agent opened: by its open
// command id, or else the newest session opened in that folder since launch.
func (e *Engine) launchedSession(id, cwd string, since time.Time) *LocalStartSession {
	e.sessions.mu.Lock()
	defer e.sessions.mu.Unlock()
	var best *localSessionState
	for _, s := range e.readyLocked() {
		if s.in.Command == id {
			best = s
			break
		}
		if samePath(s.in.Cwd, cwd) && s.in.Harness == "pi" && !s.opening.Before(since) && (best == nil || s.opening.After(best.opening)) {
			best = s
		}
	}
	if best == nil {
		return nil
	}
	return &LocalStartSession{ID: best.in.ID, Label: best.label, Cwd: best.in.Cwd}
}

// LocalStartError carries a stable code for the caller.
type LocalStartError struct{ Code string }

func (e *LocalStartError) Error() string {
	return fmt.Sprintf("local session_start failed: %s", e.Code)
}

// localWorktree creates a fresh worktree of the Git repository that holds
// folder. The child starts in the same subfolder of the new worktree.
func (e *Engine) localWorktree(ctx context.Context, folder, id string, w WorktreeArgs) (string, string) {
	out, err := gitInProject(ctx, folder, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "worktree_not_repo"
	}
	top, err := CanonicalFolder(strings.TrimRight(string(out), "\r\n"))
	if err != nil {
		return "", "worktree_not_repo"
	}
	rel, err := filepath.Rel(top, folder)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = "."
	}
	wt, code := e.createWorktree(ctx, "local", top, id, w, func(path string) bool { return within(path, top) })
	if code != "" {
		return "", code
	}
	if info, err := os.Stat(filepath.Join(wt, rel)); err != nil || !info.IsDir() {
		return wt, "" // an untracked subfolder does not exist in the fresh worktree
	}
	return filepath.Join(wt, rel), ""
}
