package megamind

import (
	"bytes"
	"cmp"
	_ "embed"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

//go:embed teams_page.html
var teamsPageHTML string

var teamsPage = template.Must(template.New("teams").Parse(teamsPageHTML))

func teamsPageRoute(e *core.RequestEvent) error {
	if !Secure(e.Request) {
		return omniError(e, "forbidden")
	}
	user, f := omniBrowserUser(e)
	if f != nil && f.Code == "unauthenticated" && e.Request.Method == http.MethodGet {
		return e.Redirect(http.StatusSeeOther, "/login?next="+url.QueryEscape(e.Request.URL.RequestURI()))
	}
	if f != nil {
		return omniWriteError(e, f)
	}
	status := http.StatusOK
	var form url.Values
	if e.Request.Method == http.MethodPost {
		var ok bool
		if form, ok = teamsPageForm(e); !ok {
			return omniError(e, "invalid_request")
		}
		err := teamsPageWrite(e, user, form)
		if err == nil {
			return e.Redirect(http.StatusSeeOther, e.Request.URL.Path)
		}
		f = omniFail("upstream_unavailable")
		_ = errors.As(err, &f)
		if f.Code == "unauthenticated" || f.Code == "not_a_member" {
			return omniWriteError(e, f)
		}
		status = f.Status()
	}
	view, err := teamsPageView(e.App, user, form)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	if q := e.Request.URL.Query(); q.Has("key") && e.Request.Method == http.MethodGet {
		if device, miss := approvalKeyDevice(e.App, user, q.Get("device"), q.Get("key")); miss != nil {
			f = miss
		} else {
			view.Trust = &pageTrust{Device: device.Id, Label: device.GetString("label"), Key: q.Get("key"), Code: approvalKeyCode(q.Get("key"))}
		}
	}
	if f != nil {
		view.Error = f.Message
		if f.Expected != "" {
			view.Error = "Check " + strings.ReplaceAll(f.Field, "_", " ") + ": " + f.Expected + "."
		}
	}
	var out bytes.Buffer
	if err := teamsPage.Execute(&out, view); err != nil {
		return err
	}
	e.Response.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	return e.HTML(status, out.String())
}

// Like omniOAuthForm, but a job, schedule and memory can span lines. A single
// newline can arrive as six bytes (%0D%0A). Keep the OAuth limits for single lines.
func teamsPageForm(e *core.RequestEvent) (url.Values, bool) {
	if !omniOAuthMedia(e, "application/x-www-form-urlencoded") {
		return nil, false
	}
	e.Request.Body = http.MaxBytesReader(e.Response, e.Request.Body, 100<<10)
	if e.Request.ParseForm() != nil {
		return nil, false
	}
	form := e.Request.PostForm
	for key, values := range form {
		if len(values) != 1 {
			return nil, false
		}
		v := values[0]
		switch key {
		case "job", "memory", "schedule_text", "body":
			if !utf8.ValidString(v) || !omniNoNUL(v) {
				return nil, false
			}
			values[0] = strings.ReplaceAll(v, "\r\n", "\n")
		default:
			if len(v) > 2048 || !omniOAuthVisible(v) {
				return nil, false
			}
		}
	}
	return form, true
}

func teamsPageWrite(e *core.RequestEvent, user *core.Record, form url.Values) error {
	return e.App.RunInTransaction(func(tx core.App) error {
		if f := checkBrowserWrite(e, tx, user); f != nil {
			return f
		}
		action, name := form.Get("action"), form.Get("name")
		if action != "message" && action != "cancel" && action != "approve" && action != "decline" && action != "trust" && action != "hive_stop" && !memberIsOwner(tx, user) {
			return omniFail("forbidden")
		}
		now := time.Now()
		var f *omniFailure
		switch action {
		case "save":
			f = teamsPageSave(tx, user, form, now)
		case "hive":
			look, err := hiveFormLook(tx, form)
			if err != nil {
				return err
			}
			f = hiveSave(tx, user, hiveSettings{Device: form.Get("device"), Model: form.Get("model"), Reviewer: form.Get("reviewer"), LookMinutes: look}, now)
		case "hive_stop":
			if !boardWriter(tx, user.Id) {
				return omniFail("forbidden")
			}
			return hiveStop(tx, now)
		case "rule_remove":
			return landRuleRemove(tx, form.Get("project"), now)
		case "stop":
			_, err := teamsStop(tx, now)
			return err
		case "remove":
			if !teamName.MatchString(name) {
				return omniFail("invalid_request")
			}
			if t, err := teamFind(tx, name); err != nil {
				return err
			} else if t == nil || !teamSeenBy(tx, t, user) {
				return omniLookupMiss(tx, "team", name)
			}
			return teamRemove(tx, name, now)
		case "approve", "decline":
			f = approvalDecide(tx, user, form.Get("id"), form.Get("digest"), action == "approve", now)
		case "trust":
			f = approvalKeyTrust(tx, user, form.Get("device"), form.Get("key"), now)
		case "message":
			if !boardWriter(tx, user.Id) {
				return omniFail("forbidden")
			}
			if name == "" {
				return omniFail("invalid_request")
			}
			_, _, _, f = boardSubmit(tx, boardAuthor{user: user}, boardInput{Body: form.Get("body"), Ask: true, team: name}, nil)
		case "cancel":
			r, miss := boardFind(tx, form.Get("id"), user.Id)
			if miss != nil {
				return miss
			}
			if !isTeamTask(r) {
				return omniFail("invalid_request")
			}
			f = boardPersonUpdate(tx, r, stateCancelled, "", user, nil)
		default:
			return omniFail("invalid_request")
		}
		if f != nil {
			return f
		}
		return nil
	})
}

func teamsPageSave(tx core.App, user *core.Record, form url.Values, now time.Time) *omniFailure {
	t := teamFromForm(form)
	// A second submission of the example must not replace an existing team.
	if form.Has("new") {
		old, err := teamFind(tx, t.Name)
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		if old != nil {
			return boardInvalid("name", "a name not already in use")
		}
	} else {
		// An old form still holds the memory of the project the team left, or of a
		// team that is gone.
		if old, err := teamFind(tx, t.Name); err != nil {
			return omniFail("upstream_unavailable")
		} else if old == nil || !form.Has("was") || old.Project != form.Get("was") {
			return boardInvalid("project", "the one the team has now: open this page again, because the team changed since")
		}
	}
	if form.Has("limit_usd") {
		limit, err := strconv.ParseFloat(form.Get("limit_usd"), 64)
		if err != nil {
			return boardInvalid("daily limit", "US dollars a day, or 0 for no limit")
		}
		t.LimitUSD = limit
	}
	return teamSave(tx, user, t, now)
}

func teamFromForm(form url.Values) team {
	return team{
		Name: form.Get("name"), Job: form.Get("job"), Project: form.Get("project"), Device: form.Get("device"),
		Model: form.Get("model"), Reviewer: form.Get("reviewer"), Web: form.Has("web"),
		Schedule: form.Get("schedule"), ScheduleText: form.Get("schedule_text"), TZ: form.Get("tz"),
		Memory: form.Get("memory"), Enabled: form.Has("enabled"),
	}
}

type teamsPageData struct {
	Name, Slug, Account, Error string
	Owner, Writer, AnyOn       bool
	Trust                      *pageTrust
	Approvals                  []pageApproval
	Mine                       int // of them, for this person to decide
	Teams                      []pageTeam
	New                        teamEditor
	Hive                       pageHive
}

// pageHive is the hive, and what an owner chooses to turn it on.
type pageHive struct {
	There, On               bool // there: it was turned on once
	Computer, State         string
	Device, Model, Reviewer string
	LookMinutes             int
	Looks                   []int
	Computers               []teamComputer // of this owner, that can run it now
	Rules                   []landRule
}

// pageTrust is a computer that asks to approve with its own key.
type pageTrust struct{ Device, Label, Key, Code string }

type pageApproval struct {
	ID, Digest, Title, Why, Team, Project, Computer, WaitingFor string
	Command, Commit, Reviewed, Files, Diff                      string
	Act, Branch                                                 string // of the hive (hive_land.go)
	Cut, Web, Live, Outside, Shared                             bool
	Unseen                                                      bool // mm did not send the changes: that is not the same as none
}

// says is what a yes does, for an mm that only knows commands.
func (a pageApproval) says() string {
	what := map[string]string{actLand: "Put this commit on " + a.Branch, actRevert: "Take this commit back from " + a.Branch, actRule: "Check " + a.Project + " like this before each landing on " + a.Branch}[a.Act]
	if a.Act == actRule && !a.Live {
		what += ", and land there without asking"
	}
	if a.Outside {
		what += ". It began with something from outside the company"
	}
	return what + ".\nChecked with: " + cmp.Or(a.Command, "nothing")
}

type pageTeam struct {
	teamView
	Computer, Message string
	Tasks             []pageTeamTask
	Edit              teamEditor
}

type pageTeamTask struct {
	Title, State, Result string
	Cancel               string // its id, when this person gave it and it is not over
}

type teamEditor struct {
	team
	Limit                   string
	Was                     string // the project when the form was opened
	Editing, Open, Transfer bool
	Projects                []string
	Computers               []teamComputer
}

type teamComputer struct{ ID, Label string }

var teamStates = map[string]string{"working": "Working", "waiting": "Waiting", "asleep": "Asleep", "off": "Off", "limit": "Limit reached today"}

func teamsPageView(app core.App, user *core.Record, form url.Values) (*teamsPageData, error) {
	now := time.Now()
	teams, err := teamViews(app, user.Id, now)
	if err != nil {
		return nil, err
	}
	v := &teamsPageData{Name: Name(app), Slug: Tenant(app), Account: user.Email(), Owner: memberIsOwner(app, user), Writer: boardWriter(app, user.Id)}
	labels := map[string]string{}
	if v.Approvals, err = pageApprovals(app, user, v.Owner, labels); err != nil {
		return nil, err
	}
	for _, a := range v.Approvals {
		v.Mine += btoi(a.WaitingFor == "")
	}
	if v.Owner {
		if v.New, err = newTeamEditor(app, user, len(teams) == 0, labels, now); err != nil {
			return nil, err
		}
	}
	if v.Hive, err = newPageHive(app, user, v.New.Computers, form, now); err != nil {
		return nil, err
	}
	retry := form.Get("action") == "save" && form.Has("new") // an edit never becomes a new team
	for _, t := range teams {
		if t.hive() {
			v.AnyOn = v.AnyOn || t.Enabled
			v.Hive.State, v.Hive.Computer = teamStates[t.State], teamDeviceLabel(app, labels, t.Device)
			continue
		}
		v.AnyOn = v.AnyOn || t.Enabled
		row := pageTeam{teamView: t, Computer: teamDeviceLabel(app, labels, t.Device)}
		row.State = teamStates[t.State]
		if row.Tasks, err = pageTeamTasks(app, t.Name, user.Id); err != nil {
			return nil, err
		}
		row.Edit = teamEditor{team: t.team, Limit: strconv.FormatFloat(t.LimitUSD, 'f', -1, 64), Was: t.Project, Editing: true,
			Transfer: t.Owner != user.Id, Projects: v.New.Projects, Computers: v.New.Computers}
		if form.Get("name") == t.Name && !form.Has("new") {
			switch form.Get("action") {
			case "message":
				row.Message = form.Get("body")
			case "save":
				if form.Has("was") { // else nobody knows how old it is
					row.Edit.retry(form)
				}
			}
		}
		v.Teams = append(v.Teams, row)
	}
	if retry {
		v.New.retry(form)
	}
	return v, nil
}

func newPageHive(app core.App, user *core.Record, computers []teamComputer, form url.Values, now time.Time) (v pageHive, err error) {
	t, err := hiveFind(app)
	if err != nil {
		return v, err
	}
	v.Model, v.Reviewer, v.LookMinutes, v.Looks = hiveModel, hiveReviewer, hiveLookMinutes, hiveLooks
	if t != nil {
		v.There, v.On, v.Device, v.Model, v.Reviewer, v.LookMinutes = true, t.Enabled, t.Device, t.Model, t.Reviewer, t.LookMinutes
	}
	if form.Get("action") == "hive" {
		v.Device, v.Model, v.Reviewer = form.Get("device"), form.Get("model"), form.Get("reviewer")
		if v.LookMinutes, err = hiveFormLook(app, form); err != nil {
			return v, err
		}
	}
	for _, c := range computers {
		if hiveDesktop(app, user.Id, c.ID, now) != nil {
			v.Computers = append(v.Computers, c)
		}
	}
	var rules []landRule
	err = app.DB().NewQuery("SELECT * FROM land_rules ORDER BY project").All(&rules)
	for _, rule := range rules {
		if hiveSees(app, rule.Project) {
			v.Rules = append(v.Rules, rule)
		}
	}
	return v, err
}

// hiveFormLook is what the form says. One without it, opened before there was a
// choice, changes nothing.
func hiveFormLook(app core.App, form url.Values) (int, error) {
	if form.Has("look_minutes") {
		n, _ := strconv.Atoi(form.Get("look_minutes")) // 0 is no choice: hiveSave says so
		return n, nil
	}
	t, err := hiveFind(app)
	if err != nil || t == nil {
		return hiveLookMinutes, err
	}
	return t.LookMinutes, nil
}

func (ed *teamEditor) retry(form url.Values) {
	ed.team, ed.Limit, ed.Open = teamFromForm(form), form.Get("limit_usd"), true
	ed.Was = form.Get("was") // the rest of the form is as old as this
}

func newTeamEditor(app core.App, user *core.Record, first bool, labels map[string]string, now time.Time) (teamEditor, error) {
	ed := teamEditor{Limit: "10", team: team{Enabled: true, TZ: "UTC"}}
	if first {
		ed.Name = "lead"
		ed.Job = "You are who the company talks to. Understand what people want, give the work to the right team, check what comes back and report in plain words."
	} else {
		ed.Name = "fixers"
		ed.Job = "Keep the project in good shape. Reproduce each problem, make the smallest fix and test it. Explain what changed and what still needs attention."
		ed.Reviewer = "openai-codex/gpt-6.3-astra"
	}
	projects, err := app.FindRecordsByFilter("mm_projects", "", "key", 0, 0)
	if err != nil {
		return ed, err
	}
	for _, p := range projects {
		if omniRoomVisible(p, user.Id) {
			ed.Projects = append(ed.Projects, p.GetString("key"))
		}
	}
	devices, err := app.FindRecordsByFilter("mm_devices", "owner = {:owner} && source != 'oauth'", "label", 0, 0, dbx.Params{"owner": user.Id})
	if err != nil {
		return ed, err
	}
	for _, d := range devices {
		if omniDeviceStatus(d) != "active" {
			continue
		}
		label := d.GetString("label")
		desktop := directoryLatestDesktop(app, user.Id, d.Id, now)
		switch {
		case desktop == nil:
			label += " — not connected"
		case !slices.Contains(omniStringList(desktop, "desktop_features"), teamsFeature):
			label += " — update mm to run teams"
		case ed.Device == "":
			ed.Device = d.Id
		}
		labels[d.Id] = label
		ed.Computers = append(ed.Computers, teamComputer{d.Id, label})
	}
	if len(ed.Computers) == 1 {
		ed.Device = ed.Computers[0].ID
	}
	return ed, nil
}

// teamDeviceLabel is the name of a computer, looked up once a page.
func teamDeviceLabel(app core.App, labels map[string]string, id string) string {
	if _, ok := labels[id]; !ok {
		labels[id] = ""
		if d, err := app.FindRecordById("mm_devices", id); err == nil {
			labels[id] = d.GetString("label")
		}
	}
	return labels[id]
}

func pageTeamTasks(app core.App, name, user string) ([]pageTeamTask, error) {
	rows, err := teamItems(app, `items.id IN (SELECT id FROM items WHERE kind = 'ask' AND place = 'board'
 AND json_extract(data, '$.team') = {:team} AND `+boardSeesSQL("project", "viewer")+`
 ORDER BY created DESC, rowid DESC LIMIT 5)`, dbx.Params{"team": name, "viewer": user})
	if err != nil {
		return nil, err
	}
	var tasks []pageTeamTask
	for _, r := range slices.Backward(rows) {
		task := pageTeamTask{Title: boardTitle(r), State: teamState(r), Result: itemResult(r)}
		if r.GetString("from_person") == user && !itemTerminal(r.GetString("state")) {
			task.Cancel = r.Id
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func pageApprovals(app core.App, user *core.Record, owner bool, labels map[string]string) ([]pageApproval, error) {
	rows, err := teamItems(app, "items.place = 'approval' AND items.state = 'open' AND items.expires_at > {:now} AND "+boardSeesSQL("items.project", "viewer"), dbx.Params{"viewer": user.Id, "now": omniDate(time.Now())})
	if err != nil {
		return nil, err
	}
	var out []pageApproval
	for _, r := range rows {
		// The data can include a large diff. Decode it once for all the fields.
		data := itemData(r)
		a := pageApproval{Team: omniArgString(data, "team"), Title: r.GetString("title"), Project: r.GetString("project")}
		t, err := teamFind(app, a.Team)
		if err != nil {
			return nil, err
		}
		a.Shared = approvalShared(t, r)
		if id := r.GetString("from_person"); a.Shared && !owner {
			a.WaitingFor = "an owner of the company"
		} else if !a.Shared && (id != user.Id || !owner && !workerName.MatchString(a.Team)) {
			a.WaitingFor = "the team owner"
			if u, err := app.FindRecordById("users", id); err == nil {
				a.WaitingFor = omniOwnerName(u)
			}
		} else {
			a.ID, a.Why = r.Id, r.GetString("body")
			if a.Digest, a.Outside, err = approvalSeen(app, r); err != nil {
				return nil, err
			}
			a.Computer = teamDeviceLabel(app, labels, omniArgString(data, "device"))
			a.Command, a.Commit = omniArgString(data, "command"), omniArgString(data, "commit")
			a.Reviewed = approvalReviewed(app, r)
			a.Files, a.Diff = approvalShown(omniArgString(data, "files")), approvalShown(omniArgString(data, "diff"))
			a.Cut, _ = data["cut"].(bool)
			a.Act, a.Branch, a.Web, a.Live = actOf(r), omniArgString(data, "branch"), data["web"] == true, data["live"] == true
			if a.Act == "" {
				a.Branch = ""
			}
			a.Unseen = isLanding(r) && data["files"] == nil && data["diff"] == nil
		}
		out = append(out, a)
	}
	return out, nil
}
