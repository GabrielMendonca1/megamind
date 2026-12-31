package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// mm hive projects: a clone of every project of the company, under one folder.
// New work fetches its project itself (teamStart); the hourly fetch here is for
// what reads a clone between two works.

const (
	hiveFetchEvery = time.Hour // a project that could not be cloned is tried again as often
	hiveCloneLimit = 20 * time.Minute
	hiveCloneTemp  = ".mm-clone-"
)

type HiveProjects struct {
	On       bool          `json:"on"`
	Folder   string        `json:"folder"`
	Projects []HiveProject `json:"projects"`
}

// HiveProject without a folder and an error is not here yet.
type HiveProject struct {
	ID     string `json:"id"`
	Folder string `json:"folder,omitempty"`
	Error  string `json:"error,omitempty"`
}

// hiveProjects says if the clones are kept, and under which folder.
func (e *Engine) hiveProjects(slug string) (on bool, base string, err error) {
	home := e.opt.OnboardHome
	if home == "" {
		if home, err = os.UserHomeDir(); err != nil {
			return false, "", err
		}
	}
	companies := e.Companies()
	i := slices.IndexFunc(companies, func(c CompanyView) bool { return c.Slug == slug })
	if i < 0 {
		return false, "", errors.New("unknown company")
	}
	e.mu.Lock()
	_, a := e.st.active()
	on = a != nil && a.Prefs[slug] != nil && a.Prefs[slug].KeepAll
	e.mu.Unlock()
	return on, onboardBase(e.onboardFS(), home, companies[i]), nil
}

func (e *Engine) HiveProjects(ctx context.Context, slug string) (HiveProjects, error) {
	on, base, err := e.hiveProjects(slug)
	if err != nil {
		return HiveProjects{}, err
	}
	projects, err := e.projects(ctx, slug, true)
	if err != nil {
		return HiveProjects{}, err
	}
	out := HiveProjects{On: on, Folder: base, Projects: make([]HiveProject, len(projects))}
	e.hive.mu.Lock()
	defer e.hive.mu.Unlock()
	for i, p := range projects {
		out.Projects[i] = HiveProject{p.ID, p.Folder, e.hive.trouble[[2]string{slug, p.ID}]}
	}
	return out, nil
}

// KeepHiveProjects turns it on or off. The folders stay as they are.
func (e *Engine) KeepHiveProjects(ctx context.Context, expected, slug string, on bool) (HiveProjects, error) {
	e.op.Lock()
	err := e.checkWriteAccountLocked(expected)
	if err == nil {
		_, err = e.updatePrefs(slug, "", func(p *Prefs) { p.KeepAll = on })
	}
	e.op.Unlock()
	if err != nil {
		return HiveProjects{}, err
	}
	e.hive.mu.Lock()
	clear(e.hive.next) // what failed is tried again now
	clear(e.hive.trouble)
	e.hive.mu.Unlock()
	wake(e.hive.clone)
	wake(e.hive.tell)
	return e.HiveProjects(ctx, slug)
}

// keepProjects clones what is missing and fetches the rest. The server lists
// nobody else's private project, so none is ever cloned.
func (e *Engine) keepProjects(ctx context.Context, account, slug string) {
	on, base, err := e.hiveProjects(slug)
	if err != nil || !on {
		return
	}
	projects, err := e.projects(ctx, slug, true)
	e.hiveTrouble("projects", err)
	left, _ := filepath.Glob(filepath.Join(base, hiveCloneTemp+"*"))
	for _, dir := range left { // of an mm that stopped in the middle
		_ = os.RemoveAll(dir)
	}
	for _, p := range projects {
		key := [2]string{slug, p.ID}
		e.hive.mu.Lock()
		due := !e.opt.Now().Before(e.hive.next[key])
		e.hive.mu.Unlock()
		if on, _, err := e.hiveProjects(slug); ctx.Err() != nil || err != nil || !on {
			return
		}
		if !due {
			continue
		}
		said := ""
		if _, err := os.Lstat(p.Folder); err == nil {
			e.fetchProject(ctx, p.Folder)
		} else if err := e.cloneProject(ctx, account, slug, base, p); err != nil {
			said = err.Error()
			e.hiveTrouble("clone of "+p.ID, err)
		}
		e.hive.mu.Lock()
		e.hive.trouble[key], e.hive.next[key] = said, e.opt.Now().Add(hiveFetchEvery)
		e.hive.mu.Unlock()
	}
}

// cloneProject clones beside the folders and renames, so a folder with the name
// of a project is always a whole clone. It holds no lock while it waits.
func (e *Engine) cloneProject(ctx context.Context, account, slug, base string, p ProjectView) error {
	m := onboardMissing(&onboardProject{view: p, keys: p.RepoKeys}, base)
	if m.CloneURL == "" {
		return errors.New("it has no repository at GitHub")
	}
	target := ""
	owner := filepath.Base(filepath.Dir(m.CloneURL))
	for _, name := range []string{filepath.Base(m.Target), owner + "-" + filepath.Base(m.Target)} { // two owners can have one name
		folder := filepath.Join(base, name)
		if _, err := os.Lstat(folder); errors.Is(err, os.ErrNotExist) {
			target = folder
			break
		}
		if url, err := gitInProject(ctx, folder, "config", "--get", "remote.origin.url"); err == nil && isGitRoot(ctx, folder) && sameClone(string(url), m.CloneURL) {
			_, err := e.MapProject(account, slug, p.ID, folder) // mm stopped before it did, or it was here
			return err
		}
	}
	if target == "" {
		return errors.New("something else has its folder " + m.Target)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(base, hiveCloneTemp)
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	m.Target = filepath.Join(tmp, "clone")
	e.mu.Lock()
	owned := e.onboardOwnershipLocked()
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, hiveCloneLimit)
	defer cancel()
	if err := e.cloneOnboard(ctx, slug, m, owned); err != nil {
		return err
	}
	if err := os.Rename(m.Target, target); err != nil {
		return err
	}
	_, err = e.MapProject(account, slug, p.ID, target)
	return err
}

func sameClone(a, b string) bool {
	plain := func(url string) string { return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(url), ".git")) }
	return plain(a) == plain(b)
}
