package megamind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// projects.json supplies the legacy catalog before projects_v1.
const omniProjectsLimit = 200
const omniProjectsFileLimit = 2 << 20

// A dedicated transport: no environment proxies and no redirect following, so
// a raw GitHub token can never be replayed to another host.
var omniProjectsHTTP = &http.Client{
	Timeout:       20 * time.Second,
	Transport:     &http.Transport{Proxy: nil, MaxIdleConns: 4, IdleConnTimeout: 90 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Only the fields the server stores are decoded; the rest of projects.json
// (root_default, pending_transfer, repos[].path) is partner-local data.
type omniProjectsFile struct {
	Version  int                `json:"version"`
	Projects []omniProjectEntry `json:"projects"`
}
type omniProjectEntry struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Repos  []struct {
		URL string `json:"url"`
	} `json:"repos"`
}

// repo_key: host/owner/name, lowercase, without scheme, credentials or .git.
func omniNormalizeRepoKey(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if at := strings.LastIndex(s, "@"); at >= 0 && !strings.Contains(s[:at], "/") {
		s = s[at+1:] // git@github.com:owner/name or https://user@host/...
	}
	s = strings.Replace(s, ":", "/", 1)
	s = strings.TrimSuffix(strings.Trim(s, "/"), ".git")
	s = strings.ToLower(s)
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	if !omniRepoKey.MatchString(s) || len(s) > 200 {
		return "", false
	}
	return s, true
}

func omniProjectStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "paused", "on_hold", "blocked":
		return "paused"
	case "archived", "done", "cancelled":
		return "archived"
	default:
		return "active"
	}
}

// omniProjectsSource returns the configured origin, or ("", "") when the
// import is disabled (no cron, manual sync answers upstream_unavailable).
func omniProjectsSource(app core.App) (kind string, value string) {
	if file := strings.TrimSpace(env(app, "PROJECTS_FILE")); file != "" {
		return "file", file
	}
	if u := strings.TrimSpace(env(app, "PROJECTS_URL")); u != "" {
		return "url", u
	}
	return "", ""
}

// omniFetchFailure marks a transport/filesystem failure of the import. It is
// answered with upstream_unavailable (503), while upstream_failure (502) is
// reserved for a projects.json this server read and rejected. Its detail never
// reaches the client: the wrapped error carries the configured path or URL.
type omniFetchFailure struct{ err error }

func (e *omniFetchFailure) Error() string {
	return "projects.json source unavailable: " + e.err.Error()
}
func (e *omniFetchFailure) Unwrap() error { return e.err }

func omniFetchProjects(app core.App, ctx context.Context) ([]byte, error) {
	kind, value := omniProjectsSource(app)
	switch kind {
	case "file":
		f, err := os.Open(value)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, omniProjectsFileLimit+1))
	case "url":
		u, err := url.Parse(value)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
			return nil, errors.New("invalid OMNI_PROJECTS_URL")
		}
		if u.Scheme == "http" && env(app, "ALLOW_LOCAL_HTTP") != "true" {
			return nil, errors.New("OMNI_PROJECTS_URL must use https")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, value, nil)
		if err != nil {
			return nil, err
		}
		if token := strings.TrimSpace(env(app, "PROJECTS_TOKEN")); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Accept", "application/vnd.github.raw, application/json")
		res, err := omniProjectsHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return nil, fmt.Errorf("projects.json fetch returned %d", res.StatusCode)
		}
		return io.ReadAll(io.LimitReader(res.Body, omniProjectsFileLimit+1))
	}
	return nil, errors.New("no projects source configured")
}

// omniParseProjects validates the whole file: a single bad entry or a repo
// claimed by two projects rejects the import, keeping the last valid import.
func omniParseProjects(raw []byte) ([]omniProjectEntry, map[string][]string, error) {
	if len(raw) > omniProjectsFileLimit {
		return nil, nil, errors.New("projects.json is too large")
	}
	var file omniProjectsFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, nil, fmt.Errorf("projects.json is not valid JSON: %w", err)
	}
	if file.Version != 1 {
		return nil, nil, fmt.Errorf("unsupported projects.json version %d", file.Version)
	}
	// A truncated but still valid file would otherwise empty the collection.
	if len(file.Projects) == 0 {
		return nil, nil, errors.New("projects.json has no projects")
	}
	if len(file.Projects) > omniProjectsLimit {
		return nil, nil, fmt.Errorf("projects.json has more than %d projects", omniProjectsLimit)
	}
	repos := map[string][]string{}
	owner := map[string]string{}
	seen := map[string]struct{}{}
	for _, p := range file.Projects {
		if !omniID.MatchString(p.ID) {
			return nil, nil, fmt.Errorf("invalid project id %q", p.ID)
		}
		if _, duplicated := seen[p.ID]; duplicated {
			return nil, nil, fmt.Errorf("duplicated project id %q", p.ID)
		}
		seen[p.ID] = struct{}{}
		if !omniTitle(p.Title) {
			return nil, nil, fmt.Errorf("invalid title for project %q", p.ID)
		}
		if len(p.Repos) > 20 {
			return nil, nil, fmt.Errorf("project %q has more than 20 repos", p.ID)
		}
		keys := make([]string, 0, len(p.Repos))
		for _, r := range p.Repos {
			key, ok := omniNormalizeRepoKey(r.URL)
			if !ok {
				return nil, nil, fmt.Errorf("invalid repo url %q in project %q", r.URL, p.ID)
			}
			if other, taken := owner[key]; taken && other != p.ID {
				return nil, nil, fmt.Errorf("repo %s belongs to projects %s and %s", key, other, p.ID)
			}
			owner[key] = p.ID
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
		repos[p.ID] = keys
	}
	return file.Projects, repos, nil
}

// omniSyncProjects makes mm_projects equal to the catalog file in a single
// transaction, if allowed agrees. It fills an empty company by itself
// (projectColdSeed); after that only an owner asks for it, below.
func omniSyncProjects(ctx context.Context, app core.App, allowed func(tx core.App) error) (int, error) {
	raw, err := omniFetchProjects(app, ctx)
	if err != nil {
		return 0, &omniFetchFailure{err}
	}
	entries, repos, err := omniParseProjects(raw)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	err = app.RunInTransaction(func(tx core.App) error {
		if err := allowed(tx); err != nil {
			return err
		}
		col, err := tx.FindCollectionByNameOrId("mm_projects")
		if err != nil {
			return err
		}
		existing, err := tx.FindAllRecords("mm_projects")
		if err != nil {
			return err
		}
		byKey := map[string]*core.Record{}
		for _, r := range existing {
			byKey[r.GetString("key")] = r
		}
		for _, entry := range entries {
			record := byKey[entry.ID]
			if record == nil {
				record = core.NewRecord(col)
				record.Set("key", entry.ID)
			}
			delete(byKey, entry.ID)
			record.Set("title", strings.TrimSpace(entry.Title))
			record.Set("status", omniProjectStatus(entry.Status))
			record.Set("legacy_meta", map[string]string{"status": omniProjectStatus(entry.Status)})
			record.Set("repos", repos[entry.ID])
			record.Set("synced_at", now)
			if err := tx.Save(record); err != nil {
				return err
			}
		}
		for _, stale := range byKey {
			if stale.GetString("private_owner") != "" {
				continue // a private room is not part of the catalog
			}
			if err := tx.Delete(stale); err != nil {
				return err
			}
		}
		_, err = tx.DB().NewQuery(`DELETE FROM mm_project_repos;
		 INSERT INTO mm_project_repos(project,repo_url) SELECT p.key,'https://' || j.value FROM mm_projects p,json_each(p.repos) j;`).Execute()
		return err
	})
	if err != nil {
		return 0, err
	}
	// Best effort and detached: reading STATUS.md/AGENTS.md never fails the
	// import and nobody waits for GitHub (single pass at a time).
	omniStartContextPass(app)
	return len(entries), nil
}

// projectsFollowCatalog: every project came from the file. Once the company
// connected GitHub or somebody added a project, importing again would delete
// what is only theirs.
func projectsFollowCatalog(tx core.App) error {
	var own int
	if err := tx.DB().NewQuery(`SELECT count(*) FROM mm_projects WHERE source IN ('github','manual')`).Row(&own); err != nil {
		return err
	}
	if _, err := activeProjectsApp(tx); own > 0 || err == nil {
		return omniFailHint("conflict", "This company has projects of its own; importing the catalog would delete them.")
	}
	return nil
}

// POST /projects/sync: an owner reads the catalog file again.
func omniProjectsSyncRoute(e *core.RequestEvent) error {
	user, f := omniBrowserUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	if !memberIsOwner(e.App, user) {
		return omniError(e, "forbidden")
	}
	if kind, _ := omniProjectsSource(e.App); kind == "" {
		return omniError(e, "not_found")
	}
	count, err := omniSyncProjects(e.Request.Context(), e.App, func(tx core.App) error {
		if f := checkBrowserWrite(e, tx, user); f != nil {
			return f
		}
		if !memberIsOwner(tx, user) {
			return omniFail("forbidden")
		}
		return projectsFollowCatalog(tx)
	})
	var unreachable *omniFetchFailure
	var failure *omniFailure
	switch {
	case errors.As(err, &failure):
	case errors.As(err, &unreachable):
		failure = omniFail("upstream_unavailable")
		failure.Detail = "projects.json source unavailable" // never its address
	case err != nil:
		failure = omniFail("upstream_failure")
		failure.Detail = string([]rune(err.Error())[:min(300, len([]rune(err.Error())))])
	default:
		return e.JSON(http.StatusOK, map[string]any{"status": "ok", "projects": count, "synced_at": omniStamp(time.Now())})
	}
	return omniWriteError(e, failure)
}
