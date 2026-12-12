package megamind

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// Project context: STATUS.md and AGENTS.md read from the first GitHub repo of a
// project. STATUS.md is the single source of truth for the open tasks — the
// Mainframe only mirrors it, read-only, next to the imported projects.
//
// This pass never fails the projects.json import: it writes only the context
// columns of each project and keeps the last valid content whenever a fetch
// fails (recording a short reason in context_error).
const (
	omniContextFileLimit = 256 << 10
	omniContextWorkers   = 4
	// Per request; the whole pass is bounded by omniContextPassTimeout.
	omniContextTimeout     = 8 * time.Second
	omniContextPassTimeout = 25 * time.Second
	omniContextErrorLimit  = 200
	// A pass that changed nothing still refreshes the freshness stamp, but at
	// most once per hour: the web only shows it as a relative time.
	omniContextStampMaxAge = time.Hour
)

// Overridden by tests; production always talks to the public GitHub API.
var omniGitHubAPI = "https://api.github.com"

// Same posture as the projects.json client: no environment proxy and no
// redirect following, so the read-only token is never replayed to another host.
var omniContextHTTP = &http.Client{
	Timeout:       omniContextTimeout,
	Transport:     &http.Transport{Proxy: nil, MaxIdleConns: 4, IdleConnTimeout: 90 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Reasons shown in the web; they never contain a token, a URL or a path.
const (
	omniContextNoToken  = "token de leitura do GitHub não configurado"
	omniContextNoRepo   = "projeto sem repositório do GitHub em projects.json"
	omniContextTimedOut = "tempo esgotado na leitura do contexto"
)

// Only one context pass at a time: the manual sync and the cron share this
// guard, so a slow GitHub can never pile passes on top of each other.
var omniContextPassRunning atomic.Bool

// Tests set this so the pass triggered by an import finishes before the
// assertions; production always answers the request and reads GitHub after.
var omniContextPassSync bool

// omniStartContextPass runs the STATUS.md/AGENTS.md pass detached from the
// request that triggered it: the client never waits for GitHub and a cancelled
// request does not abort a pass already writing to the collection.
func omniStartContextPass(app core.App) {
	if !omniContextPassRunning.CompareAndSwap(false, true) {
		return // a pass is already running; its result is the fresher one
	}
	run := func() {
		defer omniContextPassRunning.Store(false)
		omniSyncProjectsContext(context.Background(), app)
	}
	if omniContextPassSync {
		run()
		return
	}
	go run()
}

// omniContextRepo returns owner/name of the first github.com repo of a project.
func omniContextRepo(repos []string) (owner string, name string, key string, ok bool) {
	for _, repo := range repos {
		parts := strings.Split(strings.TrimSpace(repo), "/")
		if len(parts) != 3 || parts[0] != "github.com" || parts[1] == "" || parts[2] == "" {
			continue
		}
		return parts[1], parts[2], repo, true
	}
	return "", "", "", false
}

// omniFetchContextFile reads one file through the GitHub contents API. A 404 is
// "file not present" (empty content, no error), not a failure.
func omniFetchContextFile(ctx context.Context, owner, name, path, token string) (string, error) {
	url := fmt.Sprintf("%s/repos/%s/%s/contents/%s", strings.TrimSuffix(omniGitHubAPI, "/"), owner, name, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("não foi possível consultar %s", path)
	}
	req.Header.Set("Accept", "application/vnd.github.raw")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := omniContextHTTP.Do(req)
	if err != nil {
		// A deadline or a cancelled pass is not an upstream fault: say so plainly.
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return "", errors.New(omniContextTimedOut)
		}
		// The transport error carries the URL, never the token; even so only a
		// generic sentence reaches the collection.
		return "", fmt.Errorf("falha de rede ao ler %s", path)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fmt.Errorf("GitHub respondeu %d ao ler %s", res.StatusCode, path)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, omniContextFileLimit+1))
	if err != nil {
		if ctx.Err() != nil {
			return "", errors.New(omniContextTimedOut)
		}
		return "", fmt.Errorf("falha ao ler %s", path)
	}
	if len(body) > omniContextFileLimit {
		return "", fmt.Errorf("%s passa de %d KiB", path, omniContextFileLimit>>10)
	}
	return string(body), nil
}

// omniProjectContext is the outcome of one project's fetch; empty Status/Agents
// with a Failure means "keep whatever is stored".
type omniProjectContext struct {
	Repo    string
	Status  string
	Agents  string
	Failure string
}

func omniTrimError(s string) string {
	if len(s) > omniContextErrorLimit {
		return s[:omniContextErrorLimit]
	}
	return s
}

// omniFetchProjectContext reads both files of a single project.
func omniFetchProjectContext(ctx context.Context, repos []string, token string) omniProjectContext {
	owner, name, key, ok := omniContextRepo(repos)
	if !ok {
		return omniProjectContext{Failure: omniContextNoRepo}
	}
	out := omniProjectContext{Repo: key}
	status, err := omniFetchContextFile(ctx, owner, name, "STATUS.md", token)
	if err != nil {
		return omniProjectContext{Repo: key, Failure: omniTrimError(err.Error())}
	}
	agents, err := omniFetchContextFile(ctx, owner, name, "AGENTS.md", token)
	if err != nil {
		return omniProjectContext{Repo: key, Failure: omniTrimError(err.Error())}
	}
	out.Status = status
	out.Agents = agents
	return out
}

// omniSyncProjectsContext refreshes the context columns of every project. It
// returns no error on purpose: a context failure must never undo or fail the
// projects.json import that triggered it.
func omniSyncProjectsContext(ctx context.Context, app core.App) {
	records, err := app.FindAllRecords("mm_projects")
	if err != nil {
		app.Logger().Warn("omni project context: could not list projects", "error", err.Error())
		return
	}
	if len(records) == 0 {
		return
	}
	token := strings.TrimSpace(env("GITHUB_TOKEN"))
	results := make([]omniProjectContext, len(records))

	if token == "" {
		// No token is a deployment gap, not an error: nothing is fetched and the
		// stored content (if any) stays as it is.
		for i, record := range records {
			_, _, key, _ := omniContextRepo(omniRecordRepos(record))
			results[i] = omniProjectContext{Repo: key, Failure: omniContextNoToken}
		}
	} else {
		passCtx, cancel := context.WithTimeout(ctx, omniContextPassTimeout)
		defer cancel()
		var wg sync.WaitGroup
		slots := make(chan struct{}, omniContextWorkers)
		for i, record := range records {
			wg.Add(1)
			go func(i int, repos []string) {
				defer wg.Done()
				slots <- struct{}{}
				defer func() { <-slots }()
				results[i] = omniFetchProjectContext(passCtx, repos, token)
			}(i, omniRecordRepos(record))
		}
		wg.Wait()
	}

	now := time.Now()
	for i, record := range records {
		result := results[i]
		if result.Failure == "" {
			if err := omniSavePriorityContext(app, record.Id, result, now); err != nil {
				app.Logger().Warn("omni priority context: save failed", "project", record.GetString("key"), "error", err.Error())
			}
			continue
		}
		changed := false
		set := func(field string, value any) {
			if fmt.Sprint(record.Get(field)) != fmt.Sprint(value) {
				record.Set(field, value)
				changed = true
			}
		}
		if result.Repo != "" {
			set("context_repo", result.Repo)
		}
		// Failed reads preserve the snapshot and never generate history.
		set("context_error", result.Failure)
		if !changed {
			continue
		}
		if err := app.Save(record); err != nil {
			app.Logger().Warn("omni project context: save failed", "project", record.GetString("key"), "error", err.Error())
		}
	}
}

// omniContextStampStale reports whether context_synced_at is absent or older
// than omniContextStampMaxAge.
func omniContextStampStale(record *core.Record, now time.Time) bool {
	stamp := record.GetDateTime("context_synced_at")
	if stamp.IsZero() {
		return true
	}
	return now.Sub(stamp.Time()) >= omniContextStampMaxAge
}

// omniRecordRepos reads the json `repos` column as a list of repo keys.
func omniRecordRepos(record *core.Record) []string {
	var repos []string
	if err := record.UnmarshalJSONField("repos", &repos); err != nil {
		return nil
	}
	return repos
}
