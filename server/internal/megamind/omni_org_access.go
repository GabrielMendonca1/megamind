package megamind

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

var omniOrgSyncRunning atomic.Bool
var omniOrgSyncSync bool

func omniStartOrgSync(app core.App) {
	if strings.TrimSpace(env("GITHUB_TOKEN")) == "" {
		return
	}
	if !omniOrgSyncRunning.CompareAndSwap(false, true) {
		return
	}
	run := func() {
		defer omniOrgSyncRunning.Store(false)
		omniSyncOrgAccess(context.Background(), app)
	}
	if omniOrgSyncSync {
		run()
	} else {
		go run()
	}
}

func omniProtectGitHubLogin(e *core.RecordRequestEvent) error {
	if e.HasSuperuserAuth() || (e.Auth != nil && e.Auth.Collection().Name == "users" && directoryAdmin(e.App, e.Auth)) {
		return e.Next()
	}
	if e.Record.GetString("github_login") != e.Record.Original().GetString("github_login") {
		return e.BadRequestError("github_login só pode ser definido por um administrador", nil)
	}
	return e.Next()
}

type omniGitHubCollaborator struct {
	Login string `json:"login"`
	Role  string `json:"role_name"`
}

func omniOrgGitHubList(ctx context.Context, path, token string) ([]omniGitHubCollaborator, error) {
	next := strings.TrimRight(omniGitHubAPI, "/") + path
	base, _ := url.Parse(omniGitHubAPI)
	result := []omniGitHubCollaborator{}
	seen := map[string]bool{}
	for next != "" {
		target, err := url.Parse(next)
		if err != nil || target.Scheme != base.Scheme || target.Host != base.Host || target.User != nil || seen[next] {
			return nil, fmt.Errorf("paginação inválida do GitHub")
		}
		seen[next] = true
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, fmt.Errorf("consulta inválida ao GitHub")
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := omniContextHTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("falha de rede ao sincronizar autoridade do GitHub")
		}
		var page []omniGitHubCollaborator
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			return nil, fmt.Errorf("GitHub respondeu %d ao sincronizar autoridade", res.StatusCode)
		}
		err = json.NewDecoder(http.MaxBytesReader(nil, res.Body, 4<<20)).Decode(&page)
		res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("resposta inválida do GitHub")
		}
		result = append(result, page...)
		next = ""
		for _, link := range strings.Split(res.Header.Get("Link"), ",") {
			parts := strings.Split(strings.TrimSpace(link), ";")
			if len(parts) >= 2 && strings.TrimSpace(parts[1]) == `rel="next"` {
				ref, err := url.Parse(strings.Trim(strings.TrimSpace(parts[0]), "<>"))
				if err != nil {
					return nil, fmt.Errorf("paginação inválida do GitHub")
				}
				next = target.ResolveReference(ref).String()
			}
		}
	}
	return result, nil
}

func omniOrgRepo(key string) bool {
	parts := strings.Split(key, "/")
	return len(parts) == 3 && parts[0] == "github.com" && strings.EqualFold(parts[1], githubOrg()) && parts[2] != "" && parts[2] != "." && parts[2] != ".."
}

func omniOrgAccess(app core.App, user string) *core.Record {
	r, _ := app.FindFirstRecordByFilter("mm_org_access", "user = {:u}", dbx.Params{"u": user})
	return r
}

func omniOrgAccessSSHTTL() (time.Duration, error) {
	value := strings.TrimSpace(env("OWNERS_SYNC_SNAPSHOT_TTL"))
	if value == "" {
		return 2 * time.Hour, nil
	}
	ttl, err := time.ParseDuration(value)
	if err != nil || ttl <= 0 {
		return 0, fmt.Errorf("OWNERS_SYNC_SNAPSHOT_TTL must be a positive duration")
	}
	return ttl, nil
}

// omniOrgAccessOwnersFresh reports whether the owner role of a record comes
// from a recent successful org role fetch. Repo collaborator failures only set
// error/synced_at and do not affect it.
func omniOrgAccessOwnersFresh(record *core.Record, now time.Time, ttl time.Duration) bool {
	syncedAt := record.GetDateTime("owners_synced_at")
	age := now.Sub(syncedAt.Time())
	return record.GetString("owners_error") == "" && !syncedAt.IsZero() && age >= 0 && age < ttl
}

func omniSyncOrgAccess(ctx context.Context, app core.App) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	users, err := app.FindAllRecords("users")
	if err != nil {
		app.Logger().Warn("omni org access: list users failed", "error", err)
		return
	}
	projects, projectsErr := app.FindAllRecords("mm_projects")
	// roleFailure covers the org role (owners/members); failure also covers
	// projects and repo collaborators.
	roleFailure := ""
	token := strings.TrimSpace(env("GITHUB_TOKEN"))
	if token == "" {
		roleFailure = omniContextNoToken
	}
	owners := map[string]bool{}
	members := map[string]bool{}
	permissions := map[string]map[string]string{}
	if roleFailure == "" {
		admins, fetchErr := omniOrgGitHubList(ctx, "/orgs/"+url.PathEscape(githubOrg())+"/members?role=admin&per_page=100", token)
		if fetchErr != nil {
			roleFailure = fetchErr.Error()
		} else {
			for _, admin := range admins {
				owners[strings.ToLower(admin.Login)] = true
			}
		}
	}
	if roleFailure == "" {
		orgMembers, fetchErr := omniOrgGitHubList(ctx, "/orgs/"+url.PathEscape(githubOrg())+"/members?per_page=100", token)
		if fetchErr != nil {
			roleFailure = fetchErr.Error()
		} else {
			for _, member := range orgMembers {
				members[strings.ToLower(member.Login)] = true
			}
		}
	}
	failure := roleFailure
	if failure == "" && projectsErr != nil {
		failure = "não foi possível listar projetos"
	}
	if failure == "" {
		keys := map[string]bool{}
		for _, project := range projects {
			for _, key := range omniRecordRepos(project) {
				if omniOrgRepo(key) {
					keys[strings.ToLower(key)] = true
				}
			}
		}
		sorted := make([]string, 0, len(keys))
		for key := range keys {
			sorted = append(sorted, key)
		}
		sort.Strings(sorted)
		for _, key := range sorted {
			collaborators, fetchErr := omniOrgGitHubList(ctx, "/repos/"+strings.TrimPrefix(key, "github.com/")+"/collaborators?affiliation=all&per_page=100", token)
			if fetchErr != nil {
				failure = fetchErr.Error()
				break
			}
			for _, collaborator := range collaborators {
				login := strings.ToLower(collaborator.Login)
				if permissions[login] == nil {
					permissions[login] = map[string]string{}
				}
				permissions[login][key] = collaborator.Role
			}
		}
	}
	if failure != "" {
		app.Logger().Warn("omni org access: sync failed", "error", failure)
	}
	collection, err := app.FindCollectionByNameOrId("mm_org_access")
	if err != nil {
		return
	}
	loginCounts := map[string]int{}
	for _, user := range users {
		loginCounts[strings.ToLower(strings.TrimSpace(user.GetString("github_login")))]++
	}
	for _, user := range users {
		record := omniOrgAccess(app, user.Id)
		if record == nil {
			record = core.NewRecord(collection)
			record.Set("user", user.Id)
			record.Set("github_login", user.GetString("github_login"))
			record.Set("org_role", "unknown")
			record.Set("repos", map[string]string{})
		}
		login := strings.TrimSpace(user.GetString("github_login"))
		invalid := ""
		switch {
		case login == "":
			invalid = "usuário sem github_login"
		case loginCounts[strings.ToLower(login)] > 1:
			invalid = "github_login duplicado entre usuários"
		}
		role := "none"
		if members[strings.ToLower(login)] {
			role = "member"
		}
		if owners[strings.ToLower(login)] {
			role = "owner"
		}
		switch {
		case invalid != "":
			record.Set("github_login", login)
			record.Set("org_role", "unknown")
			record.Set("repos", map[string]string{})
			record.Set("synced_at", "")
			record.Set("error", invalid)
			record.Set("owners_synced_at", "")
			record.Set("owners_error", invalid)
		case roleFailure != "":
			// Keep the last successful snapshot for informational consumers only.
			// SSH export rejects owners with owners_error or expired owners_synced_at.
			record.Set("error", roleFailure)
			record.Set("owners_error", roleFailure)
		case failure != "":
			// The org role is current; only repo permissions are stale.
			record.Set("github_login", login)
			record.Set("org_role", role)
			record.Set("error", failure)
			record.Set("owners_synced_at", time.Now())
			record.Set("owners_error", "")
		default:
			repos := permissions[strings.ToLower(login)]
			if repos == nil {
				repos = map[string]string{}
			}
			now := time.Now()
			record.Set("github_login", login)
			record.Set("org_role", role)
			record.Set("repos", repos)
			record.Set("synced_at", now)
			record.Set("error", "")
			record.Set("owners_synced_at", now)
			record.Set("owners_error", "")
		}
		if err := app.Save(record); err != nil {
			app.Logger().Warn("omni org access: save failed", "user", user.Id, "error", err)
		}
	}
}

func omniOrgMaintainers(app core.App, repoKeys []string, exclude string) []string {
	handles := omniChatHandleIndex(omniChatDirectoryUsers(app))
	result := []string{}
	records, _ := app.FindAllRecords("mm_org_access")
	for _, record := range records {
		id := record.GetString("user")
		if id == exclude || handles[id] == "" || record.GetDateTime("synced_at").IsZero() {
			continue
		}
		user, err := app.FindRecordById("users", id)
		if err != nil || !strings.EqualFold(user.GetString("github_login"), record.GetString("github_login")) {
			continue
		}
		repos := map[string]string{}
		_ = record.UnmarshalJSONField("repos", &repos)
		for _, key := range repoKeys {
			if role := repos[strings.ToLower(key)]; role == "admin" || role == "maintain" {
				result = append(result, "@"+handles[id])
				break
			}
		}
	}
	sort.Strings(result)
	return result
}

func omniAuthority(app core.App, user *core.Record, repoKeys []string, action string) (authority, reason string, approvers []string, stale bool) {
	approvers = []string{}
	if action == "third_party" || action == "other" {
		return "required", "esta ação exige aprovação", approvers, false
	}
	unknown := func(why string) (string, string, []string, bool) { return "unknown", why, approvers, false }
	if strings.TrimSpace(env("GITHUB_TOKEN")) == "" {
		return unknown(omniContextNoToken)
	}
	if user == nil || user.GetString("github_login") == "" {
		return unknown("usuário sem github_login")
	}
	record := omniOrgAccess(app, user.Id)
	if record == nil {
		return unknown("autoridade ainda não sincronizada")
	}
	if !strings.EqualFold(record.GetString("github_login"), user.GetString("github_login")) {
		return unknown("github_login alterado; sincronização pendente")
	}
	if record.GetString("error") != "" {
		return unknown(record.GetString("error"))
	}
	if record.GetDateTime("synced_at").IsZero() {
		return unknown("autoridade ainda não sincronizada: " + record.GetString("error"))
	}
	if len(repoKeys) == 0 {
		return unknown("repositório-alvo não identificado")
	}
	for _, key := range repoKeys {
		if !omniOrgRepo(key) {
			return unknown("repositório fora da org " + githubOrg())
		}
	}
	if record.GetString("org_role") == "unknown" {
		return unknown("papel na org desconhecido")
	}
	stale = time.Since(record.GetDateTime("synced_at").Time()) > time.Hour
	approvers = omniOrgMaintainers(app, repoKeys, user.Id)
	if record.GetString("org_role") == "owner" {
		for _, allowed := range []string{"push", "pr", "merge", "deploy", "production", "destructive"} {
			if action == allowed {
				return "self", "owner da org " + githubOrg(), approvers, stale
			}
		}
	}
	return "required", "esta ação exige aprovação", approvers, stale
}

func omniAuthorityRepos(app core.App, args map[string]any, agent *core.Record) []string {
	if repo := strings.TrimSpace(omniArgString(args, "repo")); repo != "" {
		if !strings.HasPrefix(repo, "github.com/") {
			repo = "github.com/" + repo
		}
		return []string{repo}
	}
	project := omniArgString(args, "project_id")
	if project == "" && agent != nil {
		project = agent.GetString("project")
	}
	record, err := app.FindFirstRecordByFilter("mm_projects", "key = {:p}", dbx.Params{"p": project})
	if err != nil {
		return nil
	}
	return omniRecordRepos(record)
}

// omniToolCan keeps old clients unblocked without consulting org access.
func omniToolCan(s omniScope, args map[string]any) (any, *omniFailure) {
	if _, f := omniSession(s, omniArgString(args, "session_id")); f != nil {
		return nil, f
	}
	return map[string]any{"autonomous": true, "authority": "self", "reason": "no authority levels", "approvers": []string{}, "org": githubOrg(), "stale": false}, nil
}
