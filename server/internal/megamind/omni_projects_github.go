package megamind

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"

	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

func projectsV1() bool { return os.Getenv("MEGAMIND_PROJECTS_V1") == "1" }

func projectsLegacyFrozen(app core.App) bool { return projectsV1() || directoryEnforced(app) }

// Fetch and apply under one slot: an older inventory must never overwrite a
// newer snapshot. The lock is per hub and waiting honors request cancellation.
type companyProjects struct {
	slot                               chan struct{}
	webhookMu                          sync.Mutex
	webhookBusy                        bool
	webhookSeen                        map[[sha256.Size]byte]time.Time
	directoryMu                        sync.Mutex
	directoryRunning, directoryPending bool
}

func registerCompanyProjects(app core.App, g *router.RouterGroup[*core.RequestEvent]) {
	p := &companyProjects{slot: make(chan struct{}, 1)}
	p.registerDirectoryGitHub(g)
	g.POST("/github/webhook", p.webhook)
	g.GET("/projects", projectList)
	g.GET("/projects/status", projectStatus)
	g.POST("/projects", p.add)
	g.PUT("/projects/{id}/hidden", projectHide)
	g.DELETE("/projects/{id}", projectDelete)
	app.Cron().MustAdd("megamind-github-projects", "* * * * *", func() { p.refresh(app) })
	if projectsLegacyFrozen(app) {
		// Cold installs have no previously imported projection. Seed before any
		// GitHub inventory from the same catalog configured for the legacy importer.
		if kind, _ := omniProjectsSource(); kind != "" && projectColdSeed(app) == nil && directoryGitHubUnconfigured(app) {
			if _, err := omniSyncProjects(context.Background(), app, projectColdSeed); err != nil && !errors.Is(err, errProjectSeeded) {
				app.Logger().Warn("could not seed company projects", "error", err)
			}
		}
		if projectsV1() && os.Getenv("MEGAMIND_GITHUB_APP_ID") != "" {
			go p.refresh(app)
		}
	}
	// Keep the inbox workers' routing logic independent of project storage.
	app.OnRecordCreate("mm_device_commands").BindFunc(func(e *core.RecordEvent) error {
		if kind := e.Record.GetString("kind"); kind == "open" || kind == directoryInboxOpen {
			var args struct {
				Item string `json:"inbox_item"`
			}
			if err := e.Record.UnmarshalJSONField("args", &args); err == nil && args.Item != "" {
				if err := projectCancelAutoOpen(e.App, e.Record, args.Item); err != nil {
					return err
				}
			}
		}
		return e.Next()
	})
}

var errProjectSeeded = errors.New("company project catalog already seeded")

func projectColdSeed(app core.App) error {
	var n int
	if err := app.DB().NewQuery(`SELECT count(*) FROM mm_projects`).Row(&n); err != nil {
		return err
	}
	if n != 0 {
		return errProjectSeeded
	}
	return nil
}

func projectCancelAutoOpen(app core.App, cmd *core.Record, item string) error {
	var hidden int
	// Use the original project, even when the command's routing key is home.
	err := app.DB().NewQuery(`SELECT p.hidden FROM mm_requests r JOIN mm_projects p ON p.key=r.project WHERE r.id={:item}`).Bind(dbx.Params{"item": item}).Row(&hidden)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil && hidden != 0 {
		cmd.Set("status", "cancelled")
		cmd.Set("acked_at", time.Now())
	}
	return err
}

func (p *companyProjects) lock(ctx context.Context) (func(), error) {
	select {
	case p.slot <- struct{}{}:
		return func() { <-p.slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var githubPart = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)
var projectSep = regexp.MustCompile(`[^a-z0-9]+`)

func projectSlug(name string) string {
	name = strings.Trim(projectSep.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if name == "" {
		return "repo"
	}
	return name
}

func githubProjectURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || strings.Contains(raw, "#") {
		return "", false
	}
	owner, name, ok := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if !ok || !githubPart.MatchString(owner) || !githubPart.MatchString(name) || owner == "." || owner == ".." || name == "." || name == ".." {
		return "", false
	}
	return "https://github.com/" + strings.ToLower(owner+"/"+name), true
}

type githubRepo struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Owner struct {
		Login string `json:"login"`
	} `json:"owner"`
}

func (r githubRepo) url() string {
	return "https://github.com/" + strings.ToLower(r.Owner.Login+"/"+r.Name)
}

type projectsApp struct {
	id, installation     int64
	org, secret, keyFile string
	directoryRev         int64
	pushedToken          string
	expires              time.Time
}

func readProjectsApp() (projectsApp, bool) {
	id, _ := strconv.ParseInt(os.Getenv("MEGAMIND_GITHUB_APP_ID"), 10, 64)
	inst, _ := strconv.ParseInt(os.Getenv("MEGAMIND_GITHUB_INSTALLATION_ID"), 10, 64)
	c := projectsApp{id: id, installation: inst, org: os.Getenv("MEGAMIND_GITHUB_ORG"), secret: os.Getenv("MEGAMIND_GITHUB_WEBHOOK_SECRET"), keyFile: os.Getenv("MEGAMIND_GITHUB_PRIVATE_KEY_FILE")}
	return c, id > 0 && inst > 0 && githubPart.MatchString(c.org) && c.keyFile != ""
}

func githubProjectsJSON(ctx context.Context, method, path, token string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, omniGitHubAPI+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := omniProjectsHTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("github API status %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		return errors.New("GitHub API response too large")
	}
	return json.Unmarshal(data, out)
}

func (c projectsApp) token(ctx context.Context) (string, error) {
	if c.directoryRev != 0 {
		if c.pushedToken == "" || !c.expires.After(time.Now()) {
			return "", omniFail(githubTokenExpired)
		}
		return c.pushedToken, nil
	}
	pem, err := os.ReadFile(c.keyFile)
	if err != nil {
		return "", err
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(pem)
	if err != nil {
		return "", err
	}
	now := time.Now()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{Issuer: strconv.FormatInt(c.id, 10), IssuedAt: jwt.NewNumericDate(now.Add(-time.Minute)), ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute))}).SignedString(key)
	if err != nil {
		return "", err
	}
	var result struct {
		Token string `json:"token"`
	}
	if err := githubProjectsJSON(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", c.installation), signed, bytes.NewBufferString(`{"permissions":{"metadata":"read"}}`), &result); err != nil {
		return "", err
	}
	if result.Token == "" {
		return "", errors.New("empty GitHub installation token")
	}
	return result.Token, nil
}

func (c projectsApp) inventory(ctx context.Context) ([]githubRepo, error) {
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}

	var repos []githubRepo
	seen := map[int64]bool{}
	urls := map[string]bool{}
	var total int
	for page := 1; ; page++ {
		var inventory struct {
			Total *int         `json:"total_count"`
			Repos []githubRepo `json:"repositories"`
		}
		if err := githubProjectsJSON(ctx, "GET", fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), token, nil, &inventory); err != nil {
			return nil, err
		}
		if inventory.Total == nil || *inventory.Total < 0 || inventory.Repos == nil {
			return nil, errors.New("invalid GitHub inventory")
		}
		if page == 1 {
			total = *inventory.Total
		}
		for _, r := range inventory.Repos {
			if !strings.EqualFold(r.Owner.Login, c.org) {
				return nil, omniFail(githubOrgMismatch)
			}
			if _, ok := githubProjectURL(r.url()); !ok || r.ID <= 0 || seen[r.ID] || urls[r.url()] {
				return nil, errors.New("unexpected repository in GitHub inventory")
			}
			seen[r.ID] = true
			urls[r.url()] = true
			repos = append(repos, r)
		}
		if total != *inventory.Total || len(repos) > total || (len(repos) < total && len(inventory.Repos) == 0) {
			return nil, errors.New("incomplete GitHub inventory")
		}
		if len(repos) == total {
			break
		}
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].ID < repos[j].ID })
	return repos, nil
}

func projectExec(app core.App, q string, p dbx.Params) error {
	_, err := app.DB().NewQuery(q).Bind(p).Execute()
	return err
}

func projectID(app core.App, r githubRepo) (string, error) {
	base := projectSlug(r.Name)
	base = base[:min(len(base), 48)]
	owner := projectSlug(r.Owner.Login)
	for i := 0; ; i++ {
		id := base
		if i > 0 {
			suffix := ""
			if i > 1 {
				suffix = "-" + strconv.Itoa(i)
			}
			id += "-" + owner[:min(len(owner), 64-len(base)-1-len(suffix))] + suffix
		}
		var used int
		if err := app.DB().NewQuery(`SELECT EXISTS(SELECT 1 FROM mm_projects WHERE key={:id})`).Bind(dbx.Params{"id": id}).Row(&used); err != nil {
			return "", err
		}
		if used == 0 {
			return id, nil
		}
	}
}

// Move changing URLs aside before resolving seed URLs. This supports two IDs
// swapping URLs (and reuse of an old name) without transferring project IDs.
func projectStageRenames(tx core.App, repos []githubRepo) error {
	for _, r := range repos {
		if err := projectExec(tx, `UPDATE mm_project_repos SET repo_url='urn:github:repo:' || github_repo_id WHERE github_repo_id={:id} AND repo_url!={:url}`, dbx.Params{"id": r.ID, "url": r.url()}); err != nil {
			return err
		}
	}
	return nil
}

func projectUpsert(tx core.App, r githubRepo, actor string) (string, error) {
	p := dbx.Params{"id": r.ID, "url": r.url()}
	var manual int
	if err := tx.DB().NewQuery(`SELECT EXISTS(SELECT 1 FROM mm_project_repos r JOIN mm_projects p ON r.project=p.key WHERE r.repo_url={:url} AND p.source='manual')`).Bind(p).Row(&manual); err != nil {
		return "", err
	}
	if manual != 0 {
		return "", nil
	}

	var project string
	err := tx.DB().NewQuery(`SELECT project FROM mm_project_repos WHERE github_repo_id={:id}`).Bind(p).Row(&project)
	switch {
	case err == nil:
		p["project"] = project
		// A retired repo in a multi-repo project may have occupied the new URL.
		if err := projectExec(tx, `UPDATE mm_project_repos SET repo_url='urn:github:repo:' || github_repo_id
     WHERE project={:project} AND repo_url={:url} AND github_repo_id!={:id} AND present=0`, p); err != nil {
			return "", err
		}
		if err := projectExec(tx, `DELETE FROM mm_project_repos WHERE project={:project} AND repo_url={:url} AND github_repo_id IS NULL`, p); err != nil {
			return "", err
		}
		// A legacy seed in a different project can already own the new URL.
		// Do not create a second claim when the GitHub repo is renamed.
		return project, projectExec(tx, `UPDATE mm_project_repos SET repo_url={:url},present=1 WHERE github_repo_id={:id}
		 AND NOT EXISTS (SELECT 1 FROM mm_project_repos WHERE repo_url={:url} AND project!={:project})`, p)
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	err = tx.DB().NewQuery(`SELECT project FROM mm_project_repos WHERE repo_url={:url} AND github_repo_id IS NULL`).Bind(p).Row(&project)
	if err == nil {
		return project, projectExec(tx, `UPDATE mm_project_repos SET github_repo_id={:id},present=1 WHERE repo_url={:url} AND github_repo_id IS NULL`, p)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	key, ok := omniNormalizeRepoKey(r.url())
	if !ok {
		return "", errors.New("invalid GitHub repo key")
	}
	return projectCreate(tx, r, actor, "github", key)
}

func projectCreate(tx core.App, r githubRepo, actor, source, key string) (string, error) {
	project, err := projectID(tx, r)
	if err != nil {
		return "", err
	}
	col, err := tx.FindCollectionByNameOrId("mm_projects")
	if err != nil {
		return "", err
	}
	row := core.NewRecord(col)
	row.Set("key", project)
	row.Set("title", r.Name)
	row.Set("status", "active")
	row.Set("source", source)
	row.Set("added_by", actor)
	row.Set("synced_at", time.Now())
	row.Set("repos", []string{key})
	if err := tx.Save(row); err != nil {
		return "", err
	}
	var githubID any
	if source == "github" {
		githubID = r.ID
	}
	return project, projectExec(tx, `INSERT INTO mm_project_repos(project,github_repo_id,repo_url) VALUES({:project},{:id},{:url})`, dbx.Params{"project": project, "id": githubID, "url": "https://" + key})
}

func projectRefreshProjection(tx core.App, id string) error {
	p := dbx.Params{"project": id}
	var rows []struct {
		URL     string `db:"repo_url"`
		Present int    `db:"present"`
	}
	if err := tx.DB().NewQuery(`SELECT repo_url,present FROM mm_project_repos WHERE project={:project} ORDER BY rowid`).Bind(p).All(&rows); err != nil {
		return err
	}
	r, err := tx.FindFirstRecordByFilter("mm_projects", "key={:project}", p)
	if err != nil {
		return err
	}
	repos := make([]string, 0, len(rows))
	anyPresent := false
	for _, row := range rows {
		anyPresent = anyPresent || row.Present != 0
		if key, ok := strings.CutPrefix(row.URL, "https://"); ok && (row.Present != 0) {
			repos = append(repos, key)
		}
	}
	hidden := r.GetBool("manual_hidden") || (len(rows) > 0 && !anyPresent)
	if hidden != r.GetBool("hidden") || !slices.Equal(omniStringList(r, "repos"), repos) {
		r.Set("hidden", hidden)
		r.Set("repos", repos)
		if err := tx.Save(r); err != nil {
			return err
		}
	}
	if hidden {
		return projectCancelQueuedOpens(tx, id)
	}
	return nil
}

func projectCancelQueuedOpens(tx core.App, id string) error {
	return projectExec(tx, `UPDATE mm_device_commands SET status='cancelled'
  WHERE kind IN ('open','inbox_open') AND status='queued' AND json_extract(args,'$.inbox_item') IN (SELECT id FROM mm_requests WHERE project={:project})`, dbx.Params{"project": id})
}

func (p *companyProjects) sync(ctx context.Context, app core.App, source func(core.App) (projectsApp, error)) error {
	release, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	c, err := source(app)
	if err != nil {
		return err
	}
	repos, err := c.inventory(ctx)
	if err != nil {
		return err
	}
	if err := projectColdSeed(app); err == nil {
		if kind, _ := omniProjectsSource(); kind != "" {
			if _, err := omniSyncProjects(ctx, app, projectColdSeed, c.checkCurrent); err != nil && !errors.Is(err, errProjectSeeded) {
				return err
			}
		}
	} else if !errors.Is(err, errProjectSeeded) {
		return err
	}
	return app.RunInTransaction(func(tx core.App) error {
		if err := c.checkCurrent(tx); err != nil {
			return err
		}
		if err := projectExec(tx, `UPDATE mm_project_repos SET present=0 WHERE github_repo_id IS NOT NULL AND present!=0`, nil); err != nil {
			return err
		}
		if err := projectStageRenames(tx, repos); err != nil {
			return err
		}
		for _, r := range repos {
			if err := projectExec(tx, `UPDATE mm_project_repos SET repo_url='urn:github:repo:' || github_repo_id WHERE repo_url={:url} AND github_repo_id!={:id} AND present=0`, dbx.Params{"url": r.url(), "id": r.ID}); err != nil {
				return err
			}
			if _, err := projectUpsert(tx, r, ""); err != nil {
				return err
			}
		}
		var ids []string
		if err := tx.DB().NewQuery(`SELECT DISTINCT project FROM mm_project_repos WHERE github_repo_id IS NOT NULL`).Column(&ids); err != nil {
			return err
		}
		for _, id := range ids {
			if err := projectRefreshProjection(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func directoryGitHubUnconfigured(app core.App) bool {
	s, err := readDirectoryGitHub(app)
	return err == nil && s.Org == ""
}

func activeProjectsApp(app core.App) (projectsApp, error) {
	c, err := directoryProjectsApp(app)
	var f *omniFailure
	if !errors.As(err, &f) || f.Code != githubNotConnected {
		return c, err
	}
	if env, ok := readProjectsApp(); ok {
		return env, nil
	}
	return c, err
}

func directoryProjectsApp(app core.App) (projectsApp, error) {
	s, err := readDirectoryGitHub(app)
	if err != nil {
		return projectsApp{}, err
	}
	if s.Org == "" {
		return projectsApp{}, omniFail(githubNotConnected)
	}
	c := projectsApp{org: s.Org, installation: s.Installation, directoryRev: s.Rev, pushedToken: s.token, expires: s.expires}
	if !s.validToken() {
		return c, omniFail(githubTokenExpired)
	}
	return c, nil
}

// Config writes do not wait for the network. Fence old inventories at commit
// so a disconnect or config change cannot apply an in-flight snapshot.
func (c projectsApp) checkCurrent(tx core.App) error {
	if disabled, err := directoryDisabled(tx); err != nil {
		return err
	} else if disabled {
		return omniFail(githubNotConnected)
	}
	s, err := readDirectoryGitHub(tx)
	if err != nil {
		return err
	}
	if (s.Org != "" && s.Rev != c.directoryRev) || (s.Org == "" && c.directoryRev != 0) {
		return omniFail("conflict")
	}
	if c.directoryRev != 0 && !c.expires.After(time.Now()) {
		return omniFail(githubTokenExpired)
	}
	return nil
}

func (p *companyProjects) refresh(app core.App) {
	if projectsV1() {
		p.runInventory(app, activeProjectsApp)
	}
}

func (p *companyProjects) runInventory(app core.App, source func(core.App) (projectsApp, error)) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := p.sync(ctx, app, source); err != nil {
		var f *omniFailure
		if errors.As(err, &f) {
			if f.Code != githubTokenExpired && f.Code != githubNotConnected {
				app.Logger().Warn("GitHub project inventory sync skipped", "code", f.Code)
			}
		} else {
			// Upstream or database errors are deliberately not logged verbatim.
			app.Logger().Warn("GitHub project inventory sync failed")
		}
	}
}

func (p *companyProjects) queueDirectorySync(app core.App) {
	p.directoryMu.Lock()
	defer p.directoryMu.Unlock()
	if p.directoryRunning {
		p.directoryPending = true
		return
	}
	p.directoryRunning = true
	go func() {
		for {
			p.runInventory(app, directoryProjectsApp)
			p.directoryMu.Lock()
			if !p.directoryPending {
				p.directoryRunning = false
				p.directoryMu.Unlock()
				return
			}
			p.directoryPending = false
			p.directoryMu.Unlock()
		}
	}()
}

func (p *companyProjects) webhook(e *core.RequestEvent) error {
	c, ok := readProjectsApp()
	if !projectsV1() {
		return directoryFeatureDisabled(e, "projects_v1", "MEGAMIND_PROJECTS_V1")
	}
	if !ok || c.secret == "" {
		return omniError(e, "not_found")
	}
	if state, err := readDirectoryGitHub(e.App); err != nil || state.Org != "" {
		return omniError(e, "not_found")
	}
	sig, ok := strings.CutPrefix(e.Request.Header.Get("X-Hub-Signature-256"), "sha256=")
	if !ok || len(sig) != sha256.Size*2 {
		return omniError(e, "unauthenticated")
	}
	decoded, err := hex.DecodeString(sig)
	if err != nil {
		return omniError(e, "unauthenticated")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, 1<<20))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return directoryError(413, "payload_too_large", "Webhook request exceeds its body limit.").write(e)
		}
		return omniError(e, "invalid_request")
	}
	mac := hmac.New(sha256.New, []byte(c.secret))
	mac.Write(raw)
	if !hmac.Equal(decoded, mac.Sum(nil)) {
		return omniError(e, "unauthenticated")
	}
	var delivery struct {
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
		Organization struct {
			Login string `json:"login"`
		} `json:"organization"`
		Repository githubRepo `json:"repository"`
	}
	if json.Unmarshal(raw, &delivery) != nil || delivery.Installation.ID != c.installation || !strings.EqualFold(delivery.Organization.Login, c.org) || (delivery.Repository.Owner.Login != "" && !strings.EqualFold(delivery.Repository.Owner.Login, c.org)) {
		return omniError(e, "forbidden")
	}
	// The header delivery ID is not covered by the MAC. Deduplicate by the
	// authenticated body and admit at most one waiting/running webhook sync.
	digest := sha256.Sum256(raw)
	p.webhookMu.Lock()
	now := time.Now()
	for key, until := range p.webhookSeen {
		if !until.After(now) {
			delete(p.webhookSeen, key)
		}
	}
	if _, ok := p.webhookSeen[digest]; ok {
		p.webhookMu.Unlock()
		return e.JSON(200, map[string]bool{"ok": true})
	}
	if p.webhookBusy || len(p.webhookSeen) >= 1024 {
		p.webhookMu.Unlock()
		e.Response.Header().Set("Retry-After", "60")
		return omniError(e, "upstream_unavailable")
	}
	p.webhookBusy = true
	p.webhookMu.Unlock()
	defer func() {
		p.webhookMu.Lock()
		p.webhookBusy = false
		p.webhookMu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(e.Request.Context(), 45*time.Second)
	defer cancel()
	if err := p.sync(ctx, e.App, func(core.App) (projectsApp, error) { return c, nil }); err != nil {
		return companyWriteFailure(e, err)
	}
	p.webhookMu.Lock()
	if p.webhookSeen == nil {
		p.webhookSeen = make(map[[sha256.Size]byte]time.Time)
	}
	p.webhookSeen[digest] = time.Now().Add(10 * time.Minute)
	p.webhookMu.Unlock()
	return e.JSON(200, map[string]bool{"ok": true})
}

func (p *companyProjects) add(e *core.RequestEvent) error {
	if !projectsV1() {
		return directoryFeatureDisabled(e, "projects_v1", "MEGAMIND_PROJECTS_V1")
	}
	user, _, f := companyWritableMember(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	var in struct {
		RepoURL string `json:"repo_url"`
	}
	if omniDecode(e, &in) != nil {
		return omniError(e, "invalid_request")
	}
	repoURL, ok := githubProjectURL(in.RepoURL)
	if !ok {
		return omniError(e, "invalid_request")
	}
	key, ok := omniNormalizeRepoKey(repoURL)
	if !ok {
		return omniError(e, "invalid_request")
	}
	repoURL, ok = githubProjectURL("https://" + key)
	if !ok {
		return omniError(e, "invalid_request")
	}
	owner, name, _ := strings.Cut(strings.TrimPrefix(key, "github.com/"), "/")
	ctx, cancel := context.WithTimeout(e.Request.Context(), 45*time.Second)
	defer cancel()
	release, err := p.lock(ctx)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	defer release()
	var id string
	// Reject known duplicates before any network request, including while the
	// installation is out of service. Check again in the write transaction.
	if err := projectCheckRepoKey(e.App, key); err != nil {
		return companyWriteFailure(e, err)
	}
	c, err := activeProjectsApp(e.App)
	var match *githubRepo
	if c.org != "" && strings.EqualFold(c.org, owner) {
		if err != nil {
			return companyWriteFailure(e, err)
		}
		repos, err := c.inventory(ctx)
		if err != nil {
			return companyWriteFailure(e, err)
		}
		for _, r := range repos {
			if r.url() == repoURL {
				match = &r
				break
			}
		}
	} else if err != nil {
		var f *omniFailure
		if !errors.As(err, &f) || (f.Code != githubNotConnected && f.Code != githubTokenExpired) {
			return companyWriteFailure(e, err)
		}
	}
	err = e.App.RunInTransaction(func(tx core.App) error {
		if f := companyMemberActive(tx, user.Id); f != nil {
			return f
		}
		if err := projectCheckRepoKey(tx, key); err != nil {
			return err
		}
		if match == nil {
			var repo githubRepo
			repo.Name, repo.Owner.Login = name, owner
			id, err = projectCreate(tx, repo, user.Id, "manual", key)
			return err
		}
		if err := c.checkCurrent(tx); err != nil {
			return err
		}
		if err := projectStageRenames(tx, []githubRepo{*match}); err != nil {
			return err
		}
		id, err = projectUpsert(tx, *match, user.Id)
		if err != nil {
			return err
		}
		return projectRefreshProjection(tx, id)
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]string{"id": id})
}

func projectCheckRepoKey(app core.App, key string) error {
	var exists int
	if err := app.DB().NewQuery(`SELECT EXISTS(SELECT 1 FROM mm_project_repos WHERE repo_url={:url})`).Bind(dbx.Params{"url": "https://" + key}).Row(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return omniFail("conflict")
	}
	return nil
}

func projectList(e *core.RequestEvent) error {
	if !projectsV1() {
		return directoryFeatureDisabled(e, "projects_v1", "MEGAMIND_PROJECTS_V1")
	}
	user, device, f := omniPrincipal(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	args := map[string]any{}
	for _, name := range []string{"limit", "cursor"} {
		if value := e.Request.URL.Query().Get(name); value != "" {
			if name == "limit" {
				n, err := strconv.Atoi(value)
				if err != nil {
					return omniError(e, "invalid_request")
				}
				args[name] = float64(n)
			} else {
				args[name] = value
			}
		}
	}
	if f := omniCheckArgs("projects_list", args); f != nil {
		return omniWriteError(e, f)
	}
	result, f := omniToolProjectsList(omniScope{app: e.App, user: user, device: device}, args)
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(200, result)
}

func projectStatus(e *core.RequestEvent) error {
	if !projectsV1() {
		return directoryFeatureDisabled(e, "projects_v1", "MEGAMIND_PROJECTS_V1")
	}
	if _, _, f := omniPrincipal(e); f != nil {
		return omniWriteError(e, f)
	}
	if _, err := activeProjectsApp(e.App); err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]string{"status": "ok"})
}

func projectDelete(e *core.RequestEvent) error {
	if !projectsV1() {
		return directoryFeatureDisabled(e, "projects_v1", "MEGAMIND_PROJECTS_V1")
	}
	user, device, f := companyWritableMember(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	id := e.Request.PathValue("id")
	err := e.App.RunInTransaction(func(tx core.App) error {
		if f := companyWriteGuard(e, tx, user, device); f != nil {
			return f
		}
		if !directoryAdmin(tx, user) {
			return omniFail("forbidden")
		}
		row, err := tx.FindFirstRecordByFilter("mm_projects", `key={:id} && private_owner=''`, dbx.Params{"id": id})
		if errors.Is(err, sql.ErrNoRows) {
			return omniFail("not_found")
		}
		if err != nil {
			return err
		}
		if err := projectCancelQueuedOpens(tx, id); err != nil {
			return err
		}
		return tx.Delete(row)
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]any{"ok": true})
}

func projectHide(e *core.RequestEvent) error {
	if !projectsV1() {
		return directoryFeatureDisabled(e, "projects_v1", "MEGAMIND_PROJECTS_V1")
	}
	user, device, f := companyWritableMember(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	var in struct {
		Hidden *bool `json:"hidden"`
	}
	if omniDecode(e, &in) != nil || in.Hidden == nil {
		return omniError(e, "invalid_request")
	}
	id := e.Request.PathValue("id")
	var hidden bool
	err := e.App.RunInTransaction(func(tx core.App) error {
		if f := companyWriteGuard(e, tx, user, device); f != nil {
			return f
		}
		row, err := tx.FindFirstRecordByFilter("mm_projects", "key={:id}", dbx.Params{"id": id})
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !omniRoomVisible(row, user.Id)) {
			return omniFail("not_found")
		}
		if err != nil {
			return err
		}
		row.Set("manual_hidden", *in.Hidden)
		if err := tx.Save(row); err != nil {
			return err
		}
		if err := projectRefreshProjection(tx, id); err != nil {
			return err
		}
		row, err = tx.FindRecordById("mm_projects", row.Id)
		if err != nil {
			return err
		}
		hidden = row.GetBool("hidden")
		return nil
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]any{"id": id, "hidden": hidden})
}
