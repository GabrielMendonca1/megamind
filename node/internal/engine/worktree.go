package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// WorktreeArgs names a fresh branch and its starting ref or commit.
type WorktreeArgs struct {
	Branch string
	Base   string
}

// Keep the ref subset in sync with the hub's start_session validator.
var worktreeRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)

func (w *WorktreeArgs) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("true")) {
		return nil
	}
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return errors.New("expected true or a worktree object")
	}
	for key, value := range fields {
		ref, ok := value.(string)
		if !ok || !worktreeRef.MatchString(ref) || strings.Contains(ref, "..") {
			return errors.New("invalid worktree ref")
		}
		for _, part := range strings.Split(ref, "/") {
			if part == "" || part[0] == '.' || strings.HasSuffix(part, ".lock") || strings.HasSuffix(part, ".") {
				return errors.New("invalid worktree ref")
			}
		}
		switch key {
		case "branch":
			if ref == "HEAD" {
				return errors.New("invalid branch name")
			}
			w.Branch = ref
		case "base":
			w.Base = ref
		default:
			return errors.New("unknown worktree field")
		}
	}
	return nil
}

func gitInProject(ctx context.Context, folder string, args ...string) ([]byte, error) {
	global := []string{"-c", "core.fsmonitor=false"}
	if len(args) > 0 && strings.HasPrefix(args[0], "--attr-source=") {
		// --attr-source is a global option and must precede -c and the command.
		global, args = append([]string{args[0]}, global...), args[1:]
	}
	cmd := exec.CommandContext(ctx, "git", append(global, args...)...)
	cmd.Stdin = strings.NewReader("")
	// Skip the system-wide attributes file as well.
	cmd.Env = append(cmd.Env, "GIT_ATTR_NOSYSTEM=1")
	cmd.Dir = folder
	// Do not inherit Git overrides that can redirect operations outside this repo.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd.Output()
}

// openWorktree only creates a fresh branch. On replay it can reuse the exact
// path and branch registered by Git, but it never clobbers an existing folder.
func (e *Engine) openWorktree(ctx context.Context, account, slug, folder, id string, w WorktreeArgs) (string, string) {
	return e.createWorktree(ctx, slug, folder, id, w, func(path string) bool {
		real, ok := e.OperatorFolder(account, slug, path)
		return ok && samePath(real, path)
	})
}

// createWorktree makes the worktree; allowed must accept every path it uses.
func (e *Engine) createWorktree(ctx context.Context, slug, folder, id string, w WorktreeArgs, allowed func(string) bool) (string, string) {
	if !validCommandID(id) {
		return "", "invalid_request"
	}
	branch, base := w.Branch, w.Base
	if branch == "" {
		branch = "megamind/" + id
	}
	if base == "" {
		base = "HEAD"
	}
	if top, err := gitInProject(ctx, folder, "rev-parse", "--show-toplevel"); err != nil || !samePath(strings.TrimRight(string(top), "\r\n"), folder) {
		return "", "worktree_not_repo"
	}
	if _, err := gitInProject(ctx, folder, "check-ref-format", "--branch", branch); err != nil {
		return "", "invalid_request"
	}
	parent := filepath.Join(folder, ".megamind-worktrees")
	if err := os.Mkdir(parent, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", "worktree_failed"
	}
	if !allowed(parent) {
		return "", "path_rejected"
	}
	excludeWorktrees(ctx, folder)
	cwd := filepath.Join(parent, id)
	if _, err := os.Lstat(cwd); errors.Is(err, os.ErrNotExist) {
		commit, err := gitInProject(ctx, folder, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
		if err != nil {
			return "", "worktree_bad_base"
		}
		// Use a private, empty absolute directory rather than a platform-specific
		// null device. worktree add checks out files and would run post-checkout.
		hooks, err := os.MkdirTemp("", "mm-no-hooks-")
		if err != nil {
			return "", "worktree_failed"
		}
		defer os.Remove(hooks)
		// Read attributes from the empty tree: the checkout then cannot invoke a
		// smudge/process filter named by the selected revision (Git >= 2.40).
		empty, err := gitInProject(ctx, folder, "hash-object", "-t", "tree", "--stdin")
		if err != nil {
			return "", "worktree_failed"
		}
		// User attribute files are ignored too; .git/info/attributes is the
		// repo owner's own local setup, like the filter definitions themselves.
		if _, err := gitInProject(ctx, folder, "--attr-source="+strings.TrimSpace(string(empty)), "-c", "core.hooksPath="+hooks, "-c", "core.attributesFile="+os.DevNull, "worktree", "add", "-b", branch, "--", cwd, strings.TrimSpace(string(commit))); err != nil {
			e.logf("mm: %s git worktree add: %v", slug, err)
			return "", "worktree_failed"
		}
	} else if err != nil {
		return "", "path_rejected"
	} else {
		if !allowed(cwd) {
			return "", "path_rejected"
		}
		listed, err := gitInProject(ctx, folder, "worktree", "list", "--porcelain", "-z")
		if err != nil || !listedWorktree(listed, cwd, branch) {
			return "", "worktree_failed"
		}
		if top, err := gitInProject(ctx, cwd, "rev-parse", "--show-toplevel"); err != nil || !samePath(strings.TrimRight(string(top), "\r\n"), cwd) {
			return "", "worktree_failed"
		}
	}
	if !allowed(cwd) {
		return "", "path_rejected"
	}
	return cwd, ""
}

func listedWorktree(listed []byte, cwd, branch string) bool {
	for record := range strings.SplitSeq(string(listed), "\x00\x00") {
		path, fields, _ := strings.Cut(record, "\x00")
		path, ok := strings.CutPrefix(path, "worktree ")
		if !ok || !samePath(path, cwd) {
			continue
		}
		for field := range strings.SplitSeq(fields, "\x00") {
			if field == "branch refs/heads/"+branch {
				return true
			}
		}
	}
	return false
}

// excludeWorktrees keeps the worktree folder out of the main checkout's
// status through the repository-local exclude file (never .gitignore).
func excludeWorktrees(ctx context.Context, folder string) {
	out, err := gitInProject(ctx, folder, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return
	}
	// Resolve the common Git directory only. Asking Git to resolve info/exclude
	// itself can hide either symlink from the checks below.
	common := strings.TrimRight(string(out), "\r\n")
	if !filepath.IsAbs(common) {
		return
	}
	info := filepath.Join(common, "info")
	parent, err := os.Lstat(info)
	if errors.Is(err, os.ErrNotExist) {
		_ = os.Mkdir(info, 0o755)
		parent, err = os.Lstat(info)
	}
	if err != nil || !parent.IsDir() { // Lstat rejects an info symlink.
		return
	}
	dir, err := os.OpenRoot(info)
	if err != nil {
		return
	}
	defer dir.Close()
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(parent, opened) {
		return
	}

	const name = "exclude"
	entry, err := dir.Lstat(name)
	flags := os.O_RDWR | os.O_APPEND
	if errors.Is(err, os.ErrNotExist) {
		flags |= os.O_CREATE | os.O_EXCL
	} else if err != nil || !entry.Mode().IsRegular() {
		return
	}
	f, err := dir.OpenFile(name, flags, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	if entry != nil {
		if opened, err := f.Stat(); err != nil || !os.SameFile(entry, opened) {
			return
		}
	}
	const line = "/.megamind-worktrees/"
	data, err := io.ReadAll(f)
	if err != nil || strings.Contains("\n"+string(data)+"\n", "\n"+line+"\n") {
		return
	}
	text := line + "\n"
	if len(data) > 0 && data[len(data)-1] != '\n' {
		text = "\n" + text
	}
	_, _ = f.WriteString(text)
}
