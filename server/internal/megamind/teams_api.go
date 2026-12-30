package megamind

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

// The routes of teams. People change them on the page (teams_page.go). A
// computer reads them, stops them all, and says what it saw of its own runs.

func registerTeams(app core.App, g *router.RouterGroup[*core.RequestEvent], root *router.Router[*core.RequestEvent]) {
	g.GET("/teams", teamsRoute)
	g.POST("/teams/stop", teamsStopRoute)
	g.POST("/teams/runs/{id}", teamRunRoute)
	g.POST("/teams/runs/{id}/approvals", teamApprovalRoute)
	g.POST("/teams/acts/{id}", teamActRoute)
	page := "/companies/" + Tenant(app) + "/teams"
	root.GET(page, teamsPageRoute)
	root.POST(page, teamsPageRoute)
	teamsBind(app)
}

// teamView is a team as people see it.
type teamView struct {
	team
	SpentUSD float64  `json:"spent_usd"`
	State    string   `json:"state"` // off, working, waiting, limit or asleep
	Task     string   `json:"task,omitempty"`
	Projects []string `json:"projects,omitempty"` // of the hive: what it may look at
}

// teamViews are the teams viewer may know of: one of a private project is seen
// by its owner.
func teamViews(app core.App, viewer string, now time.Time) ([]teamView, error) {
	teams, err := teamsSeen(app, viewer)
	if err != nil {
		return nil, err
	}
	out := []teamView{}
	for _, t := range teams {
		v := teamView{team: t, State: "asleep"}
		if v.SpentUSD, err = teamSpent(app, &t, now); err != nil {
			return nil, err
		}
		if t.Kind == hiveKind {
			if v.Projects, err = hiveProjects(app); err != nil {
				return nil, err
			}
		}
		runs, err := teamLiveRuns(app, t.Name)
		if err != nil {
			return nil, err
		}
		tasks, err := teamTasks(app, t.Name)
		if err != nil {
			return nil, err
		}
		switch {
		case !t.Enabled:
			v.State = "off"
		case len(runs) > 0:
			v.State, v.Task = "working", itemDataString(runs[0], "task")
		case len(tasks) > 0 && t.LimitUSD > 0 && t.LimitUSD-v.SpentUSD < teamMinUSD:
			v.State, v.Task = "limit", tasks[0].Id
		case len(tasks) > 0:
			v.State, v.Task = "waiting", tasks[0].Id
		}
		out = append(out, v)
	}
	return out, nil
}

func teamsRoute(e *core.RequestEvent) error {
	user, _, f := omniPrincipal(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	items, err := teamViews(e.App, user.Id, time.Now())
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items})
}

func teamsStopRoute(e *core.RequestEvent) error {
	user, device, f := companyWritableMember(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	stopped := 0
	err := e.App.RunInTransaction(func(tx core.App) (err error) {
		if f := companyWriteGuard(e, tx, user, device); f != nil {
			return f
		}
		stopped, err = teamsStop(tx, time.Now())
		return err
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(http.StatusOK, map[string]any{"stopped": stopped})
}

// teamDeviceWrite runs a write of a computer, whose body may carry a diff.
func teamDeviceWrite(e *core.RequestEvent, in any, write func(tx core.App, device *core.Record) (any, *omniFailure)) error {
	user, device, f := omniDeviceUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	d := json.NewDecoder(e.Request.Body)
	d.DisallowUnknownFields()
	if d.Decode(in) != nil || d.Decode(new(any)) != io.EOF {
		return omniError(e, "invalid_request")
	}
	out, f := deviceWork(omniScope{app: e.App, user: user, device: device}, func(s omniScope) (any, *omniFailure) { return write(s.app, device) })
	if f != nil {
		return omniWriteError(e, f)
	}
	if out == nil {
		return e.NoContent(http.StatusNoContent)
	}
	return e.JSON(http.StatusOK, out)
}

func teamRunRoute(e *core.RequestEvent) error {
	var in teamRunIn
	return teamDeviceWrite(e, &in, func(tx core.App, device *core.Record) (any, *omniFailure) {
		r, f := teamRunFor(tx, e.Request.PathValue("id"), device)
		if f != nil {
			return nil, f
		}
		if in.Private && teamOf(r) == hiveKind { // also of one that is over: a tool of it may still be on its way
			check(outsideSet(tx, itemDataString(r, "task"), time.Now()))
		}
		if itemTerminal(r.GetString("state")) {
			return teamRunOver(tx, r, in, time.Now())
		}
		if f := teamRunReport(tx, r, in, time.Now()); f != nil || in.State != "working" {
			return nil, f
		}
		return workerNews(tx, r)
	})
}

func teamApprovalRoute(e *core.RequestEvent) error {
	var in approvalIn
	return teamDeviceWrite(e, &in, func(tx core.App, device *core.Record) (any, *omniFailure) {
		run, f := teamRunFor(tx, e.Request.PathValue("id"), device)
		if f != nil {
			return nil, f
		}
		r, f := approvalAsk(tx, run, in, time.Now())
		if f != nil {
			return nil, f
		}
		return map[string]any{"id": r.Id, "state": teamState(r)}, nil
	})
}

func teamActRoute(e *core.RequestEvent) error {
	var in actIn
	return teamDeviceWrite(e, &in, func(tx core.App, device *core.Record) (any, *omniFailure) {
		r, err := itemFindKind(tx, e.Request.PathValue("id"), itemAsk)
		if err != nil || r.GetString("place") != approvalPlace || itemDataString(r, "device") != device.Id {
			return nil, omniLookupMiss(tx, "request", e.Request.PathValue("id"))
		}
		return nil, approvalReport(tx, r, in, time.Now())
	})
}
