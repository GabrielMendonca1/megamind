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
var GitHubAPI = "https://api.github.com"

// Same posture as the projects.json client: no environment proxy and no
// redirect following, so the read-only token is never replayed to another host.
var omniContextHTTP = projectsHTTPClient(omniContextTimeout)

// Reasons shown in the web; they never contain a token, a URL or a path.
const (
	omniContextNoToken  = "token de leitura do GitHub não configurado"
	omniContextNoRepo   = "projeto sem repositório do GitHub em projects.json"
	omniContextTimedOut = "tempo esgotado na leitura do contexto"
)

// Tests set this so the pass triggered by an import finishes before the
// assertions; production always answers the request and reads GitHub after.
var omniContextPassSync bool

// omniStartContextPass runs the STATUS.md/AGENTS.md pass detached from the
// request that triggered it: the client never waits for GitHub and a cancelled
// request does not abort a pass already writing to the collection.
func omniStartContextPass(app core.App) {
	startGitHubPass(app, &stateOf(app).contextPass, omniContextPassSync, omniSyncProjectsContext)
}

// Context and organization sync each have a per-company single-flight flag.
func startGitHubPass(app core.App, running *atomic.Bool, synchronous bool, syncPass func(context.Context, core.App)) {
	if !running.CompareAndSwap(false, true) {
		return
	}
	run := func(ctx context.Context) {
		defer running.Store(false)
		syncPass(ctx, app)
	}
	if synchronous {
		run(context.Background())
	} else {
		background(app, run)
	}
}

// omniContextRepo returns the first github.com repo of a project.
func omniContextRepo(repos []string) string {
	for _, repo := range repos {
		parts := strings.Split(strings.TrimSpace(repo), "/")
		if len(parts) == 3 && parts[0] == "github.com" && parts[1] != "" && parts[2] != "" {
			return repo
		}
	}
	return ""
}

// omniFetchContextFile reads one file through the GitHub contents API. A 404 is
// "file not present" (empty content, no error), not a failure.
func omniFetchContextFile(ctx context.Context, repo, path, token string) (string, error) {
	url := fmt.Sprintf("%s/repos/%s/contents/%s", strings.TrimSuffix(GitHubAPI, "/"), repo, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("não foi possível consultar %s", path)
	}
	githubHeaders(req, token, "application/vnd.github.raw")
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

// omniFetchProjectContext reads both files of a single project.
func omniFetchProjectContext(ctx context.Context, repos []string, token string) omniProjectContext {
	key := omniContextRepo(repos)
	if key == "" {
		return omniProjectContext{Failure: omniContextNoRepo}
	}
	repo := strings.TrimPrefix(strings.TrimSpace(key), "github.com/")
	status, err := omniFetchContextFile(ctx, repo, "STATUS.md", token)
	var agents string
	if err == nil {
		agents, err = omniFetchContextFile(ctx, repo, "AGENTS.md", token)
	}
	if err != nil {
		reason := err.Error()
		return omniProjectContext{Repo: key, Failure: reason[:min(len(reason), omniContextErrorLimit)]}
	}
	return omniProjectContext{Repo: key, Status: status, Agents: agents}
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
	token := strings.TrimSpace(env(app, "GITHUB_TOKEN"))
	results := make([]omniProjectContext, len(records))

	passCtx, cancel := context.WithTimeout(ctx, omniContextPassTimeout)
	defer cancel()
	var wg sync.WaitGroup
	slots := make(chan struct{}, omniContextWorkers)
	for i, record := range records {
		repos := omniStringList(record, "repos")
		if token == "" {
			// Keep the last snapshot even when GitHub is disabled.
			results[i] = omniProjectContext{Repo: omniContextRepo(repos), Failure: omniContextNoToken}
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			results[i] = omniFetchProjectContext(passCtx, repos, token)
		})
	}
	wg.Wait()

	now := time.Now()
	for i, record := range records {
		result := results[i]
		if result.Failure == "" {
			if err := omniSavePriorityContext(app, record.Id, result, now); err != nil {
				app.Logger().Warn("omni priority context: save failed", "project", record.GetString("key"), "error", err.Error())
			}
			continue
		}
		// Failed reads preserve the snapshot and never generate history.
		newRepo := result.Repo != "" && record.GetString("context_repo") != result.Repo
		if !newRepo && record.GetString("context_error") == result.Failure {
			continue
		}
		if newRepo {
			record.Set("context_repo", result.Repo)
		}
		record.Set("context_error", result.Failure)
		if err := app.Save(record); err != nil {
			app.Logger().Warn("omni project context: save failed", "project", record.GetString("key"), "error", err.Error())
		}
	}
}

// omniContextStampStale reports whether context_synced_at is absent or older
// than omniContextStampMaxAge.
func omniContextStampStale(record *core.Record, now time.Time) bool {
	stamp := record.GetDateTime("context_synced_at")
	return stamp.IsZero() || now.Sub(stamp.Time()) >= omniContextStampMaxAge
}
