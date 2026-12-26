package engine

import (
	"context"
	"errors"
	"megamind/node/internal/mcp"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A session of this daemon starts another in an unregistered folder: no
// company, no hub, and the result names the child session that opened.
func TestLocalStartAnyFolder(t *testing.T) {
	site := newSite(t)
	h := newHarness(t, site, accA)
	ctx := context.Background()
	from := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: from, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	child := mcp.NewUUID()
	wait := 5
	done := make(chan LocalStarted, 1)
	go func() {
		out, err := h.e.StartLocalSession(ctx, LocalStart{From: from, Cwd: folder, Prompt: "hi", WaitS: &wait})
		if err != nil {
			t.Error(err)
		}
		done <- out
	}()
	var l Launch
	for {
		h.launch.mu.Lock()
		n := len(h.launch.launches)
		if n > 0 {
			l = h.launch.launches[0]
		}
		h.launch.mu.Unlock()
		if n > 0 {
			break
		}
	}
	if l.Company != "" || !l.Operator || l.OriginSession != from || !strings.HasSuffix(l.Input, "\n\nhi") || !strings.Contains(l.Input, "id "+l.Task) {
		t.Fatalf("launch %+v", l)
	}
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: child, Harness: "pi", Cwd: folder, PID: os.Getpid(), Command: l.CommandID, Origin: from}); err != nil {
		t.Fatal(err)
	}
	out := <-done
	if out.State != "started" || out.Session == nil || out.Session.ID != child {
		t.Fatalf("result %+v", out)
	}
}

func TestLocalStartRefusals(t *testing.T) {
	site := newSite(t)
	h := newHarness(t, site, accA)
	ctx := context.Background()
	from := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: from, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	zero := 0
	if _, err := h.e.StartLocalSession(ctx, LocalStart{From: mcp.NewUUID(), Cwd: t.TempDir(), WaitS: &zero}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("unknown caller: %v", err)
	}
	if _, err := h.e.StartLocalSession(ctx, LocalStart{From: from, Cwd: "relative", WaitS: &zero}); !errors.Is(err, ErrLocalStartFolder) {
		t.Fatalf("relative: %v", err)
	}
	if _, err := h.e.StartLocalSession(ctx, LocalStart{From: from, Cwd: filepath.Join(t.TempDir(), "missing"), WaitS: &zero}); !errors.Is(err, ErrLocalStartFolder) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := h.e.StartLocalSession(ctx, LocalStart{From: from, Cwd: t.TempDir(), Harness: "claude", WaitS: &zero}); !errors.Is(err, ErrLocalStartHarness) {
		t.Fatalf("claude: %v", err)
	}
	var code *LocalStartError
	if _, err := h.e.StartLocalSession(ctx, LocalStart{From: from, Cwd: t.TempDir(), Worktree: &WorktreeArgs{}, WaitS: &zero}); !errors.As(err, &code) || code.Code != "worktree_not_repo" {
		t.Fatalf("worktree outside git: %v", err)
	}
}

func TestLocalStartWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git")
	}
	site := newSite(t)
	h := newHarness(t, site, accA)
	ctx := context.Background()
	from := mcp.NewUUID()
	if _, err := h.e.OpenSession(ctx, SessionOpen{ID: from, Harness: "pi", Cwd: t.TempDir(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "--allow-empty", "-m", "x"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	sub := filepath.Join(repo, "pkg")
	_ = os.Mkdir(sub, 0o755)
	zero := 0
	out, err := h.e.StartLocalSession(ctx, LocalStart{From: from, Cwd: sub, Worktree: &WorktreeArgs{}, WaitS: &zero})
	if err != nil {
		t.Fatal(err)
	}
	real, _ := CanonicalFolder(repo)
	if want := filepath.Join(real, ".megamind-worktrees", out.CommandID); out.Cwd != want {
		t.Fatalf("cwd %s, want %s", out.Cwd, want)
	}
}
