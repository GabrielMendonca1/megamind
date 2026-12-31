package megamind

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// What mm work draws for a person: who works on which project, who wrote to whom
// (work_network.go), and for one task which worker has which version of it. It
// is read only, and mm carries it as it carries the rest of the person API.

const (
	workWindow   = 7 * 24 * time.Hour
	workMarksMax = 60 // of one project
)

func personWork(e *core.RequestEvent, s omniScope) error {
	id := e.Request.URL.Query().Get("task")
	if id == "" {
		out, err := workOverview(s.app, s.user, s.device, time.Now())
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		return e.JSON(200, out)
	}
	task, f := workFind(s, id)
	if f != nil {
		return omniWriteError(e, f)
	}
	out, err := workDetail(s.app, task, s.user.Id, time.Now())
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(200, out)
}

func workOverview(app core.App, user, device *core.Record, now time.Time) (map[string]any, error) {
	seen := dbx.Params{"viewer": user.Id, "since": omniDate(now.Add(-workWindow))}
	runs, err := teamItems(app, "items.client_id LIKE 'open:%' AND json_extract(items.data, '$.run') IS NOT NULL AND items.project != '' AND items.created >= {:since} AND "+boardSeesSQL("items.project", "viewer"), seen)
	if err != nil {
		return nil, err
	}
	tasks, err := teamItems(app, "+items.place = 'board' AND json_extract(items.data, '$.workers') = 1 AND items.updated >= {:since} AND "+boardSeesSQL("items.project", "viewer"), seen)
	if err != nil {
		return nil, err
	}
	sessions, err := app.FindRecordsByFilter("mm_agents", "last_seen >= {:since}", "-last_seen", omniListLimit, 0, dbx.Params{"since": omniDate(now.Add(-omniRecentWindow))})
	if err != nil {
		return nil, err
	}
	sessions, _ = omniShownSessions(sessions, user.Id, now)
	users, err := app.FindRecordsByFilter("users", "", "created", 0, 0)
	if err != nil {
		return nil, err
	}
	projects, err := app.FindRecordsByFilter("mm_projects", "", "key", 0, 0)
	if err != nil {
		return nil, err
	}

	type mark struct {
		By      string `json:"by"`
		Live    bool   `json:"live"`
		Session bool   `json:"session"`
	}
	type project struct {
		Project  string `json:"project"`
		Working  int    `json:"working"`
		Runs     int    `json:"runs"`
		Sessions int    `json:"sessions"`
		Marks    []mark `json:"marks"` // those at work first
	}
	at := map[string]*project{}
	for _, p := range projects {
		if key := p.GetString("key"); omniRoomVisible(p, user.Id) {
			at[key] = &project{Project: key, Marks: []mark{}}
		}
	}
	busy := map[string]bool{}
	add := func(key, person string, live, session bool) {
		p := at[key]
		if p == nil {
			return
		}
		busy[person] = true
		p.Working += btoi(live)
		p.Sessions += btoi(session)
		p.Runs += btoi(!session)
		p.Marks = append(p.Marks, mark{person, live, session})
	}
	for _, r := range runs {
		if isHive(r) { // nobody's work: it is shown as the hive's
			continue
		}
		add(r.GetString("project"), cmp.Or(itemDataString(r, "asker"), r.GetString("from_person")), !itemTerminal(r.GetString("state")), false)
	}
	for _, s := range sessions {
		if !s.GetBool("closed") && !strings.HasPrefix(s.GetString("directory_spawn_target"), teamSessionTarget) { // a run is there already
			add(s.GetString("project"), s.GetString("owner"), s.GetString("state") == "working", true)
		}
	}
	links, err := workLinks(app, user.Id, now)
	if err != nil {
		return nil, err
	}
	uses, err := workUses(slices.DeleteFunc(slices.Clone(tasks), func(r *core.Record) bool { return at[r.GetString("project")] == nil }), now)
	if err != nil {
		return nil, err
	}
	for _, l := range links { // the network has a name for each
		busy[l.From.Person], busy[l.To.Person] = true, true
	}
	for _, u := range uses {
		busy[u.Person] = true
	}
	people, names := []map[string]any{}, map[string]string{}
	for i, u := range users {
		names[u.Id] = omniOwnerName(u)
		if busy[u.Id] {
			people = append(people, map[string]any{"id": u.Id, "name": names[u.Id], "color": i}) // the same color every time
		}
	}
	active, quiet := []*project{}, 0
	for _, p := range at {
		if len(p.Marks) == 0 {
			quiet++
			continue
		}
		slices.SortStableFunc(p.Marks, func(a, b mark) int { return btoi(b.Live) - btoi(a.Live) })
		p.Marks = p.Marks[:min(len(p.Marks), workMarksMax)]
		active = append(active, p)
	}
	slices.SortFunc(active, func(a, b *project) int {
		return cmp.Or(cmp.Compare(b.Working, a.Working), cmp.Compare(b.Runs+b.Sessions, a.Runs+a.Sessions), cmp.Compare(a.Project, b.Project))
	})

	list := []map[string]any{}
	for _, task := range slices.Backward(tasks) {
		workers, err := workersOf(app, task.Id, false)
		if err != nil {
			return nil, err
		}
		mine := []*core.Record{}
		for _, r := range runs {
			if itemDataString(r, "work") == task.Id {
				mine = append(mine, r)
			}
		}
		spent, _ := workSpent(mine, now)
		by := names[task.GetString("from_person")]
		if isHive(task) {
			by = "@" + hiveKind
		}
		list = append(list, map[string]any{"task": task.Id, "title": boardTitle(task), "by": by, "project": task.GetString("project"),
			"state": workStateWord(task), "workers": len(workers), "spent_usd": spent, "at": omniV8Ago(task.GetDateTime("updated").Time(), now)})
		if isHive(task) {
			list[len(list)-1]["hive"] = true
		}
	}
	waiting, err := pageApprovals(app, user, memberIsOwner(app, user), map[string]string{})
	if err != nil {
		return nil, err
	}
	approvals := []map[string]any{}
	for _, a := range waiting {
		if a.WaitingFor == "" {
			approvals = append(approvals, map[string]any{"id": a.ID, "digest": a.Digest, "title": a.Title, "why": a.Why, "project": a.Project, "computer": a.Computer, "command": a.Command,
				"commit": a.Commit, "reviewed_by": a.Reviewed, "files": a.Files, "diff": a.Diff, "cut": a.Cut})
			if a.Act != "" && hiveDesktop(app, user.Id, device.Id, now) != nil {
				maps.Copy(approvals[len(approvals)-1], map[string]any{"act": a.Act, "branch": a.Branch, "web": a.Web, "live": a.Live, "outside": a.Outside})
			} else if a.Act != "" { // an older mm shows this as what would run
				approvals[len(approvals)-1]["command"] = a.says()
			}
		}
	}
	key, err := approvalKeyOf(app, device.Id, user.Id)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"device": device.Id, "approval_key": approvalKeyCode(key), "company": Name(app), "people": people, "projects": active, "quiet": quiet, "tasks": list, "approvals": approvals, "links": links, "sources": uses}
	if out["spent"], err = workCosts(app, user.Id, now); err != nil {
		return nil, err
	}
	hive, err := hiveShown(app, user, device, now)
	if hive != nil {
		out["hive"] = hive
	}
	return out, err
}

type workModel struct {
	Model string  `json:"model" db:"model"`
	Week  float64 `json:"week" db:"week"`
	Runs  int     `json:"runs" db:"runs"`
	Today float64 `json:"-" db:"today"`
	Hive  float64 `json:"-" db:"hive"`
}

// workCosts is what the runs the viewer may see cost, as mm measured them: those
// that began in the window, and of them those that live or ended today (UTC).
func workCosts(app core.App, viewer string, now time.Time) (map[string]any, error) {
	models := []workModel{}
	err := app.DB().NewQuery(`SELECT model, sum(cost) AS week, count(*) AS runs, sum(CASE WHEN live OR updated >= {:day} THEN cost ELSE 0 END) AS today, sum(CASE WHEN hive THEN cost ELSE 0 END) AS hive
FROM (SELECT COALESCE(json_extract(items.data, '$.model'), '') AS model, COALESCE(json_extract(items.data, '$.cost'), 0.0) AS cost, items.updated, items.state IN ('open','in_progress') AS live,
 json_extract(items.data, '$.team') = 'hive' OR COALESCE(json_extract(items.data, '$.hive'), '') != '' AS hive
 FROM items WHERE items.kind = 'ask' AND items.client_id LIKE 'open:%' AND json_extract(items.data, '$.run') IS NOT NULL AND items.created >= {:since} AND ` + boardSeesSQL("items.project", "viewer") + `)
GROUP BY model ORDER BY week DESC, runs DESC, model`).
		Bind(dbx.Params{"viewer": viewer, "since": omniDate(now.Add(-workWindow)), "day": omniDate(now.UTC().Truncate(24 * time.Hour))}).All(&models)
	if err != nil {
		return nil, err
	}
	today, week, hive := 0.0, 0.0, 0.0
	for _, m := range models {
		today, week, hive = today+m.Today, week+m.Week, hive+m.Hive
	}
	return map[string]any{"today": today, "week": week, "models": models, "hive_week": hive}, nil
}

func workStateWord(task *core.Record) string {
	switch {
	case itemTerminal(task.GetString("state")):
		return task.GetString("state")
	case itemDataBool(task, "paused"):
		return "paused"
	}
	return "running"
}

// workDetail is the task as its Agent sees it, with the version each worker has
// (1 is the goal, and each correction makes the next one) and its runs.
func workDetail(app core.App, task *core.Record, viewer string, now time.Time) (map[string]any, error) {
	out, err := workShown(app, task, viewer, now)
	if err != nil {
		return nil, err
	}
	runs, err := workRuns(app, "json_extract(items.data, '$.work') = {:t}", dbx.Params{"t": task.Id})
	if err != nil {
		return nil, err
	}
	corrections, _ := out["corrections"].([]map[string]any)
	out["version"] = len(corrections) + 1
	workers, _ := out["workers"].([]map[string]any)
	for _, w := range workers {
		list, version := []map[string]any{}, 0
		for _, r := range runs {
			if itemDataString(r, "task") != w["id"] {
				continue
			}
			list = append(list, map[string]any{"run": itemDataString(r, "run"), "model": itemDataString(r, "model"), "cost_usd": workFloat(r, "cost"), "live": !itemTerminal(r.GetString("state"))})
			version = 1
		}
		for _, key := range []string{"received_correction", "finished_at_correction"} {
			if c, ok := w[key].(int); ok && version > 0 {
				version = max(version, c+1)
			}
		}
		w["run_list"], w["version"] = list, version
	}
	return out, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
