package megamind

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/henrygd/beszel/internal/redact"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The runs of a team. A run is one Agent session: the ask of an open command
// (client_id open:<command>, session_results.go), with data.team and data.task.
// teamsStep looks only at what is stored and starts the run that is missing, so
// a restart, a message and the minute sweep are all the same call. mm says how
// each run ended (teamRunReport); teamAfter decides what that means for the task.

const (
	runWork   = "work"
	runReview = "review"

	teamTriesMax    = 3    // stops in a row without a report
	teamRoundsMax   = 3    // refusals of the reviewer
	teamRunsMax     = 40   // of one task, whatever happens
	teamDepthMax    = 4    // a task given for a task given for a task…
	teamChildrenMax = 20   // open tasks one task may wait for
	teamMinUSD      = 0.05 // less than this buys no useful session
	teamPromptMax   = 14 << 10
	teamArgsMax     = 32<<10 - 256    // the field takes 32 KB of JSON
	teamClosing     = 2 * time.Minute // for mm to close a cancelled run and say its cost
	teamResultMax   = 8 << 10         // as any answer
)

var gitCommit = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// How a run ended, besides the words of session_results.go.
const (
	endedLimit   = "limit"
	endedTimeout = "timeout"
)

func teamOf(r *core.Record) string { return itemDataString(r, "team") }

func isTeamRun(r *core.Record) bool { return isSessionTask(r) && teamOf(r) != "" }

func isTeamTask(r *core.Record) bool { return r.GetString("place") == boardPlace && teamOf(r) != "" }

// teamSessionTarget marks the presence of a team's session: nothing meant for
// the person whose computer it uses may land there (omniPersonLive).
const teamSessionTarget = "team:"

func isTeamSession(agent *core.Record) bool {
	return agent != nil && strings.HasPrefix(agent.GetString("directory_spawn_target"), teamSessionTarget)
}

// teamRunOf is the run a session is, or nil. The server knows it from the
// command mm started; a session never says it about itself.
func teamRunOf(app core.App, session string) (*core.Record, error) {
	if session == "" {
		return nil, nil
	}
	rows, err := app.FindRecordsByFilter(omniItems, "to_session = {:s} && kind = 'ask' && client_id ~ {:open}", "-created", 0, 0, dbx.Params{"s": session, "open": sessionTaskPrefix + "%"})
	for _, r := range rows {
		if isTeamRun(r) {
			return r, nil
		}
	}
	return nil, err
}

func teamItems(app core.App, where string, p dbx.Params) (out []*core.Record, err error) {
	err = app.RecordQuery(omniItems).Where(dbx.NewExp("items.kind = 'ask' AND "+where, p)).OrderBy("items.created", "items.rowid").All(&out)
	return out, err
}

// teamTasks are the unfinished tasks of a team.
func teamTasks(app core.App, name string) ([]*core.Record, error) {
	return teamItems(app, "items.state IN ('open','accepted','in_progress') AND +items.place = 'board' AND json_extract(items.data, '$.team') = {:t}", dbx.Params{"t": name})
}

// teamLiveRuns are the runs that have not ended, of one team or of all ("").
func teamLiveRuns(app core.App, name string) ([]*core.Record, error) {
	return teamItems(app, "items.state IN ('open','in_progress') AND items.client_id LIKE 'open:%' AND COALESCE(json_extract(items.data, '$.team'), '') != '' AND ({:t} = '' OR json_extract(items.data, '$.team') = {:t})", dbx.Params{"t": name})
}

// teamChildren are the tasks and approvals a task asked for.
func teamChildren(app core.App, task string, open bool) ([]*core.Record, error) {
	where := "json_extract(items.data, '$.parent') = {:id}"
	if open {
		where = "items.state IN ('open','accepted','in_progress') AND " + where
	}
	return teamItems(app, "items.place IN ('board','approval') AND "+where, dbx.Params{"id": task})
}

// teamsStep starts every run that is missing.
func teamsStep(tx core.App, now time.Time) error {
	teams, err := teamsAll(tx)
	if err != nil {
		return err
	}
	hive := slices.ContainsFunc(teams, func(t team) bool { return t.hive() })
	if hive {
		teamAlone(tx, "landings", func() error { return landingsStep(tx, now) })
	}
	for i := range teams {
		teamAlone(tx, teams[i].Name, func() error { return teamStep(tx, &teams[i], now) })
	}
	if err := workersStep(tx, now); err != nil || !hive {
		return err
	}
	teamAlone(tx, "signals", func() error { return hiveSync(tx, now) })
	return nil
}

// teamAlone undoes and logs what fails for one team, so that it holds back
// neither the other teams nor whatever woke them.
func teamAlone(tx core.App, name string, do func() error) {
	exec := func(q string) error { _, err := tx.DB().NewQuery(q).Execute(); return err }
	err := exec("SAVEPOINT megamind_team")
	if err == nil {
		if err = do(); err != nil {
			err = errors.Join(err, exec("ROLLBACK TO megamind_team"))
		}
		err = errors.Join(err, exec("RELEASE megamind_team"))
	}
	if err != nil {
		tx.Logger().Warn("megamind team failed", "team", name, "error", err)
	}
}

func teamsStepped(tx core.App, now time.Time) *omniFailure {
	if err := teamsStep(tx, now); err != nil {
		tx.Logger().Warn("megamind teams failed", "error", err)
		return omniFail("upstream_unavailable")
	}
	return nil
}

func teamStep(tx core.App, t *team, now time.Time) error {
	if !t.Enabled || !boardWriter(tx, t.Owner) {
		return nil
	}
	if live, err := teamLiveRuns(tx, t.Name); err != nil || len(live) > 0 {
		return err
	}
	// Its mm still closes a run that was cancelled and has not said its cost.
	if closing, err := teamItems(tx, "items.state = 'cancelled' AND items.client_id LIKE 'open:%' AND json_extract(items.data, '$.team') = {:t} AND json_extract(items.data, '$.closing') > {:now}",
		dbx.Params{"t": t.Name, "now": omniDate(now)}); err != nil || len(closing) > 0 {
		return err
	}
	desktop := directoryLatestDesktop(tx, t.Owner, t.Device, now)
	if desktop == nil || !slices.Contains(omniStringList(desktop, "desktop_features"), teamsFeature) || t.hive() && hiveDesktop(tx, t.Owner, t.Device, now) == nil {
		return nil // the next sweep looks again
	}
	tasks, err := teamTasks(tx, t.Name)
	if err != nil {
		return err
	}
	if t.hive() { // what a person said, or something that ended, comes before what is new
		slices.SortStableFunc(tasks, func(a, b *core.Record) int {
			return btoi(itemDataBool(b, "nudged")) - btoi(itemDataBool(a, "nudged"))
		})
	}
	for _, task := range tasks {
		if itemDataString(task, "next_at") > omniDate(now) {
			continue
		}
		waiting, err := teamChildren(tx, task.Id, true)
		if err != nil {
			return err
		}
		if t.hive() {
			if skips, err := hiveSkips(tx, task, now); err != nil {
				return err
			} else if skips {
				continue
			}
		} else if len(waiting) > 0 && !itemDataBool(task, "nudged") {
			continue
		}
		spent, err := teamSpent(tx, t, now)
		if err != nil {
			return err
		}
		if t.LimitUSD > 0 && t.LimitUSD-spent < teamMinUSD {
			day := omniDate(teamDayStart(t, now))
			if itemDataString(task, "limit_day") == day {
				return nil
			}
			itemSetData(task, "limit_day", day)
			if err := tx.Save(task); err != nil {
				return err
			}
			return boardSystem(tx, task, fmt.Sprintf("@%s used its limit of $%.2f for today. It goes on tomorrow, or when the limit is raised.", t.Name, t.LimitUSD), now)
		}
		_, err = teamLaunch(tx, t, task, t.LimitUSD-spent, now)
		return err
	}
	return nil
}

// sessionsAtOnce is how many sessions of teams, workers and the hive one computer has.
const sessionsAtOnce = 8

// teamCrowded: the computer of t has no place for a session of it now. One that
// its mm still closes has its place. Where the hive is on, one is the hive's own.
func teamCrowded(tx core.App, t *team, now time.Time) (bool, error) {
	runs, err := teamItems(tx, "items.from_person = {:p} AND items.client_id LIKE 'open:%' AND COALESCE(json_extract(items.data, '$.team'), '') != '' AND COALESCE(json_extract(items.data, '$.device'), {:d}) = {:d} AND (items.state IN ('open','in_progress') OR json_extract(items.data, '$.closing') > {:now})",
		dbx.Params{"p": t.Owner, "d": t.Device, "now": omniDate(now)})
	if err != nil {
		return false, err
	}
	hive, err := hiveFind(tx)
	if err != nil || t.hive() || hive == nil || !hive.Enabled || hive.Device != t.Device {
		return len(runs) >= sessionsAtOnce, err
	}
	runs = slices.DeleteFunc(runs, func(r *core.Record) bool { return teamOf(r) == hiveKind })
	return len(runs) >= sessionsAtOnce-1, nil
}

// teamLaunch queues the command and its run, in one transaction. False when the
// computer has no place for it: the next end of a run, or sweep, looks again.
func teamLaunch(tx core.App, t *team, task *core.Record, left float64, now time.Time) (bool, error) {
	if full, err := teamCrowded(tx, t, now); err != nil || full {
		return false, err
	}
	kind, model := runWork, t.Model
	if itemDataBool(task, "review") && !itemDataBool(task, "nudged") { // what somebody wrote since is work first
		if kind, model = runReview, t.Reviewer; model == "" {
			// The reviewer was turned off meanwhile: the report stands as it is.
			return true, teamEnd(tx, task, "", stateDone, teamResult(tx, task, ""), now)
		}
	}
	runs := omniArgInt(itemData(task), "runs", 0)
	if runs >= teamRunsMax {
		return true, teamEnd(tx, task, "", stateFailed, fmt.Sprintf("%s worked on this in %d sessions and did not finish it.", t.called(), runs), now)
	}
	cmd, err := newRecord(tx, omniCommands)
	if err != nil {
		return false, err
	}
	cmd.Set("actor", t.Owner)
	cmd.Set("device", t.Device)
	cmd.Set("kind", "open")
	cmd.Set("status", "queued")
	cmd.Set("created", now)
	cmd.Set("available_at", now)
	cmd.Set("expires_at", now.Add(10*time.Minute))
	cmd.Id = core.GenerateDefaultRandomId()
	r, err := itemNew(tx, itemAsk)
	if err != nil {
		return false, err
	}
	r.Id = core.GenerateDefaultRandomId()
	commit := itemDataString(task, "commit")
	if commit == "" && t.task != nil {
		commit = itemDataString(t.task, "commit") // it goes on from what was accepted
		itemSetData(task, "base", commit)
	}
	args := map[string]any{"run": kind, "team": t.Name, "task": task.Id, "project": t.Project, "model": model, "web": t.Web, "commit": commit}
	if t.LimitUSD > 0 {
		args["budget_usd"] = left
	}
	if t.task != nil {
		args["worker"], args["access"], args["seq"] = true, t.access, workInt(t.task, "seq")
		if kind == runWork && isHive(t.task) {
			args["hive"] = true // mm offers it no request_approval
		}
	} else if kind == runWork {
		args["memory"] = t.Memory
	}
	if t.hive() {
		args["hive"] = true
		if args["projects"], err = hiveProjects(tx); err != nil {
			return false, err
		}
	}
	prompt := ""
	for room := teamPromptMax; ; room = room * 3 / 4 {
		if prompt, err = teamPrompt(tx, t, task, kind, r.Id, left, room); err != nil {
			return false, err
		}
		args["prompt"] = prompt
		if raw, err := json.Marshal(map[string]any{"team_run": args}); err != nil {
			return false, err
		} else if len(raw) <= teamArgsMax {
			break
		}
		if room < 1<<10 { // only a job or a memory full of characters that JSON writes six times longer
			return true, teamEnd(tx, task, "", stateFailed, "The job and the memory of "+t.called()+" are too long to give to a session. An owner can shorten them on the Teams page.", now)
		}
	}
	cmd.Set("args", map[string]any{"team_run": args})
	if err := tx.Save(cmd); err != nil {
		return false, err
	}
	r.Set("from_person", t.Owner)
	itemSetAddress(r, "device", t.Device, t.Owner)
	r.Set("title", omniTruncateRunes(t.called()+": "+boardTitle(task), 200))
	r.Set("project", t.Project)
	r.Set("state", stateOpen)
	r.Set("client_id", sessionTaskPrefix+cmd.Id)
	r.Set("expires_at", now.Add(sessionTaskHold))
	r.Set("updated", now)
	itemSetData(r, "team", t.Name, "task", task.Id, "run", kind, "model", model, "memory_was", t.Memory, "device", t.Device)
	if t.task != nil {
		itemSetData(r, "work", t.task.Id, "seen", workInt(t.task, "seq"), "share", left, "hive", itemDataString(t.task, "hive"))
		if asker := t.task.GetString("from_person"); asker != t.Owner {
			itemSetData(r, "asker", asker)
		}
	}
	r.Set("body", prompt)
	if err := tx.Save(r); err != nil {
		return false, err
	}
	if err := receiptRead(tx, r.Id, t.Owner, "", now); err != nil { // the command delivers it
		return false, err
	}
	was := boardState(task)
	task.Set("state", stateInProgress)
	task.Set("updated", now)
	itemSetData(task, "runs", runs+1, "nudged", nil, "review", kind == runReview, "next_at", nil, "taken_by", t.Owner, "taken_name", t.called(), "taken_label", t.called())
	if err := tx.Save(task); err != nil {
		return false, err
	}
	boardMoved(tx, task, was)
	return true, nil
}

// --- what a run is told ---

const teamRules = `How a session of a team works
- The folder you are in is your own copy of the project. Commit there; Megamind takes your commits out as a branch. A commit another team names can be read here by its id. Your shell reaches nothing else of this computer and has no logins.
- Work for another team: delegate_task to @name. Merging, deploying, publishing or writing to anyone outside: request_approval with the exact command. Then end your turn: this session closes and a new one starts when the answers are there. Waiting here costs money and finds nothing.
- What others in the company should know goes on the board: send_message to board. Read the board first, so nothing is said twice.
- ~/memory.md is the only thing the next session keeps. Before you finish, leave in it what cannot be found by looking (decisions and their reasons, traps, how to check the work) and cut what is no longer true. At most 8 KB.
- Finish with reply_request, id %s, status done or failed. The result is read by someone who did not follow the work: plain words, no names of internals, in three parts that start with "What changed:", "Proof:" (what you ran and what it printed) and "Needs:" (what you need from them, or nothing).`

const reviewRules = `You review work another model did. Take it as wrong until you have seen it hold. The folder you are in is a fresh copy at the commit of the report; nothing you change is kept.
Check: it does what the task asked, all of it; the proof holds when you run it yourself; no test, check or limit became weaker to get there; nothing in the report is untrue or left out; someone who did not follow the work understands the report.
You see the project and the thread, not the session that did the work, its home folder or what it did elsewhere. Refuse for what you found wrong. What you had no way to check is no reason to refuse: say in your result what it is, so that the reader knows nobody checked it.
Finish with reply_request, id %s. status done: it holds, and the result says in two or three sentences what you ran and saw. status failed: it does not hold, and the result lists what is wrong and how you know.`

// reviewAgain narrows every review after the first: one that finds something new
// each time never ends.
func reviewAgain(task *core.Record) string {
	text := itemDataString(task, "refused")
	if text == "" {
		return ""
	}
	since := "what changed since then"
	if commit := itemDataString(task, "refused_commit"); commit != "" {
		since = "what changed since commit " + commit + " (git diff)"
	}
	return "An earlier report was refused for what is below. Check that each point is right now, or that the report shows it was no fault, and check " + since + ". Refuse only for one of these points, for a fault that change brought, for a part of the task or a correction that is not done, or for a wrong result, lost data or an open door you can show. Name anything else you find in your result, and accept.\n\n" + omniV8Trunc(text, 3000)
}

// teamPrompt fits what grows with the work (the task, the report and the thread)
// into room. mm puts the memory before it, from the same command.
func teamPrompt(app core.App, t *team, task *core.Record, kind, run string, left float64, room int) (string, error) {
	if t.task != nil {
		return workerPrompt(app, t, task, kind, run, room)
	}
	var b strings.Builder
	section := func(name, text string) {
		if text = strings.TrimSpace(text); text != "" {
			fmt.Fprintf(&b, "<%s>\n%s\n</%s>\n\n", name, text, name)
		}
	}
	from := cmp.Or(itemDataString(task, "from_name"), "the schedule")
	if by := itemDataString(task, "by_team"); by != "" {
		from = "@" + by
	}
	about := fmt.Sprintf("From %s: %s\n\n%s", from, task.GetString("title"), task.GetString("body"))
	about = omniV8Trunc(about, min(6000, room/2))
	soFar, said, err := teamSoFar(app, task)
	if err != nil {
		return "", err
	}
	// The newest is at the end: the cut takes the oldest, but never what others wrote last.
	thread := func() string {
		if len(soFar) > room-b.Len() && len(said) > 0 {
			left, kept := min(2000, room/4), []string{}
			for _, s := range slices.Backward(said) {
				if len(s) > left && left < 200 {
					break
				}
				soFar = strings.Replace(soFar, s+"\n\n", "", 1)
				if len(s) > left { // a long one says what it wants first or last
					s = strings.ToValidUTF8(s[:left/2], "") + "\n[... read_board with post " + task.Id + "]\n" + strings.ToValidUTF8(s[len(s)-left/2:], "")
				}
				kept = append(kept, s)
				left -= len(s)
			}
			slices.Reverse(kept)
			section("written_in_the_thread", "What others wrote in the thread of this task last. It is part of the task.\n\n"+strings.Join(kept, "\n\n"))
		}
		if room := max(room-b.Len(), 500); len(soFar) > room {
			start := len(soFar) - room
			for !utf8.RuneStart(soFar[start]) {
				start++
			}
			soFar = "[older entries: read_board with post " + task.Id + "]\n" + soFar[start:]
		}
		return soFar
	}
	if kind == runReview {
		fmt.Fprintf(&b, reviewRules+"\n\n", run)
		section("task", about)
		section("refused_before", reviewAgain(task))
		section("report", omniV8Trunc(itemDataString(task, "report"), max(room/2, 500)))
		section("thread", thread()) // what people wrote since is part of the task
		return b.String(), nil
	}
	if t.hive() {
		mine, others, err := hiveAbout(app, task)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "You are the hive of %s. You work day and night, and people have the last word.\n\n", Name(app))
		section("rules", fmt.Sprintf(hiveRules, t.Model, t.Reviewer, hiveTries, run))
		section("task", omniV8Trunc(mine, room/2))
		section("also_open", omniV8Trunc(others, min(3000, room/4)))
		section("so_far", thread())
		return b.String(), nil
	}
	fmt.Fprintf(&b, "You are the team @%s of %s. A message woke you.\n\n", t.Name, Name(app))
	section("job", t.Job)
	owner, err := boardPrivateOwner(app, t.Project)
	if err != nil {
		return "", err
	}
	sight := teamSight{app: app, team: true}
	if owner != "" {
		sight.viewer, sight.private = owner, t.Project
	}
	others, err := teamsBrief(app, t.Name, sight)
	if err != nil {
		return "", err
	}
	section("teams", omniV8Trunc(strings.Join(others, "\n"), 3000))
	section("rules", fmt.Sprintf(teamRules, run))
	section("task", about)
	if t.LimitUSD > 0 {
		soFar += fmt.Sprintf("\nYou may spend $%.2f more today; Megamind closes the session there.", left)
	}
	section("so_far", thread())
	return b.String(), nil
}

// teamSight is what a session may read of the board, and the private project
// it works in. A team's session has its owner's credential but reads as the
// whole company does: what it writes goes to everybody. In a private project it
// sees that one too, and no other of its owner's; what it writes stays there.
type teamSight struct {
	app     core.App
	viewer  string // for the reads by person
	private string
	team    bool
	run     *core.Record // of the session, when it is a team's or a worker's
	hive    bool         // of the hive or a worker of it: hiveSees
	clean   bool         // and not shaped from outside: it does not read what was
}

func teamSees(app core.App, session, user string) (teamSight, error) {
	run, err := teamRunOf(app, session)
	if err != nil || run == nil {
		return teamSight{app: app, viewer: user}, err
	}
	clean, err := hiveClean(app, run)
	if err != nil {
		return teamSight{app: app}, err
	}
	hive := teamOf(run) == hiveKind || isHive(run)
	owner, err := boardPrivateOwner(app, run.GetString("project"))
	if err != nil || owner == "" || hive {
		return teamSight{app: app, team: true, run: run, hive: hive, clean: clean}, err
	}
	return teamSight{app: app, viewer: user, private: run.GetString("project"), team: true, run: run}, nil
}

func (t teamSight) sees(project string) bool {
	if t.hive {
		return hiveShows(t.app, project)
	}
	owner, err := boardPrivateOwner(t.app, project)
	return err == nil && (owner == "" || owner == t.viewer && (!t.team || project == t.private))
}

// teamsBrief is a line for each team that is on and seen, but the one named except.
func teamsBrief(app core.App, except string, sight teamSight) (out []string, err error) {
	teams, err := teamsAll(app)
	for _, t := range teams {
		if t.Enabled && t.Name != except && !t.hive() && sight.sees(t.Project) {
			out = append(out, fmt.Sprintf("@%s: %s", t.Name, omniV8Trunc(strings.Join(strings.Fields(t.Job), " "), 160)))
		}
	}
	return out, err
}

// teamSoFar is what happened to a task since it was given, and of that what
// others wrote in its thread.
func teamSoFar(app core.App, task *core.Record) (soFar string, said []string, err error) {
	type entry struct {
		at   time.Time
		text string
	}
	var entries []entry
	notes, err := app.FindRecordsByFilter(omniItems, "reply_to = {:id} && place = 'board' && kind = 'note'", "created", 0, 0, dbx.Params{"id": task.Id})
	if err != nil {
		return "", nil, err
	}
	v := newBoardView(app, "")
	for _, n := range notes {
		if teamOf(task) == hiveKind && !hiveShows(app, itemDataString(n, "about")) {
			continue
		}
		by := v.by(n)
		text := fmt.Sprintf("%v wrote: %s", by["name"], n.GetString("body"))
		entries = append(entries, entry{n.GetDateTime("created").Time(), text})
		if run, err := teamRunOf(app, n.GetString("from_session")); err != nil {
			return "", nil, err
		} else if by["id"] != "" && (run == nil || teamOf(run) != teamOf(task)) {
			said = append(said, text)
		}
	}
	children, err := teamChildren(app, task.Id, false)
	if err != nil {
		return "", nil, err
	}
	for _, c := range children {
		if teamOf(task) == hiveKind && !hiveShows(app, c.GetString("project")) {
			continue // hidden since
		}
		what := "the approval"
		if isWorkTask(c) {
			what = "workers"
		} else if isLanding(c) {
			what = "for the landing"
		} else if c.GetString("place") == boardPlace {
			what = "@" + teamOf(c)
		}
		text := fmt.Sprintf("You asked %s: %q (id %s). It is %s.", what, boardTitle(c), c.Id, teamState(c))
		if result := itemResult(c); result != "" {
			if r := []rune(result); len(r) > 3000 { // a command says how it ended last
				result = string(r[:1000]) + "\n[...]\n" + string(r[len(r)-2000:])
			}
			text += "\n" + result
		}
		entries = append(entries, entry{c.GetDateTime("updated").Time(), text})
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return a.at.Compare(b.at) })
	var out strings.Builder
	for _, e := range entries {
		out.WriteString(e.text + "\n\n")
	}
	if findings := itemDataString(task, "findings"); findings != "" {
		fmt.Fprintf(&out, "The reviewer did not accept your last report. Fix this, or show why it is wrong:\n%s\n\n", findings)
	}
	if last := itemDataString(task, "last"); last != "" {
		copied := " Your copy of the project is as it left it."
		if itemDataString(task, "access") == accessRead {
			copied = ""
		}
		fmt.Fprintf(&out, "Your last session did not finish this.%s %s\n", copied, last)
	}
	return out.String(), said, nil
}

// teamState is the state of something a team asked for, in words.
func teamState(r *core.Record) string {
	if r.GetString("place") != approvalPlace {
		return boardState(r)
	}
	if isLanding(r) { // it can begin without a person
		switch r.GetString("state") {
		case stateAccepted:
			return "going to begin"
		case stateInProgress:
			return "on its way"
		case stateDone:
			return "done"
		case stateFailed:
			return "failed"
		case stateCancelled:
			return "closed"
		}
	}
	switch r.GetString("state") {
	case stateOpen:
		return "waiting for a person"
	case stateAccepted:
		return "approved, not started yet"
	case stateInProgress:
		return "approved and running"
	case stateDone:
		return "approved and done"
	case stateFailed:
		return "approved, and it failed"
	}
	return "not approved"
}

// --- what mm says ---

// teamRunIn is POST /teams/runs/{id}: what the mm of the team's computer saw.
// Nothing in it is the word of the session, except text.
type teamRunIn struct {
	State   string  `json:"state"` // working or ended
	EndedBy string  `json:"ended_by"`
	Status  string  `json:"status"` // done or failed, of a report
	Text    string  `json:"text"`
	Cost    float64 `json:"cost"`
	Model   string  `json:"model"` // that answered, from the session's file
	Commit  string  `json:"commit"`
	Branch  string  `json:"branch"`
	Changed bool    `json:"changed"` // the commit is not the one it began with
	Memory  *string `json:"memory"`
	Seen    int     `json:"seen"`    // of a worker: the highest number of what everybody must know that it has
	Private bool    `json:"private"` // it opened a chat or an email (outside.go)
}

// teamRunFor is the run id, when device is the computer that has it.
func teamRunFor(tx core.App, id string, device *core.Record) (*core.Record, *omniFailure) {
	r, err := itemFindKind(tx, id, itemAsk)
	if err != nil || !isTeamRun(r) || r.GetString("from_person") != device.GetString("owner") {
		return nil, omniLookupMiss(tx, "request", id)
	}
	cmd, err := tx.FindRecordById(omniCommands, strings.TrimPrefix(r.GetString("client_id"), sessionTaskPrefix))
	if err != nil || cmd.GetString("device") != device.Id {
		return nil, omniLookupMiss(tx, "request", id)
	}
	return r, nil
}

// teamRunOver answers a report on a run that is over: it was cancelled, or this
// came twice. mm ends what still runs. What it cost until then still counts.
func teamRunOver(tx core.App, r *core.Record, in teamRunIn, now time.Time) (any, *omniFailure) {
	was, _ := itemData(r)["cost"].(float64)
	itemSetData(r, "cost", max(was, in.Cost))
	closed := in.State == "ended" && itemDataString(r, "closing") != ""
	if closed {
		itemSetData(r, "closing", nil)
		r.Set("updated", now) // it counts on the day it ended
	}
	if err := tx.Save(r); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if closed {
		if f := teamsStepped(tx, now); f != nil {
			return nil, f
		}
	}
	return nil, &omniFailure{Code: "conflict", Message: "This run already ended.", commit: true}
}

func teamRunReport(tx core.App, r *core.Record, in teamRunIn, now time.Time) *omniFailure {
	if in.Cost < 0 || in.Seen < 0 || len(in.Text) > teamResultMax || !omniNoNUL(in.Text) || in.Commit != "" && !gitCommit.MatchString(in.Commit) {
		return omniFail("invalid_request")
	}
	if itemDataString(r, "work") != "" {
		if f := workerReportCheck(tx, r, &in); f != nil {
			return f
		}
		itemSetData(r, "seen", in.Seen)
	}
	itemSetData(r, "cost", in.Cost)
	if in.Model != "" {
		itemSetData(r, "ran", in.Model)
	}
	if in.State == "working" {
		if err := tx.Save(r); err != nil {
			return omniFail("upstream_unavailable")
		}
		return nil
	}
	if in.State != "ended" || !slices.Contains([]string{endedReported, endedTurn, endedError, endedClosed, endedCrashed, endedNeverStarted, endedLimit, endedTimeout}, in.EndedBy) ||
		in.EndedBy == endedReported && (in.Status != stateDone && in.Status != stateFailed || strings.TrimSpace(in.Text) == "") {
		return omniFail("invalid_request")
	}
	if f := omniSecretScan(in.Text, nil); f != nil {
		in.Text = "[Withheld by Megamind: the text contains a credential.]"
	}
	state := stateFailed
	if in.EndedBy == endedReported {
		state = in.Status
	}
	r.Set("state", state)
	r.Set("result", redact.Text(in.Text))
	r.Set("updated", now)
	itemSetData(r, "ended_by", in.EndedBy, "commit", in.Commit, "branch", in.Branch, "changed", in.Changed)
	if err := tx.Save(r); err != nil {
		return omniFail("upstream_unavailable")
	}
	if err := teamAfter(tx, r, in.Memory, now); err != nil {
		tx.Logger().Warn("megamind team run failed", "run", r.Id, "error", err)
		return omniFail("upstream_unavailable")
	}
	return nil
}

// teamAfter decides what the end of a run means for its task, and starts what
// comes next.
func teamAfter(tx core.App, r *core.Record, memory *string, now time.Time) error {
	task, err := itemFindKind(tx, itemDataString(r, "task"), itemAsk)
	if err != nil {
		return err
	}
	kind := itemDataString(r, "run")
	if memory != nil && kind == runWork {
		if err := teamRemember(tx, r, task, *memory, now); err != nil {
			return err
		}
	}
	if itemTerminal(task.GetString("state")) {
		return teamsStep(tx, now)
	}
	t, err := teamFind(tx, teamOf(task))
	if err != nil || t == nil {
		return err
	}
	by, text, session := itemDataString(r, "ended_by"), cmp.Or(itemResult(r), itemDataString(r, "reason")), r.GetString("to_session")
	reported := by == endedReported
	if commit := itemDataString(r, "commit"); commit != "" && kind == runWork && (t.task == nil || itemDataString(r, "branch") != "" || itemDataString(task, "commit") != "" || commit == itemDataString(task, "base")) {
		branch := itemDataString(r, "branch")
		if branch == "" && commit == itemDataString(task, "commit") {
			branch = itemDataString(task, "branch") // nothing new, on the branch it is on
		}
		itemSetData(task, "commit", commit, "branch", branch)
	}
	stale, err := workerStale(tx, r)
	if err != nil {
		return err
	}
	if stale && reported {
		itemSetData(task, "nudged", true)
	} else if reported && t.task != nil {
		itemSetData(task, "rev", workInt(r, "seen"))
	}
	children, err := teamChildren(tx, task.Id, false)
	if err != nil {
		return err
	}
	asked := slices.ContainsFunc(children, func(c *core.Record) bool { return itemDataString(c, "run_id") == r.Id })
	decided := false
	if t.hive() {
		if decided, err = hiveAfter(tx, task, by, session, text, now); err != nil {
			return err
		}
	}
	switch {
	case decided:
	case reported && itemDataBool(task, "nudged"):
		// Neither this session nor the review saw what somebody wrote meanwhile.
		report, findings := text, ""
		if kind == runReview {
			report = itemDataString(task, "report")
			if r.GetString("state") != stateDone {
				findings = text
				if err := boardSystem(tx, task, "The reviewer did not accept the report:\n"+text, now); err != nil {
					return err
				}
			}
		}
		itemSetData(task, "tries", nil, "waits", nil, "findings", findings, "last",
			"The task changed after it began, so its report is not used yet. Read what others wrote, do what it changes, and report on all of it. The report was: "+omniV8Trunc(report, 1500))
	case reported:
		itemSetData(task, "tries", nil, "waits", nil, "last", nil, "findings", nil)
		done := r.GetString("state") == stateDone
		switch {
		case kind == runWork && !done:
			return teamEnd(tx, task, session, stateFailed, text, now)
		case kind == runWork && slices.ContainsFunc(children, func(c *core.Record) bool { return !itemTerminal(c.GetString("state")) }):
			// Its end would cancel them. It is woken when they are answered.
			itemSetData(task, "last", "It reported while something it had asked for was still open, so the report was not used: "+omniV8Trunc(text, 1500))
		case kind == runWork:
			itemSetData(task, "report_rev", workInt(r, "seen"), "report", text, "author", cmp.Or(itemDataString(r, "ran"), itemDataString(r, "model")))
			if t.Reviewer == "" {
				return teamEnd(tx, task, session, stateDone, teamResult(tx, task, ""), now)
			}
			itemSetData(task, "review", true)
		case done:
			reviewer := cmp.Or(itemDataString(r, "ran"), itemDataString(r, "model"))
			if teamSameModel(reviewer, itemDataString(task, "author")) {
				return teamEnd(tx, task, session, stateFailed, "The review ran on the same model as the work, so it does not count.\n\n"+itemDataString(task, "report"), now)
			}
			itemSetData(task, "reviewed_by", reviewer, "reviewed_commit", itemDataString(task, "commit"), "reviewed_at", omniDate(r.GetDateTime("created").Time())) // it does not know what was said after it was made
			return teamEnd(tx, task, session, stateDone, teamResult(tx, task, text), now)
		default:
			rounds := omniArgInt(itemData(task), "rounds", 0) + 1
			itemSetData(task, "review", nil, "rounds", rounds, "findings", text, "refused", text, "refused_commit", itemDataString(task, "commit"))
			if err := boardSystem(tx, task, "The reviewer did not accept the report:\n"+text, now); err != nil {
				return err
			}
			if rounds >= teamRoundsMax {
				return teamEnd(tx, task, session, stateFailed, fmt.Sprintf("The review refused this %d times. Its last findings:\n%s\n\nThe last report:\n%s", rounds, omniV8Trunc(text, 3000), itemDataString(task, "report")), now)
			}
		}
	case stale && by != endedError && by != endedNeverStarted:
		// No failure of the worker, and no review of a report on the old task.
		itemSetData(task, "review", nil, "last", "The task changed while it worked, and its session ended before a report on that.")
	case by == endedLimit && t.task != nil:
		itemSetData(task, "last", "It used its share of the budget.") // workersStep gives the next one what is left
	case by == endedLimit:
		itemSetData(task, "last", "It reached the daily limit.", "limit_day", omniDate(teamDayStart(t, now)))
		if err := boardSystem(tx, task, fmt.Sprintf("Megamind closed the session of @%s: it reached the daily limit of $%.2f. It goes on tomorrow, or when the limit is raised.", t.Name, t.LimitUSD), now); err != nil {
			return err
		}
	case by == endedTurn && asked && kind == runWork:
		itemSetData(task, "tries", nil, "waits", nil, "last", nil) // it waits for what it asked for
	default:
		tries := omniArgInt(itemData(task), "tries", 0) + 1
		last := teamEndedWords(by)
		if text != "" {
			last += " It said last: " + omniV8Trunc(text, 1500)
		}
		itemSetData(task, "last", last)
		if by == endedError {
			// No fault of the work: a model that is away, or a login that is used up.
			waits := omniArgInt(itemData(task), "waits", 0) + 1
			itemSetData(task, "waits", waits, "next_at", omniDate(now.Add(min(time.Minute<<min(waits, 6), time.Hour))))
			if waits >= workerAwayMax && t.task != nil { // its Agent can give the work to another model, Megamind cannot
				what := fmt.Sprintf("The AI model %s answers with errors, %d times now. Go on with another model: this one may be away, or its account used up.\nIt said: %s", itemDataString(r, "model"), waits, omniV8Trunc(text, 600))
				if commit := itemDataString(task, "commit"); commit != "" && kind == runReview {
					what += fmt.Sprintf("\n\nThe work itself is there and nobody reviewed it: commit %s. A new worker can read that commit by its id and take it over.\n\nIts report:\n%s", commit, itemDataString(task, "report"))
				}
				return teamEnd(tx, task, session, stateFailed, what, now)
			}
			if waits == teamTriesMax {
				if err := boardSystem(tx, task, fmt.Sprintf("The AI model of %s (%s) answers with errors. Megamind keeps trying, at most once an hour. An owner may check the model and its login on that computer.", t.called(), itemDataString(r, "model")), now); err != nil {
					return err
				}
			}
			break
		}
		itemSetData(task, "tries", tries)
		if tries >= teamTriesMax {
			return teamEnd(tx, task, session, stateFailed, fmt.Sprintf("%s stopped %d times without finishing this. %s", t.called(), tries, last), now)
		}
		if by != endedTurn && by != endedCrashed && by != endedClosed || tries > 1 {
			itemSetData(task, "next_at", omniDate(now.Add(time.Duration(tries)*time.Minute)))
		}
	}
	task.Set("updated", now)
	if err := tx.Save(task); err != nil {
		return err
	}
	boardChanged(tx, task)
	return teamsStep(tx, now)
}

func teamEndedWords(by string) string {
	switch by {
	case endedTurn:
		return "It ended its turn without a report."
	case endedError:
		return "Its AI model answered with an error."
	case endedNeverStarted:
		return "The session could not start."
	case endedTimeout:
		return "It ran for too long."
	}
	return "Its process ended."
}

// teamSameModel compares what is before a thinking level (provider/model:high),
// so the same model with another setting is not another reviewer.
func teamSameModel(a, b string) bool {
	cut := func(s string) string { s, _, _ = strings.Cut(strings.ToLower(s), ":"); return s }
	return cut(a) == cut(b)
}

// teamResult is the report with what Megamind itself saw, which no session wrote.
func teamResult(app core.App, task *core.Record, review string) string {
	var b strings.Builder
	b.WriteString(itemDataString(task, "report") + "\n\nSeen by Megamind:")
	facts := func(r *core.Record, who string) {
		if commit := itemDataString(r, "commit"); commit != "" && itemDataString(r, "branch") != "" {
			fmt.Fprintf(&b, "\n- %swork is on the branch %s, at commit %.12s.", who, itemDataString(r, "branch"), commit)
		}
		if by := itemDataString(r, "reviewed_by"); by != "" {
			fmt.Fprintf(&b, "\n- %sdone by %s, checked and accepted by %s.", who, itemDataString(r, "author"), by)
		}
	}
	facts(task, "")
	if children, err := teamChildren(app, task.Id, false); err == nil {
		for _, c := range children {
			if c.GetString("place") == approvalPlace {
				fmt.Fprintf(&b, "\n- %q: %s.", boardTitle(c), teamState(c))
				continue
			}
			fmt.Fprintf(&b, "\n- @%s, %q: %s.", teamOf(c), boardTitle(c), boardState(c))
			facts(c, "@"+teamOf(c)+": ")
		}
	}
	if itemDataString(task, "reviewed_by") == "" && isWorker(task) {
		b.WriteString("\n- No other model checked this.")
	} else if itemDataString(task, "reviewed_by") == "" {
		b.WriteString("\n- No other model checked this summary by @" + teamOf(task) + ".")
	}
	if review != "" {
		b.WriteString("\n\nThe review:\n" + omniV8Trunc(review, 1500))
	}
	return b.String()
}

// teamRemember saves the memory a session left. What an owner wrote on the page
// meanwhile wins.
func teamRemember(tx core.App, r, task *core.Record, memory string, now time.Time) error {
	memory = strings.TrimSpace(memory)
	t, err := teamFind(tx, teamOf(r))
	if err != nil || t == nil || memory == t.Memory {
		return err
	}
	why := ""
	switch {
	case isOutside(task):
		why = "this session read something from outside"
	case len(memory) > teamMemoryMax || !omniNoNUL(memory) || !utf8.ValidString(memory):
		why = "it is longer than 8 KB"
	case omniSecretScan(memory, nil) != nil:
		why = "it contains a credential"
	case t.Memory != itemDataString(r, "memory_was"):
		why = "a person changed it meanwhile"
	case memory == "" && t.Memory != "":
		why = "it was empty"
	}
	if why != "" {
		return boardSystem(tx, task, "The memory of @"+t.Name+" stays as it was: "+why+".", now)
	}
	_, err = tx.DB().NewQuery("UPDATE teams SET memory = {:m}, updated = {:now} WHERE name = {:n}").Bind(dbx.Params{"m": memory, "now": omniDate(now), "n": t.Name}).Execute()
	return err
}

// teamEnd ends a task once, for whoever gave it.
func teamEnd(tx core.App, task *core.Record, session, state, result string, now time.Time) error {
	if state == stateFailed {
		if waits, err := hiveWaits(tx, task, result, now); err != nil {
			return err
		} else if waits {
			return teamsStep(tx, now)
		}
	}
	if len(result) > teamResultMax {
		result = omniV8Trunc(result, teamResultMax-8)
	}
	owner := itemDataString(task, "taken_by")
	who := boardAuthor{user: core.NewRecord(core.NewBaseCollection("users"))}
	if u, err := tx.FindRecordById("users", owner); err == nil {
		who.user = u
	}
	if a, err := tx.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session}); err == nil && session != "" {
		who.agent = a
	}
	name := teamOf(task)
	if f := boardEnd(tx, task, who, state, result, now); f != nil {
		return f
	}
	called := "@" + name
	if isWorker(task) {
		called = "The worker"
	}
	itemSetData(task, "taken_name", called, "taken_label", called)
	if err := tx.Save(task); err != nil {
		return err
	}
	return teamEnded(tx, task, now)
}

// teamEnded follows any end of a team's task, also one by a person: what runs
// for it stops, what it asked for is cancelled, and who waits for it goes on.
func teamEnded(tx core.App, task *core.Record, now time.Time) error {
	runs, err := teamLiveRuns(tx, teamOf(task))
	if err != nil {
		return err
	}
	for _, r := range runs {
		if itemDataString(r, "task") == task.Id {
			if err := teamCancelRun(tx, r, now); err != nil {
				return err
			}
		}
	}
	children, err := teamChildren(tx, task.Id, true)
	if err != nil {
		return err
	}
	for _, c := range children {
		if c.GetString("place") == approvalPlace {
			// Also one a person approved: no computer began it, and nobody waits for it now.
			if s := c.GetString("state"); actOf(c) != actBranch && (s == stateOpen || s == stateAccepted || isLanding(c) && !itemTerminal(s) && itemDataString(c, "phase") != phasePushing) {
				if err := approvalClose(tx, c, stateCancelled, "The task that asked for it ended.", now); err != nil {
					return err
				}
			}
			continue
		}
		user, err := workPerson(tx, c.GetString("from_person"))
		if err != nil {
			return err
		}
		if f := boardEnd(tx, c, boardAuthor{user: user}, stateCancelled, "", now); f != nil {
			return f
		}
		if err := teamEnded(tx, c, now); err != nil {
			return err
		}
	}
	if isWorker(task) {
		if err := workerEnded(tx, task, now); err != nil {
			return err
		}
	}
	if isHive(task) && isWorkTask(task) && task.GetString("state") != stateDone {
		if _, err := approvalsClose(tx, "json_extract(items.data, '$.work') = {:t}", dbx.Params{"t": task.Id}, "The work was stopped before this landed.", now); err != nil {
			return err
		}
	}
	return teamsStep(tx, now)
}

// teamCancelRuns ends the live runs of a team, or of all (""). Their tasks stay.
func teamCancelRuns(tx core.App, name string, now time.Time) error {
	runs, err := teamLiveRuns(tx, name)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if err := teamCancelRun(tx, r, now); err != nil {
			return err
		}
	}
	return nil
}

// teamCancelRun ends a run here; its mm hears it at the next word it sends,
// and closes the session. A command nobody took yet is not given any more.
func teamCancelRun(tx core.App, r *core.Record, now time.Time) error {
	r.Set("state", stateCancelled)
	r.Set("updated", now)
	done, err := tx.DB().NewQuery("UPDATE mm_device_commands SET status = 'failed' WHERE id = {:id} AND status = 'queued'").
		Bind(dbx.Params{"id": strings.TrimPrefix(r.GetString("client_id"), sessionTaskPrefix)}).Execute()
	if err != nil {
		return err
	}
	if n, err := done.RowsAffected(); err != nil {
		return err
	} else if n == 0 { // a computer has it
		itemSetData(r, "closing", omniDate(now.Add(teamClosing)))
	}
	return tx.Save(r)
}

// --- messages to and from teams ---

// teamGive makes r, a new board task, one for the team name. A task a team gives
// is the child of the one it works on.
func teamGive(tx core.App, r *core.Record, name string, who boardAuthor) *omniFailure {
	t, err := teamFind(tx, name)
	if err != nil || t == nil {
		return omniFail("upstream_unavailable")
	}
	if t.task != nil {
		return omniLookupMiss(tx, "team", name) // it has one assignment
	}
	itemSetData(r, "team", name)
	r.Set("project", t.Project)
	run, err := teamRunOf(tx, who.session())
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	owner, err := boardPrivateOwner(tx, t.Project)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if owner != "" && (owner != who.user.Id || run != nil && run.GetString("project") != t.Project) { // out of a private one: boardSubmit
		return omniLookupMiss(tx, "team", name)
	}
	if run == nil { // to a team that is off it waits: boardSubmit says so
		if t.hive() && signalGiven(tx, r, time.Now()) != nil {
			return omniFail("upstream_unavailable")
		}
		return nil
	}
	if !t.Enabled {
		return &omniFailure{Code: "conflict", Message: "@" + name + " is off, so nobody would answer. Do it here, or report that an owner must turn it on."}
	}
	if t.hive() {
		return omniLookupMiss(tx, "team", name) // what other teams read is not a person's word
	}
	if teamOf(run) == name {
		return omniFailHint("invalid_request", "This is your own address. Do it in this session.")
	}
	parent, f := teamChild(tx, r, run)
	if f != nil {
		return f
	}
	depth := omniArgInt(itemData(parent), "depth", 0) + 1
	if depth > teamDepthMax {
		return omniFailHint("invalid_request", "This task was already passed on too many times. Do it here, or report what is missing.")
	}
	itemSetData(r, "depth", depth, "by_team", teamOf(run))
	return nil
}

// teamChild ties r to the task of the run that asks for it.
func teamChild(tx core.App, r, run *core.Record) (*core.Record, *omniFailure) {
	task, err := itemFindKind(tx, itemDataString(run, "task"), itemAsk)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if itemTerminal(run.GetString("state")) || itemTerminal(task.GetString("state")) || itemDataString(run, "run") != runWork {
		return nil, &omniFailure{Code: "conflict", Message: "This session has no task any more."}
	}
	open, err := teamChildren(tx, task.Id, true)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if len(open) >= teamChildrenMax {
		return nil, omniFailHint("rate_limited", "Too much is open already. End your turn and go on when it is answered.")
	}
	itemSetData(r, "parent", task.Id, "run_id", run.Id)
	return task, nil
}

// teamNudge wakes a team that waits, because somebody wrote text in the thread.
func teamNudge(tx core.App, post *core.Record, who boardAuthor, text string, now time.Time) *omniFailure {
	if isWorker(post) && itemTerminal(post.GetString("state")) { // it does not read this any more: its task does
		if up, err := itemFindKind(tx, itemDataString(post, "parent"), itemAsk); err == nil {
			post = up
		}
	}
	if isWorkTask(post) && isHive(post) && !itemTerminal(post.GetString("state")) {
		if err := hiveCorrected(tx, post, fmt.Sprintf("%s wrote about the work %q (id %s):\n\n%s", who.name(), boardTitle(post), post.Id, text), now); err != nil {
			return omniFail("upstream_unavailable")
		}
		return teamsStepped(tx, now)
	}
	run, err := teamRunOf(tx, who.session())
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if !isTeamTask(post) || itemTerminal(post.GetString("state")) {
		if run == nil && hivePosted(tx, post, fmt.Sprintf("%s wrote on %q (id %s):\n\n%s", who.name(), boardTitle(post), post.Id, text), now) != nil {
			return omniFail("upstream_unavailable")
		}
		return nil
	}
	if run != nil && teamOf(run) == teamOf(post) {
		return nil // its own words
	}
	fresh, err := itemFindKind(tx, post.Id, itemAsk)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	itemSetData(fresh, "nudged", true)
	if err := tx.Save(fresh); err != nil {
		return omniFail("upstream_unavailable")
	}
	return teamsStepped(tx, now)
}

// teamTaskFailure: only its team does a team's task.
func teamTaskFailure(r *core.Record) *omniFailure {
	return &omniFailure{Code: "forbidden", Message: "This task is for the team @" + teamOf(r) + ". Write in its thread, or cancel it if you gave it."}
}

// teamTools are what a team's session may call here. mm offers it fewer still
// (node/internal/mcp/team.go); this holds also for one that got around mm's list.
var teamTools = []string{"read_board", "send_message", "delegate_task", "reply_request"}

func teamMayCall(app core.App, session, name string, args map[string]any) *omniFailure {
	run, err := teamRunOf(app, session)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if session == "" {
		return nil
	}
	if run == nil {
		if agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session}); err != nil || !isTeamSession(agent) {
			return nil
		}
		return omniFailHint("forbidden", "The task of this session ended.")
	}
	if t, err := teamFind(app, teamOf(run)); err != nil {
		return omniFail("upstream_unavailable")
	} else if t != nil && t.hive() {
		return hiveMayCall(t, run, name, args)
	}
	if name == "reply_request" { // its own report goes to mm
		if item, err := itemFindKind(app, omniArgString(args, "id"), itemAsk); err != nil || omniArgString(args, "status") != stateCancelled || itemDataString(item, "parent") != itemDataString(run, "task") {
			return omniFailHint("forbidden", "A team cancels only what it asked for in this task.")
		}
	}
	if itemDataString(run, "work") != "" && name == "delegate_task" {
		return omniFailHint("forbidden", "A worker gives no work to others. Name what is missing in your report.")
	}
	if !slices.Contains(teamTools, name) || itemTerminal(run.GetString("state")) || itemDataString(run, "run") == runReview && name != "read_board" {
		return omniFailHint("forbidden", "A team's session does not have this.")
	}
	if itemDataString(run, "work") != "" {
		return nil // whatever it names, send_message goes to its task (boardSubmit)
	}
	if to := omniArgString(args, "to"); (name == "send_message" || name == "delegate_task") && !boardAddress(to) && teamAddress(app, to) == "" {
		return omniFailHint("forbidden", "A team writes to the board and to other teams. People read your report and the board.")
	}
	return nil
}
