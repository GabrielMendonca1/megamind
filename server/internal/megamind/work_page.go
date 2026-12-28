package megamind

import (
	"bytes"
	"cmp"
	_ "embed"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The work page draws what is already recorded: who works on which project, and
// for one task which worker has which version of it. It is read only and has no
// script; while something runs it asks to be loaded again.

//go:embed work_page.html
var workPageHTML string

var workPage = template.Must(template.New("work").Parse(workPageHTML))

const (
	workWindow  = 7 * 24 * time.Hour
	workWidth   = 1200
	workDotsMax = 400 // of one project
	workColors  = 8   // .c0 to .c7 in work.css
)

type workDot struct {
	X, Y, R float64
	Color   int
	Live    bool
	Title   string
}

type workNode struct {
	X, Y, R, LabelY, NoteY float64
	Name, Note             string
	Dots                   []workDot
}

type workBar struct {
	X, W, TextX float64
	Name, Note  string
	Color       int
}

type workLine struct {
	Path  string
	Color int
	Live  bool
}

type workRow struct {
	ID, Title, By, Project, State, Workers, Spent, At string
	Color                                             int
}

type workPageData struct {
	Name, Slug, Account string
	Height              float64
	Live                bool
	Bars                []workBar
	Projects            []workNode
	Lines               []workLine
	Tasks               []workRow
	Quiet               int
	Task                map[string]any // one task, when the address names it
	Version             int
	Center              workNode
	Workers             []workNode
}

func workPageRoute(e *core.RequestEvent) error {
	if !Secure(e.Request) {
		return omniError(e, "forbidden")
	}
	user, f := omniBrowserUser(e)
	if f != nil && f.Code == "unauthenticated" {
		return e.Redirect(http.StatusSeeOther, "/login?next="+url.QueryEscape(e.Request.URL.RequestURI()))
	}
	if f != nil {
		return omniWriteError(e, f)
	}
	now := time.Now()
	view := &workPageData{Name: Name(e.App), Slug: Tenant(e.App), Account: user.Email()}
	var err error
	if id := e.Request.URL.Query().Get("task"); id != "" {
		task, f := workFind(omniScope{app: e.App, user: user}, id)
		if f != nil {
			return omniWriteError(e, f)
		}
		err = workPageTask(e.App, view, task, user.Id, now)
	} else {
		err = workPageAll(e.App, view, user, now)
	}
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	var out bytes.Buffer
	if err := workPage.Execute(&out, view); err != nil {
		return err
	}
	if view.Live {
		e.Response.Header().Set("Refresh", "10")
	}
	e.Response.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	return e.HTML(http.StatusOK, out.String())
}

// workSpiral puts n dots around a middle, the first ones closest.
func workSpiral(i int, inner, step float64) (x, y float64) {
	r, a := inner+step*math.Sqrt(float64(i)), float64(i)*2.399963
	return r * math.Cos(a), r * math.Sin(a)
}

func workRound(v float64) float64 { return math.Round(v*10) / 10 }

func workPageAll(app core.App, v *workPageData, user *core.Record, now time.Time) error {
	seen := dbx.Params{"viewer": user.Id, "since": omniDate(now.Add(-workWindow))}
	runs, err := teamItems(app, "items.client_id LIKE 'open:%' AND json_extract(items.data, '$.run') IS NOT NULL AND items.project != '' AND items.created >= {:since} AND "+boardSeesSQL("items.project", "viewer"), seen)
	if err != nil {
		return err
	}
	tasks, err := teamItems(app, "+items.place = 'board' AND json_extract(items.data, '$.workers') = 1 AND items.updated >= {:since} AND "+boardSeesSQL("items.project", "viewer"), seen)
	if err != nil {
		return err
	}
	sessions, err := app.FindRecordsByFilter("mm_agents", "last_seen >= {:since}", "-last_seen", omniListLimit, 0, dbx.Params{"since": omniDate(now.Add(-omniRecentWindow))})
	if err != nil {
		return err
	}
	sessions, _ = omniShownSessions(sessions, user.Id, now)
	users, err := app.FindRecordsByFilter("users", "", "created", 0, 0)
	if err != nil {
		return err
	}
	projects, err := app.FindRecordsByFilter("mm_projects", "", "key", 0, 0)
	if err != nil {
		return err
	}

	type mark struct {
		person, title string
		live, session bool
	}
	marks, links := map[string][]mark{}, map[[2]string]bool{} // person and project: is something running
	add := func(project, person, title string, live, session bool) {
		marks[project] = append(marks[project], mark{person, title, live, session})
		links[[2]string{person, project}] = links[[2]string{person, project}] || live
	}
	for _, r := range runs {
		add(r.GetString("project"), r.GetString("from_person"), r.GetString("title"), !itemTerminal(r.GetString("state")), false)
	}
	visible := map[string]bool{}
	for _, p := range projects {
		visible[p.GetString("key")] = omniRoomVisible(p, user.Id)
	}
	for _, s := range sessions {
		project := s.GetString("project")
		if !visible[project] || s.GetBool("closed") || strings.HasPrefix(s.GetString("directory_spawn_target"), teamSessionTarget) {
			continue // a run is there already
		}
		add(project, s.GetString("owner"), "Session: "+s.GetString("label"), s.GetString("state") == "working", true)
	}

	color, count := map[string]int{}, map[string]int{}
	for l := range links {
		count[l[0]]++
	}
	var people []*core.Record
	for i, u := range users {
		color[u.Id] = i % workColors
		if count[u.Id] > 0 {
			people = append(people, u)
		}
	}
	at := map[string]float64{}
	for i, u := range people {
		w := (workWidth - 60 + 12) / float64(len(people))
		b := workBar{X: workRound(30 + float64(i)*w), W: workRound(w - 12), Name: omniOwnerName(u), Note: plural(count[u.Id], "project"), Color: color[u.Id]}
		b.TextX, at[u.Id] = b.X+b.W, b.X+b.W/2
		v.Bars = append(v.Bars, b)
	}

	keys := []string{}
	for _, p := range projects {
		if key := p.GetString("key"); len(marks[key]) > 0 {
			keys = append(keys, key)
		} else if visible[key] {
			v.Quiet++
		}
	}
	columns := min(4, max(1, len(keys)))
	y := 70.0
	for row := range slices.Chunk(keys, columns) {
		nodes, tallest := []workNode{}, 0.0
		for _, key := range row {
			list := marks[key]
			slices.SortStableFunc(list, func(a, b mark) int { return cmp.Compare(btoi(b.live), btoi(a.live)) })
			n := workNode{Name: key}
			live, open := 0, 0
			for i, m := range list {
				live, open = live+btoi(m.live), open+btoi(m.session)
				if i >= workDotsMax {
					continue
				}
				x, dy := workSpiral(i, 20, 8)
				d := workDot{X: x, Y: dy, R: 3, Color: color[m.person], Live: m.live, Title: m.title}
				if m.live {
					d.R = 5
				}
				n.Dots = append(n.Dots, d)
				n.R = max(n.R, math.Hypot(x, dy)+8)
			}
			n.R = max(n.R, 34)
			n.Note = plural(len(list)-open, "run")
			if open > 0 {
				n.Note += " · " + plural(open, "session")
			}
			if live > 0 {
				n.Note = fmt.Sprintf("%d working · %s", live, n.Note)
			}
			nodes, tallest = append(nodes, n), max(tallest, n.R)
		}
		y += 90 + tallest
		for i := range nodes {
			n := &nodes[i]
			n.X = workRound(workWidth * (float64(i) + .5) / float64(len(nodes)))
			n.Y, n.R = workRound(y), workRound(n.R)
			n.LabelY, n.NoteY = n.Y+n.R+20, n.Y+n.R+38
			workPlace(n)
			for _, u := range people {
				live, ok := links[[2]string{u.Id, n.Name}]
				if !ok {
					continue
				}
				x, mid := at[u.Id], (42+n.Y)/2
				v.Lines = append(v.Lines, workLine{fmt.Sprintf("M%.1f 42C%.1f %.1f %.1f %.1f %.1f %.1f", x, x, mid, n.X, mid, n.X, n.Y-14), color[u.Id], live})
				v.Live = v.Live || live
			}
		}
		v.Projects = append(v.Projects, nodes...)
		y += tallest + 50
	}
	v.Height = max(y, 220)

	names := map[string]string{}
	for _, u := range users {
		names[u.Id] = omniOwnerName(u)
	}
	for _, task := range slices.Backward(tasks) {
		workers, err := workersOf(app, task.Id, false)
		if err != nil {
			return err
		}
		mine := []*core.Record{}
		for _, r := range runs {
			if itemDataString(r, "work") == task.Id {
				mine = append(mine, r)
			}
		}
		spent, _ := workSpent(mine, now)
		person := task.GetString("from_person")
		v.Tasks = append(v.Tasks, workRow{ID: task.Id, Title: boardTitle(task), By: names[person], Color: color[person], Project: task.GetString("project"), State: workStateWord(task),
			Workers: plural(len(workers), "worker"), Spent: fmt.Sprintf("$%.2f", spent), At: omniV8Ago(task.GetDateTime("updated").Time(), now)})
	}
	return nil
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

// workPlace moves the dots of a node from its own middle to the drawing's.
func workPlace(n *workNode) {
	for i := range n.Dots {
		n.Dots[i].X, n.Dots[i].Y = workRound(n.X+n.Dots[i].X), workRound(n.Y+n.Dots[i].Y)
	}
}

// workPageTask draws one task: the version it is at in the middle, its workers
// around it, and a line to each that has this version.
func workPageTask(app core.App, v *workPageData, task *core.Record, viewer string, now time.Time) error {
	shown, err := workShown(app, task, viewer, now)
	if err != nil {
		return err
	}
	runs, err := workRuns(app, "json_extract(items.data, '$.work') = {:t}", dbx.Params{"t": task.Id})
	if err != nil {
		return err
	}
	v.Task, v.Live = shown, workStateWord(task) == "running"
	corrections, _ := shown["corrections"].([]map[string]any)
	v.Version = len(corrections) + 1
	workers, _ := shown["workers"].([]map[string]any)
	v.Height = 460
	if len(workers) > 6 {
		v.Height = 620
	}
	v.Center = workNode{X: workWidth / 2, Y: v.Height / 2, R: 34}
	v.Center.LabelY = v.Center.Y + 56
	for i, w := range workers {
		id, _ := w["id"].(string)
		angle := 2*math.Pi*(float64(i)+.5)/float64(len(workers)) - math.Pi/2
		n := workNode{X: workRound(v.Center.X + 430*math.Cos(angle)), Y: workRound(v.Center.Y - 14 + (v.Height/2-95)*math.Sin(angle)), R: 30, Name: omniTruncateRunes(w["title"].(string), 44)}
		last, own := 0, 0 // the version its newest run has, or it finished at
		for _, r := range runs {
			if itemDataString(r, "task") != id {
				continue
			}
			live := !itemTerminal(r.GetString("state"))
			x, y := workSpiral(own, 0, 9)
			own++
			n.Dots = append(n.Dots, workDot{X: x, Y: y, R: 5, Color: btoi(itemDataString(r, "run") == runReview), Live: live, Title: fmt.Sprintf("%s · %s · $%.2f", itemDataString(r, "run"), itemDataString(r, "model"), workFloat(r, "cost"))})
			last = 1
			for _, key := range []string{"received_correction", "finished_at_correction"} {
				if c, ok := w[key].(int); ok {
					last = max(last, c+1)
				}
			}
		}
		n.LabelY, n.NoteY = n.Y+n.R+18, n.Y+n.R+36
		n.Note = fmt.Sprint(w["state"])
		if last > 0 {
			n.Note += fmt.Sprintf(" · has v%d", last)
		}
		workPlace(&n)
		v.Workers = append(v.Workers, n)
		v.Lines = append(v.Lines, workLine{Path: fmt.Sprintf("M%.1f %.1fL%.1f %.1f", v.Center.X, v.Center.Y, n.X, n.Y), Live: last == v.Version})
	}
	return nil
}

func plural(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
