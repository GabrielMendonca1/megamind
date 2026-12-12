package megamind

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const (
	githubNotConnected = "github_not_connected"
	githubOrgMismatch  = "github_org_mismatch"
	githubTokenExpired = "github_token_expired"
)

type directoryGitHubConfig struct {
	Rev          int64  `db:"github_rev" json:"rev"`
	Org          string `db:"github_org" json:"org"`
	OrgID        int64  `db:"github_org_id" json:"org_id"`
	Installation int64  `db:"github_installation_id" json:"installation_id"`
}

type directoryGitHubState struct {
	directoryGitHubConfig
	token   string
	expires time.Time
}

func readDirectoryGitHub(app core.App) (directoryGitHubState, error) {
	var row struct {
		directoryGitHubConfig
		Token   string `db:"github_token"`
		Expires string `db:"github_expires_at"`
	}
	err := app.DB().NewQuery(`SELECT github_rev,github_org,github_org_id,github_installation_id,github_token,github_expires_at FROM mm_directory_settings WHERE id=1`).One(&row)
	expires, _ := time.Parse(time.RFC3339, row.Expires)
	return directoryGitHubState{row.directoryGitHubConfig, row.Token, expires}, err
}

func (s directoryGitHubState) validToken() bool {
	return s.token != "" && s.expires.After(time.Now())
}

func githubDirectoryReply(code string) directoryReply {
	f := omniFail(code)
	return directoryError(omniStatuses[code], code, f.Message)
}

func (p *companyProjects) registerDirectoryGitHub(g *router.RouterGroup[*core.RequestEvent]) {
	github := g.Group("/directory/github").Unbind(apis.DefaultActivityLoggerMiddlewareId)
	handle := func(action string) func(*core.RequestEvent) error {
		return func(e *core.RequestEvent) error {
			return directorySync(e, nil, func(tx core.App, raw []byte) (directoryReply, error) {
				if action == "sync" && !projectsV1() {
					return directoryDisabledReply("projects_v1", "MEGAMIND_PROJECTS_V1"), nil
				}
				return directoryGitHubApply(tx, action, raw)
			}, func() { p.queueDirectorySync(e.App) })
		}
	}
	github.PUT("", handle("config"))
	github.DELETE("", handle("disconnect"))
	github.PUT("/token", handle("token"))
	github.POST("/sync", handle("sync"))
}

func directoryGitHubApply(tx core.App, action string, raw []byte) (directoryReply, error) {
	current, err := readDirectoryGitHub(tx)
	if err != nil {
		return directoryReply{}, err
	}
	invalid := githubDirectoryReply("invalid_request")
	stale := directoryJSON(200, map[string]any{"stale": true, "rev": current.Rev})
	ok := directoryReply{200, directoryOK}
	switch action {
	case "sync":
		if len(raw) != 0 {
			var in map[string]json.RawMessage
			if json.Unmarshal(raw, &in) != nil || in == nil || len(in) != 0 {
				return invalid, nil
			}
		}
		if current.Org == "" {
			return githubDirectoryReply(githubNotConnected), nil
		}
		if !current.validToken() {
			return githubDirectoryReply(githubTokenExpired), nil
		}
		return directoryReply{http.StatusAccepted, directoryOK}, nil
	case "token":
		var in struct {
			Rev     int64     `json:"rev"`
			Token   string    `json:"token"`
			Expires time.Time `json:"expires_at"`
		}
		if json.Unmarshal(raw, &in) != nil || in.Rev < 1 || in.Expires.IsZero() || in.Token == "" || strings.IndexFunc(in.Token, func(r rune) bool { return r <= ' ' || r >= 127 }) >= 0 {
			return invalid, nil
		}
		if current.Org == "" {
			return githubDirectoryReply(githubNotConnected), nil
		}
		if in.Rev != current.Rev || !in.Expires.After(current.expires) {
			return stale, nil
		}
		if !in.Expires.After(time.Now()) {
			return githubDirectoryReply(githubTokenExpired), nil
		}
		q := tx.DB().NewQuery(`UPDATE mm_directory_settings SET github_token={:token},github_expires_at={:expires} WHERE id=1`)
		// dbx logSQL interpolates parameters even though SQL execution binds them.
		q.LogFunc, q.ExecLogFunc = nil, nil
		_, err := q.Bind(dbx.Params{"token": in.Token, "expires": in.Expires.UTC().Format(time.RFC3339Nano)}).Execute()
		return ok, err
	default:
		var in directoryGitHubConfig
		if action == "disconnect" {
			var deletion struct {
				Rev int64 `json:"rev"`
			}
			if json.Unmarshal(raw, &deletion) != nil {
				return invalid, nil
			}
			in.Rev = deletion.Rev
		} else if json.Unmarshal(raw, &in) != nil || !githubPart.MatchString(in.Org) || in.Org == "." || in.Org == ".." || in.OrgID < 1 || in.Installation < 1 {
			return invalid, nil
		}
		if in.Rev < 1 {
			return invalid, nil
		}
		if in.Rev <= current.Rev {
			return stale, nil
		}
		if action == "config" && current.Org != "" && (!strings.EqualFold(current.Org, in.Org) || current.OrgID != in.OrgID) {
			return githubDirectoryReply(githubOrgMismatch), nil
		}
		return ok, projectExec(tx, `UPDATE mm_directory_settings SET github_rev={:rev},github_org={:org},github_org_id={:orgID},github_installation_id={:installation},github_token='',github_expires_at='' WHERE id=1`, dbx.Params{"rev": in.Rev, "org": in.Org, "orgID": in.OrgID, "installation": in.Installation})
	}
}
