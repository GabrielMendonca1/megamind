package megamind

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // a schedule is in the team's time zone, also in a bare container

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/cron"
)

// Teams (docs/design/teams.md): the settings of each, its address and its
// schedule. A message to a team is a task on the board with data.team; what
// happens to it is in teams_run.go.

// teamsFeature is announced by an mm that runs teams.
const teamsFeature = "teams_v1"

const (
	teamJobMax    = 4000
	teamMemoryMax = 8 << 10 // it goes whole into every prompt
	teamCatchUp   = 24 * time.Hour
)

type team struct {
	Name         string  `db:"name" json:"name"`
	Kind         string  `db:"kind" json:"kind,omitempty"` // "", or "hive" (hive.go)
	Job          string  `db:"job" json:"job"`
	Project      string  `db:"project" json:"project"`
	Owner        string  `db:"owner" json:"owner"`
	Device       string  `db:"device" json:"device"`
	Model        string  `db:"model" json:"model"`
	Reviewer     string  `db:"reviewer" json:"reviewer"`
	LimitUSD     float64 `db:"limit_usd" json:"limit_usd"`
	Web          bool    `db:"web" json:"web"`
	Schedule     string  `db:"schedule" json:"schedule"`
	ScheduleText string  `db:"schedule_text" json:"schedule_text"`
	TZ           string  `db:"tz" json:"tz"`
	Memory       string  `db:"memory" json:"-"`
	Enabled      bool    `db:"enabled" json:"enabled"`
	LookMinutes  int     `db:"look_minutes" json:"look_minutes,omitempty"` // of the hive
	FiredAt      string  `db:"fired_at" json:"-"`
	Created      string  `db:"created" json:"-"`
	Updated      string  `db:"updated" json:"-"`

	// Of a worker (workers.go), which has no row: its task and what it may do.
	task   *core.Record
	access string
}

// called is its name in what people read.
func (t *team) called() string {
	if t.task != nil {
		return "The worker"
	}
	return "@" + t.Name
}

func teamsAll(app core.App) (out []team, err error) {
	err = app.DB().NewQuery("SELECT * FROM teams ORDER BY created, name").All(&out)
	return out, err
}

// teamsSeen are the teams without a private project and those of viewer's.
func teamsSeen(app core.App, viewer string) (out []team, err error) {
	teams, err := teamsAll(app)
	for _, t := range teams {
		owner, ownerErr := boardPrivateOwner(app, t.Project)
		if ownerErr != nil {
			return nil, ownerErr
		}
		if owner == "" || owner == viewer {
			out = append(out, t)
		}
	}
	return out, err
}

// teamFind is the team of that name, or nil.
func teamFind(app core.App, name string) (*team, error) {
	var t team
	err := app.DB().NewQuery("SELECT * FROM teams WHERE name = {:n}").Bind(dbx.Params{"n": name}).One(&t)
	if errors.Is(err, sql.ErrNoRows) {
		if workerName.MatchString(name) {
			return workerFind(app, name)
		}
		return nil, nil
	}
	return &t, err
}

// teamAddress is the team an address names, or "".
func teamAddress(app core.App, to string) string {
	name, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(to)), "@")
	if !ok {
		return ""
	}
	if t, err := teamFind(app, name); err != nil || t == nil || t.task != nil { // nobody writes to a worker by name
		return ""
	}
	return name
}

var (
	teamName  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	teamModel = regexp.MustCompile(`^[A-Za-z0-9][\w.-]{0,63}/[A-Za-z0-9][\w.:/-]{0,127}$`)
)

// teamHandleTaken: a person already answers to @name.
func teamHandleTaken(app core.App, name string) bool {
	users := omniChatDirectoryUsers(app)
	return slices.ContainsFunc(users, func(u *core.Record) bool {
		return omniChatExplicitHandle(u) == name || omniChatDerivedHandle(app, u) == name
	})
}

// teamSeenBy: a team of somebody's private project is theirs alone, also to change.
func teamSeenBy(app core.App, t *team, user *core.Record) bool {
	owner, err := boardPrivateOwner(app, t.Project)
	return err == nil && (owner == "" || owner == user.Id)
}

// teamSave writes the settings of a team. user, an owner of the company who is
// signed in with a browser, becomes who runs it: a team works on that person's
// own computer and AI account, so nobody can point one at somebody else's.
func teamSave(tx core.App, user *core.Record, t team, now time.Time) *omniFailure {
	invalid := func(field, expected string) *omniFailure { return boardInvalid(field, expected) }
	t.Job, t.ScheduleText = strings.TrimSpace(t.Job), strings.TrimSpace(t.ScheduleText)
	switch {
	case t.Name == hiveKind:
		return invalid("name", "another name: this one is the hive's")
	case !teamName.MatchString(t.Name) || t.Name == Tenant(tx) || t.Name == boardPlace || t.Name == approvalPlace || teamHandleTaken(tx, t.Name):
		return invalid("name", "a name nobody else has: small letters, numbers and -")
	case t.Job == "" || len(t.Job) > teamJobMax || !omniNoNUL(t.Job):
		return invalid("job", fmt.Sprintf("what the team is for, up to %d characters", teamJobMax))
	case !teamModel.MatchString(t.Model):
		return invalid("model", "provider/model")
	case t.Reviewer != "" && (!teamModel.MatchString(t.Reviewer) || teamSameModel(t.Reviewer, t.Model)):
		return invalid("reviewer", "provider/model, another model than the team's")
	case math.IsNaN(t.LimitUSD) || t.LimitUSD < 0 || t.LimitUSD > 0 && t.LimitUSD < 2*teamMinUSD || t.LimitUSD > 100000:
		return invalid("limit_usd", "US dollars a day, 0.10 or more, or 0 for no limit")
	case len(t.Memory) > teamMemoryMax || !omniNoNUL(t.Memory):
		return invalid("memory", fmt.Sprintf("up to %d characters", teamMemoryMax))
	case len(t.ScheduleText) > teamJobMax || !omniNoNUL(t.ScheduleText):
		return invalid("schedule_text", fmt.Sprintf("up to %d characters", teamJobMax))
	}
	if t.TZ == "" {
		t.TZ = "UTC"
	}
	if _, err := time.LoadLocation(t.TZ); err != nil || t.TZ == "Local" {
		return invalid("tz", "a time zone, for example America/Sao_Paulo")
	}
	if t.Schedule = strings.Join(strings.Fields(t.Schedule), " "); t.Schedule != "" {
		if _, err := cron.NewSchedule(t.Schedule); err != nil {
			return invalid("schedule", "minute hour day month weekday, for example 0 9 * * 1-5")
		}
		if t.ScheduleText == "" {
			return invalid("schedule_text", "what to do on the schedule")
		}
	}
	if t.Project != "" {
		if p, err := tx.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": t.Project}); err != nil || !omniRoomVisible(p, user.Id) {
			return invalid("project", "a project of this company")
		}
	}
	d, err := tx.FindRecordById("mm_devices", t.Device)
	if err != nil || d.GetString("owner") != user.Id || d.GetString("source") == "oauth" || omniDeviceStatus(d) != "active" {
		return invalid("device", "one of your own computers")
	}
	if f := omniSecretScan([]any{t.Job, t.Memory, t.ScheduleText}, nil); f != nil {
		return f
	}
	old, err := teamFind(tx, t.Name)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if old == nil && workerName.MatchString(t.Name) || old != nil && old.task != nil {
		return invalid("name", "a name that does not look like a worker's")
	}
	if old != nil {
		if !teamSeenBy(tx, old, user) {
			return invalid("name", "a name nobody else has: small letters, numbers and -")
		}
		if tasks, err := teamTasks(tx, t.Name); err != nil {
			return omniFail("upstream_unavailable")
		} else if len(tasks) > 0 && old.Project != t.Project {
			// They were given for the old project, and may be private to it.
			return invalid("project", "the same one until the team's open tasks end or are cancelled")
		}
		if owner, err := boardPrivateOwner(tx, old.Project); err != nil {
			return omniFail("upstream_unavailable")
		} else if owner != "" && old.Project != t.Project {
			t.Memory = "" // learned in a private project; the form may hold an older one
		}
	}
	fired := omniDate(now) // a new schedule starts now, never in the past
	if old != nil && old.Schedule == t.Schedule && old.TZ == t.TZ && old.Enabled {
		fired = old.FiredAt
	}
	_, err = tx.DB().NewQuery(`INSERT INTO teams (name, job, project, owner, device, model, reviewer, limit_usd, web, schedule, schedule_text, tz, memory, enabled, fired_at, created, updated)
 VALUES ({:name}, {:job}, {:project}, {:owner}, {:device}, {:model}, {:reviewer}, {:limit}, {:web}, {:schedule}, {:text}, {:tz}, {:memory}, {:enabled}, {:fired}, {:now}, {:now})
 ON CONFLICT (name) DO UPDATE SET job = excluded.job, project = excluded.project, owner = excluded.owner, device = excluded.device, model = excluded.model, reviewer = excluded.reviewer,
  limit_usd = excluded.limit_usd, web = excluded.web, schedule = excluded.schedule, schedule_text = excluded.schedule_text, tz = excluded.tz, memory = excluded.memory,
  enabled = excluded.enabled, fired_at = excluded.fired_at, updated = excluded.updated`).
		Bind(dbx.Params{"name": t.Name, "job": t.Job, "project": t.Project, "owner": user.Id, "device": t.Device, "model": t.Model, "reviewer": t.Reviewer, "limit": t.LimitUSD,
			"web": t.Web, "schedule": t.Schedule, "text": t.ScheduleText, "tz": t.TZ, "memory": t.Memory, "enabled": t.Enabled, "fired": fired, "now": omniDate(now)}).Execute()
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if !t.Enabled || old != nil && (old.Owner != user.Id || old.Device != t.Device || old.LimitUSD != t.LimitUSD || old.Web != t.Web || old.Project != t.Project) {
		// What runs now was started with the settings that just ended.
		if err := teamCancelRuns(tx, t.Name, now); err != nil {
			return omniFail("upstream_unavailable")
		}
	}
	return teamsStepped(tx, now)
}

// teamsStop turns every team off and ends what runs. Any member may: it is
// the safe direction. Only an owner turns one on again, in a browser or, the hive,
// with their fingerprint.
func teamsStop(tx core.App, now time.Time) (int, error) {
	done, err := tx.DB().NewQuery("UPDATE teams SET enabled = 0, updated = {:now} WHERE enabled = 1").Bind(dbx.Params{"now": omniDate(now)}).Execute()
	if err != nil {
		return 0, err
	}
	n, err := done.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := landingsStop(tx, now); err != nil {
		return 0, err
	}
	// What a person approved and no computer began does not begin any more.
	approved, err := teamItems(tx, "items.place = 'approval' AND items.state = 'accepted' AND COALESCE(json_extract(items.data, '$.act'), '') != 'branch'", dbx.Params{})
	if err != nil {
		return 0, err
	}
	for _, r := range approved {
		if err := approvalClose(tx, r, stateFailed, "It was approved but never ran: a person stopped all teams first.", now); err != nil {
			return 0, err
		}
	}
	paused, err := workersStop(tx, now)
	if err != nil {
		return 0, err
	}
	return int(n) + paused, teamCancelRuns(tx, "", now)
}

// teamRemove forgets a team; its open tasks end, for nobody will do them.
func teamRemove(tx core.App, name string, now time.Time) error {
	if err := teamCancelRuns(tx, name, now); err != nil {
		return err
	}
	tasks, err := teamTasks(tx, name)
	if err != nil {
		return err
	}
	if _, err := tx.DB().NewQuery("DELETE FROM teams WHERE name = {:n}").Bind(dbx.Params{"n": name}).Execute(); err != nil {
		return err
	}
	for _, task := range tasks {
		if err := teamEnd(tx, task, "", stateFailed, "The team @"+name+" was removed before it finished this.", now); err != nil {
			return err
		}
	}
	return nil
}

// teamDayStart is when the day of the team's limit began.
func teamDayStart(t *team, now time.Time) time.Time {
	zone, err := time.LoadLocation(t.TZ)
	if err != nil {
		zone = time.UTC
	}
	y, m, d := now.In(zone).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, zone)
}

// teamSpent is what the team's runs of today cost, as mm measured it. One that
// began yesterday and ended today counts whole on both days. It is asked only when the team has no live run, so every cost is known.
func teamSpent(app core.App, t *team, now time.Time) (usd float64, err error) {
	err = app.DB().NewQuery(`SELECT COALESCE(sum(COALESCE(json_extract(data, '$.cost'), 0)), 0) FROM items
 WHERE kind = 'ask' AND client_id LIKE 'open:%' AND json_extract(data, '$.team') = {:t} AND updated >= {:day}`).
		Bind(dbx.Params{"t": t.Name, "day": omniDate(teamDayStart(t, now))}).Row(&usd)
	return usd, err
}

// --- the schedule ---

// teamDue is the last minute after fired, up to now, on which the schedule
// of t falls. Minutes missed while the server was down become one.
func teamDue(t *team, now time.Time) (time.Time, bool) {
	s, err := cron.NewSchedule(t.Schedule)
	zone, zoneErr := time.LoadLocation(t.TZ)
	if err != nil || zoneErr != nil {
		return time.Time{}, false
	}
	fired, err := time.Parse("2006-01-02 15:04:05.000Z", t.FiredAt)
	if err != nil {
		return time.Time{}, false
	}
	if old := now.Add(-teamCatchUp); fired.Before(old) {
		fired = old
	}
	// By the clock on the wall: the hour that comes twice when clocks go back
	// does not fire twice.
	wall := func(at time.Time) string { return at.In(zone).Format("2006-01-02 15:04") }
	for at := now.Truncate(time.Minute); at.After(fired); at = at.Add(-time.Minute) {
		if wall(at) > wall(fired) && s.IsDue(cron.NewMoment(at.In(zone))) {
			return at, true
		}
	}
	return time.Time{}, false
}

// teamsSchedule posts the text of each schedule that is due.
func teamsSchedule(tx core.App, now time.Time) error {
	teams, err := teamsAll(tx)
	if err != nil {
		return err
	}
	for _, t := range teams {
		if at, due := teamDue(&t, now); due && t.Enabled && t.Schedule != "" {
			teamAlone(tx, t.Name, func() error { return teamFire(tx, &t, at, now) })
		}
	}
	return nil
}

func teamFire(tx core.App, t *team, at, now time.Time) error {
	if _, err := tx.DB().NewQuery("UPDATE teams SET fired_at = {:at} WHERE name = {:n}").Bind(dbx.Params{"at": omniDate(at), "n": t.Name}).Execute(); err != nil {
		return err
	}
	tasks, err := teamTasks(tx, t.Name)
	if err != nil {
		return err
	}
	waiting := false
	for _, task := range tasks {
		waiting = waiting || itemDataBool(task, "scheduled")
	}
	if waiting {
		return nil // the last one is not done: another would say the same
	}
	r, err := itemNew(tx, itemAsk)
	if err != nil {
		return err
	}
	r.Set("place", boardPlace)
	r.Set("project", t.Project)
	r.Set("title", omniMCPTitle(t.ScheduleText))
	r.Set("body", t.ScheduleText)
	r.Set("state", stateOpen)
	r.Set("updated", now)
	r.Set("expires_at", now.Add(boardTaskLife))
	r.Set("client_id", fmt.Sprintf("schedule:%s:%d", t.Name, at.Unix()))
	itemSetData(r, "team", t.Name, "scheduled", true)
	if err := tx.Save(r); err != nil {
		return err
	}
	boardMoved(tx, r, "")
	return nil
}

func teamsBind(app core.App) {
	every(app, "megamind-teams", "* * * * *", func() {
		if err := teamsMinute(app, time.Now()); err != nil {
			app.Logger().Warn("megamind teams failed", "error", err)
		}
	})
}

func teamsMinute(app core.App, now time.Time) error {
	return app.RunInTransaction(func(tx core.App) error {
		if err := teamsSchedule(tx, now); err != nil {
			return err
		}
		teamAlone(tx, "approvals", func() error { return approvalsSweep(tx, now) })
		teamAlone(tx, hiveKind, func() error { return hiveNotice(tx, now) })
		return teamsStep(tx, now)
	})
}
