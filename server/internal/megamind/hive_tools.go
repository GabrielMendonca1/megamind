package megamind

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/henrygd/beszel/internal/redact"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

// The tools the hive has besides those of the catalog, its routes, and what a
// person sees of it and says to it.

const (
	hiveSteerMax  = 1000
	hiveSteerLife = 24 * time.Hour // after that what it says is old
	hiveSayMax    = 2000
	hiveShownMax  = 100
)

var hiveArgs = map[string][]omniArg{
	"hive_look":  {sessionArg, {"project", false, omniArgID, "project id"}},
	"hive_steer": {sessionArg, {"session", true, omniArgUUID, "the full id of an open session, from hive_look"}, {"text", true, omniAll(omniText(1, hiveSteerMax), omniStringIs(omniNoNUL)), "text, 1 to 1000 bytes"}},
	"hive_land": {sessionArg, {"work", true, omniArgRecordID, "id of a work of the hive"}, {"undo", false, omniBool, "boolean"},
		{"why", false, omniAll(omniText(0, 2000), omniStringIs(omniNoNUL)), "text, at most 2000 bytes"}, {"branch", false, omniValidWorktreeBranch, "git branch name"}},
	"hive_check": {sessionArg, {"project", true, omniArgID, "project id"}, {"command", true, omniText(1, 8192), "a shell command, up to 8192 bytes"},
		{"web", false, omniBool, "boolean"}, {"live", false, omniBool, "boolean"}, {"why", true, omniArgBody, "text, 1 to 8192 bytes"}, {"branch", false, omniValidWorktreeBranch, "git branch name"}},
	"hive_settle": {sessionArg, {"signal", false, omniText(1, 300), "key of a signal of this task"}, {"state", false, omniEnum(signalClosed, signalDropped, signalWaiting), "closed, dropped or waiting"},
		{"text", false, omniAll(omniText(0, 2000), omniStringIs(omniNoNUL)), "text, at most 2000 bytes"}, {"same_as", false, omniText(1, 300), "key of another signal"}},
}

// hiveCaller is the hive that uses one of its own tools; nobody else has them.
func hiveCaller(s omniScope) *hiveCall {
	must(omniSession(s, s.session))
	h := must(hiveOf(s.app, s.session))
	if h == nil {
		check(omniFailHint("forbidden", "Only the hive has this."))
	}
	check(hiveMayCall(h.team, h.run, hiveTools[0], nil))
	return h
}

// hiveWork: this is a work a session of the hive may use.
func hiveWork(s omniScope, work *core.Record) *omniFailure {
	if !isHive(work) || !hiveSees(s.app, work.GetString("project")) {
		return &omniFailure{Code: "not_found", Message: "The hive has no work with this id.", Hint: "read_workers without task lists them."}
	}
	return nil
}

func hiveToolLook(s omniScope, a map[string]any) (any, *omniFailure) {
	h, now, project := hiveCaller(s), time.Now(), omniArgString(a, "project")
	sessions := []map[string]any{}
	claims := must(omniLiveClaims(s.app, "id != ''", dbx.Params{}, now))
	quiet := must(hiveQuiet(s.app))
	var outside []string
	check(s.app.DB().NewQuery("SELECT session FROM outside_sessions").Column(&outside))
	for owner, agents := range omniRecentSessionsByOwner(s.app, now) {
		name := omniEventUserName(s.app, owner)
		for _, agent := range agents {
			if hiveReach(s.app, agent, now) != nil || project != "" && agent.GetString("project") != project {
				continue
			}
			item := map[string]any{"session": agent.GetString("session_id"), "person": name, "project": agent.GetString("project"), "branch": agent.GetString("branch"),
				"label": agent.GetString("label"), "state": omniSessionStatus(agent, now), "computer": agent.GetString("device_label")}
			hidden := slices.Contains(outside, agent.GetString("session_id")) && !isOutside(h.task)
			if hidden { // its Agent wrote these
				item["label"], item["branch"] = "", ""
			}
			if slices.Contains(quiet, owner) {
				item["quiet"] = true // hive_steer refuses it
			}
			areas := []string{}
			for _, c := range claims {
				if !hidden && c.record.GetString("assignee") == agent.GetString("session_id") && c.record.GetString("project") == agent.GetString("project") {
					areas = append(areas, omniArgString(c.data, "area"))
				}
			}
			item["claims"] = areas
			sessions = append(sessions, item)
		}
	}
	slices.SortFunc(sessions, func(a, b map[string]any) int {
		return cmp.Compare(fmt.Sprint(a["project"], a["person"], a["session"]), fmt.Sprint(b["project"], b["person"], b["session"]))
	})
	list := must(signals(s.app, "state NOT IN ('closed','dropped') AND ({:p} = '' OR project = {:p})", dbx.Params{"p": project}))
	open := []map[string]any{}
	for _, sig := range list {
		if !hiveShows(s.app, sig.Project) {
			continue
		}
		item := map[string]any{"signal": sig.Key, "kind": sig.Kind, "project": sig.Project, "state": sig.State, "what": sig.shown(h.task)}
		if sig.Task == h.task.Id {
			item["this_task"] = true
		}
		open = append(open, item)
	}
	return map[string]any{"sessions": sessions, "no_claims": "A session without claims may still work on anything.", "signals": open, "works": must(hiveBrief(s.app, h, now))}, nil
}

// hiveBrief is a line for each open work of the hive.
func hiveBrief(app core.App, h *hiveCall, now time.Time) ([]map[string]any, error) {
	works, err := workTasks(app, "")
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, work := range works {
		if !isHive(work) || !hiveSees(app, work.GetString("project")) {
			continue
		}
		item, err := workLine(app, work, isOutside(h.task), now)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

// hiveQuiet are the people the hive does not write to.
func hiveQuiet(app core.App) (people []string, err error) {
	err = app.DB().NewQuery("SELECT person FROM person_prefs WHERE hive_quiet = 1").Column(&people)
	return people, err
}

// hiveReach says why the hive neither shows a session nor writes to it.
func hiveReach(app core.App, agent *core.Record, now time.Time) *omniFailure {
	if omniSessionStatus(agent, now) == "closed" || agent.GetBool("hidden") || omniImplicit(agent) || omniChatIsDesktop(agent) || isTeamSession(agent) || !hiveSees(app, agent.GetString("project")) || !boardWriter(app, agent.GetString("owner")) {
		return omniFailField("not_found", "session", "the full id of an open session, from hive_look", "Call hive_look.")
	}
	return nil
}

func hiveToolSteer(s omniScope, a map[string]any) (any, *omniFailure) {
	h, now, text := hiveCaller(s), time.Now(), strings.TrimSpace(omniArgString(a, "text"))
	agent, err := sessionFind(s.app, omniArgString(a, "session"))
	if err != nil {
		return nil, omniLookupMiss(s.app, "session", omniArgString(a, "session"))
	}
	check(cmp.Or(omniCan(s, "speak", nil), hiveReach(s.app, agent, now)))
	owner, session := agent.GetString("owner"), agent.GetString("session_id")
	if slices.Contains(must(hiveQuiet(s.app)), owner) {
		return nil, &omniFailure{Code: "forbidden", Message: "This person does not want messages of the hive in their sessions."}
	}
	if text == "" {
		return nil, boardInvalid("text", "what the session needs to know, 1 to 1000 bytes")
	}
	key := "hive:" + s.derivedID("hive_steer", a, now)
	if r, err := s.app.FindFirstRecordByData(omniItems, "client_id", key); err == nil {
		return map[string]any{"id": r.Id, "session": session}, nil
	}
	var waits int
	check(s.app.DB().NewQuery("SELECT count(*) FROM items m WHERE m.to_session = {:s} AND m.kind = 'message' AND json_extract(m.data, '$.steer_mode') IS NOT NULL AND json_extract(m.data, '$.hive') IS NOT NULL AND m.expires_at > {:now} AND " + itemUnreadSQL("m")).
		Bind(dbx.Params{"s": session, "now": omniDate(now)}).Row(&waits))
	if waits > 0 {
		return nil, omniFailHint("rate_limited", "This session has not read your last message yet.")
	}
	// Of nobody, so that it is never taken for the person's own word, and with the
	// post of this task, where an answer goes (boardReplyTo).
	m := must(boardMessage(s.app, h.task, session, owner, redact.Text(text), now.Add(hiveSteerLife)))
	m.Set("project", agent.GetString("project"))
	m.Set("client_id", key)
	h.mark(m)
	itemSetData(m, "steer_mode", "queue")
	check(s.app.Save(m))
	check(itemCreated(s.app, m, now))
	return map[string]any{"id": m.Id, "session": session, "next": "It reads this at the end of its turn. An answer wakes you."}, nil
}

func hiveToolLand(s omniScope, a map[string]any) (any, *omniFailure) {
	h, now := hiveCaller(s), time.Now()
	work := must(workFind(s, omniArgString(a, "work")))
	check(hiveWork(s, work))
	if itemDataBool(h.task, "nudged") {
		return nil, landConflict("Something came for this task since you began. End your turn: the next session reads it first.")
	}
	var undo *core.Record
	if a["undo"] == true {
		for _, r := range must(landings(s.app, "items.state = 'done' AND json_extract(items.data, '$.work') = {:w} AND json_extract(items.data, '$.act') = 'land' AND json_extract(items.data, '$.undone') IS NULL", dbx.Params{"w": work.Id})) {
			undo = r
		}
		if undo == nil {
			return nil, landConflict("Nothing of this work is on the branch.")
		}
	}
	r := must(landingMake(s.app, h.team, h.task, work, undo, h.run.Id, omniArgString(a, "why"), omniArgString(a, "branch"), now))
	out := actArgs(r)
	for _, k := range []string{"team", "project", "command", "web", "live", "rev"} {
		delete(out, k)
	}
	out["state"], out["next"] = r.GetString("state"), "End your turn. You are woken when it landed or did not."
	if r.GetString("state") == stateOpen {
		out["next"] = "It waits for an owner of the company. End your turn: you are woken when they decided."
	}
	check(teamsStepped(s.app, now))
	return out, nil
}

func hiveToolCheck(s omniScope, a map[string]any) (any, *omniFailure) {
	h, project, command := hiveCaller(s), omniArgString(a, "project"), omniArgString(a, "command")
	if !hiveSees(s.app, project) {
		return nil, omniProjectMiss(s.app, s.user, project)
	}
	check(omniSecretScan([]any{command, omniArgString(a, "why")}, nil))
	r := must(landRuleAsk(s.app, h, landRule{Project: project, Branch: omniArgString(a, "branch"), Command: command, Web: a["web"] == true, Live: a["live"] != false}, omniArgString(a, "why"), time.Now()))
	return map[string]any{"id": r.Id, "state": r.GetString("state"), "next": "An owner decides. A landing before that waits for a person."}, nil
}

func hiveToolSettle(s omniScope, a map[string]any) (any, *omniFailure) {
	h, now, key := hiveCaller(s), time.Now(), omniArgString(a, "signal")
	state, text, same := omniArgString(a, "state"), strings.TrimSpace(omniArgString(a, "text")), omniArgString(a, "same_as")
	if (state == "") == (same == "") {
		return nil, omniFailHint("invalid_request", "Pass state, or same_as with the key of another signal.")
	}
	mine := must(signalsOf(s.app, h.task.Id))
	if key != "" {
		mine = slices.DeleteFunc(mine, func(sig signal) bool { return sig.Key != key })
	}
	if len(mine) == 0 {
		return nil, omniFailField("not_found", "signal", "a signal of this task", "Another one has a session of its own.")
	}
	check(omniSecretScan(text, nil))
	if itemDataBool(h.task, "nudged") {
		return nil, landConflict("Something came for this task since you began. End your turn: the next session reads it first.")
	}
	if state != signalWaiting && must(hiveBusy(s.app, h.task.Id)) {
		return nil, landConflict("A worker or a landing of this task is still open. Wait for it, or end it with end_workers.")
	}
	set := func(sig signal) {
		check(func() error {
			_, err := s.app.DB().NewQuery("UPDATE signals SET task = {:t}, state = {:s}, text = {:text}, outside = {:o}, updated = {:now} WHERE key = {:k}").
				Bind(dbx.Params{"t": sig.Task, "s": sig.State, "text": redact.Text(sig.Text), "o": sig.Outside || isOutside(h.task), "k": sig.Key, "now": omniDate(now)}).Execute()
			return err
		}())
	}
	if same != "" {
		others := must(signals(s.app, "key = {:k} AND task != {:t}", dbx.Params{"k": same, "t": h.task.Id}))
		if len(others) == 0 || others[0].State == signalDropped || others[0].State == signalClosed || !hiveShows(s.app, others[0].Project) {
			return nil, omniFailField("not_found", "same_as", "the key of another open signal", "Call hive_look.")
		}
		other := others[0]
		for _, sig := range mine {
			sig.Task, sig.State, sig.Text = other.Task, other.State, other.Text
			set(sig)
		}
		if other.Outside || slices.ContainsFunc(mine, func(sig signal) bool { return sig.Outside }) || isOutside(h.task) { // what is there now came from outside too
			check(outsideSet(s.app, other.Task))
		}
		check(hiveTriesKept(s.app, h.task.Id, other.Task))
		check(hiveJoin(s.app, h.task.Id, other.Task))
		if post, err := itemFindKind(s.app, other.Task, itemAsk); err == nil && !itemTerminal(post.GetString("state")) {
			check(boardSystem(s.app, post, "The hive saw the same problem in another place. It is part of this task now: "+strings.Join(signalKeys(mine), ", ")+".", now))
		}
		return map[string]any{"settled": signalKeys(mine), "same_as": same, "next": "End your turn with reply_request."}, nil
	}
	if text == "" {
		return nil, boardInvalid("text", map[string]string{signalClosed: "the proof that the problem is gone: what you or a worker ran or saw", signalDropped: "why there is nothing to do", signalWaiting: "one question for a person, with all they need to answer it"}[state])
	}
	if state == signalClosed { // run_id: the hive itself wanted the undoing
		landed := must(landings(s.app, "json_extract(items.data, '$.parent') = {:t} AND items.state = 'done'", dbx.Params{"t": h.task.Id}))
		if n := len(landed); n > 0 && actOf(landed[n-1]) == actRevert && itemDataString(landed[n-1], "run_id") == "" {
			return nil, landConflict("What landed for this was taken back, so the problem is there again. Start another work, or settle it as waiting. When somebody else solved it: dropped, and how you know.")
		}
	}
	for _, sig := range mine {
		sig.State, sig.Text = state, text
		set(sig)
		if source := must(signalSource(s.app, sig)); state == signalClosed && sig.Kind == "board" && source != nil && source.GetString("state") == stateOpen {
			check(boardEnd(s.app, source, boardAuthor{user: s.user, device: s.device, hive: h}, stateDone, text, now))
		}
	}
	return map[string]any{"settled": signalKeys(mine), "state": state, "next": "End your turn with reply_request."}, nil
}

func signalKeys(list []signal) (keys []string) {
	for _, sig := range list {
		keys = append(keys, sig.Key)
	}
	return keys
}

// hiveMayStart: a session of the hive starts workers. Without a signal that is open
// it has nothing to do, and after hiveTries works for one problem a person decides.
func hiveMayStart(tx core.App, h *hiveCall, another bool, now time.Time) *omniFailure {
	list := must(signalsOf(tx, h.task.Id))
	if !slices.ContainsFunc(list, signal.open) {
		return landConflict("Nothing of this task is open any more. End your turn.")
	}
	if !another {
		return nil
	}
	tries := slices.MaxFunc(list, func(a, b signal) int { return cmp.Compare(a.Tries, b.Tries) }).Tries
	if tries >= hiveTries {
		must(hiveWaits(tx, h.task, fmt.Sprintf("The hive tried this %d times and it is still there. Say what it should do.", hiveTries), now))
		return omniFailCommit(&omniFailure{Code: "conflict", Message: fmt.Sprintf("%d works for this problem did not solve it. A person decides now.", hiveTries), Hint: "Say in hive_settle, waiting, what you know and what they have to decide. Then end your turn."})
	}
	check(func() error {
		_, err := tx.DB().NewQuery("UPDATE signals SET tries = {:n} WHERE task = {:t}").Bind(dbx.Params{"t": h.task.Id, "n": tries + 1}).Execute()
		return err
	}())
	return nil
}

// hiveTriesKept: the works a problem had count on in the task to, whose signals all
// get the highest number of both tasks. Only a person's word begins again (hiveWord).
func hiveTriesKept(tx core.App, from, to string) error {
	_, err := tx.DB().NewQuery("UPDATE signals SET tries = (SELECT MAX(tries) FROM signals WHERE task IN ({:from}, {:to})) WHERE task = {:to}").Bind(dbx.Params{"from": from, "to": to}).Execute()
	return err
}

// --- routes ---

func registerHive(g *router.RouterGroup[*core.RequestEvent]) {
	g.POST("/hive/signals", hiveSignalsRoute)
	g.POST("/hive/state", hiveStateRoute)
}

// hiveSignalsRoute takes what the hive's computer noticed.
func hiveSignalsRoute(e *core.RequestEvent) error {
	var in struct {
		Signals []signalIn `json:"signals"`
	}
	return teamDeviceWrite(e, &in, func(tx core.App, device *core.Record) (any, *omniFailure) {
		t := must(hiveFind(tx))
		if t == nil || t.Device != device.Id || t.Owner != device.GetString("owner") {
			return nil, omniFailHint("forbidden", "Only the hive's computer says what is open.")
		}
		if len(in.Signals) == 0 || len(in.Signals) > hiveSignalsMax {
			return nil, boardInvalid("signals", "1 to 100")
		}
		now := time.Now()
		for i := range in.Signals {
			if field, f := in.Signals[i].check(tx); f != nil {
				f.Field = fmt.Sprintf("signals[%d].%s", i, field)
				return nil, f
			}
		}
		for _, one := range in.Signals {
			check(signalTake(tx, signal{Key: one.Key, Kind: one.Kind, Project: one.Project, Title: one.Title, Ref: one.Ref, Outside: one.Outside}, now))
		}
		return nil, teamsStepped(tx, now)
	})
}

// personHive is what a person says to the hive: be quiet, stop, a word about a
// signal, or its settings.
func personHive(e *core.RequestEvent, s omniScope) error {
	var in struct {
		Quiet     *bool  `json:"quiet"`
		Stop      bool   `json:"stop"`
		Signal    string `json:"signal"`
		Say       string `json:"say"`
		RequestID string `json:"request_id"`

		Set       *hiveSettings `json:"set"`
		Signature string        `json:"signature"`
		Time      string        `json:"time"`
		Look      *int          `json:"look_minutes"`
	}
	if omniDecode(e, &in) != nil || (in.Signal == "") != (in.Say == "") || (in.Set == nil) != (in.Signature == "" && in.Time == "") ||
		btoi(in.Quiet != nil)+btoi(in.Stop)+btoi(in.Say != "")+btoi(in.Set != nil)+btoi(in.Look != nil) != 1 || in.RequestID != "" && !omniArgUUID(in.RequestID) {
		return omniError(e, "invalid_request")
	}
	_, f := deviceWork(s, func(s omniScope) (any, *omniFailure) {
		now := time.Now()
		switch {
		case in.Quiet != nil:
			_, err := s.app.DB().NewQuery("INSERT INTO person_prefs (person, hive_quiet, updated) VALUES ({:p}, {:q}, {:now}) ON CONFLICT (person) DO UPDATE SET hive_quiet = excluded.hive_quiet, updated = excluded.updated").
				Bind(dbx.Params{"p": s.user.Id, "q": *in.Quiet, "now": omniDate(now)}).Execute()
			check(err)
			return nil, nil
		case in.Stop:
			check(hiveStop(s.app, now))
			return nil, nil
		case in.Set != nil:
			return nil, hiveSet(s, *in.Set, in.Time, in.Signature, now)
		case in.Look != nil:
			return nil, hiveLook(s, *in.Look, now)
		}
		return nil, hiveSay(s, in.Signal, strings.TrimSpace(in.Say), in.RequestID, now)
	})
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(http.StatusOK, map[string]any{"ok": true})
}

// hiveSay is a person's correction. It wins at once (hiveWord), a work at it hears it
// as a correction, and a session of the hive that does not know it ends and begins
// again with it.
func hiveSay(s omniScope, key, text, requestID string, now time.Time) *omniFailure {
	tx, client := s.app, itemClient("hive", requestID)
	if !boardWriter(tx, s.user.Id) {
		return omniFail("forbidden")
	}
	if text == "" || jsonBytes(text) > hiveSayMax || !omniNoNUL(text) {
		return boardInvalid("say", "what the hive should know or do, 1 to 2000 bytes")
	}
	check(omniSecretScan(text, nil))
	list := must(signals(tx, "key = {:k}", dbx.Params{"k": key}))
	if len(list) == 0 || !hiveShows(tx, list[0].Project) {
		return &omniFailure{Code: "not_found", Field: "signal", Message: "The hive has no signal with this key."}
	}
	if _, err := itemByClient(tx, s.user.Id, client); err == nil {
		return nil // the same call again
	}
	sig := list[0]
	task, err := itemFindKind(tx, sig.Task, itemAsk)
	if check(ifFound(err)); err != nil || itemTerminal(task.GetString("state")) { // it was over: it is not
		task = must(hiveWake(tx, sig, now))
	}
	who := boardAuthor{user: s.user, device: s.device}
	note := must(itemNew(tx, itemNote))
	who.sign(note)
	note.Set("body", redact.Text(text))
	note.Set("updated", now)
	note.Set("client_id", client)
	itemSetData(note, "note", "note")
	check(boardEntry(tx, task, note, now))
	told := false
	for _, work := range must(teamChildren(tx, task.Id, true)) {
		if isWorkTask(work) && len(must(workersOf(tx, work.Id, true))) > 0 {
			check(workCorrect(tx, work, who, text, "", now))
			told = true
		}
	}
	check(func() error {
		_, err := tx.DB().NewQuery("UPDATE signals SET state = 'working', text = '', updated = {:now} WHERE task = {:t} AND state != 'dropped' OR key = {:k}").Bind(dbx.Params{"t": task.Id, "k": key, "now": omniDate(now)}).Execute()
		return err
	}())
	if must(hiveInterrupt(tx, task.Id, now)) || !told {
		check(hiveNudge(tx, task.Id))
	}
	check(hiveRemember(tx, fmt.Sprintf("- %s, %s, on %q in %s: %s", now.Format("2006-01-02"), omniOwnerName(s.user), signalWords[sig.Kind], cmp.Or(sig.Project, "no project"), oneLine(redact.Text(text))), now))
	return teamsStepped(tx, now)
}

// hiveRemember keeps in the memory of the hive what a person said, without the
// question: a stranger may have shaped that. The oldest of these lines give way.
func hiveRemember(tx core.App, line string, now time.Time) error {
	const head = "What people answered (kept by Megamind):"
	t, err := hiveFind(tx)
	if err != nil || t == nil {
		return err
	}
	own, answers, _ := strings.Cut(t.Memory, head)
	lines := append(strings.Split(strings.TrimSpace(answers), "\n"), omniV8Trunc(line, 600))
	lines = slices.DeleteFunc(lines, func(s string) bool { return strings.TrimSpace(s) == "" })
	for len(lines) > 1 && len(strings.Join(lines, "\n")) > teamMemoryMax/2 {
		lines = lines[1:]
	}
	kept := head + "\n" + strings.Join(lines, "\n")
	if room := teamMemoryMax - len(kept) - 2; len(own) > room {
		own = strings.ToValidUTF8(own[:room], "")
	}
	_, err = tx.DB().NewQuery("UPDATE teams SET memory = {:m}, updated = {:now} WHERE kind = 'hive'").Bind(dbx.Params{"m": strings.TrimSpace(strings.TrimSpace(own) + "\n\n" + kept), "now": omniDate(now)}).Execute()
	return err
}

// --- what a person sees ---

// hiveShown is the hive in GET /person/work, or nil when there is none. An owner
// also gets what they need to turn it on.
func hiveShown(app core.App, user, device *core.Record, now time.Time) (map[string]any, error) {
	owner := memberIsOwner(app, user)
	t, err := hiveFind(app)
	if err != nil || t == nil && !owner {
		return nil, err
	}
	if t == nil {
		t = &team{Model: hiveModel, Reviewer: hiveReviewer, LookMinutes: hiveLookMinutes}
	}
	quiet, err := hiveQuiet(app)
	if err != nil {
		return nil, err
	}
	runs, err := teamLiveRuns(app, "")
	if err != nil {
		return nil, err
	}
	live := 0
	for _, r := range runs {
		live += btoi(teamOf(r) == hiveKind || isHive(r))
	}
	list, err := signals(app, "state NOT IN ('closed','dropped') OR updated >= {:since}", dbx.Params{"since": omniDate(now.Add(-workWindow))})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(list, func(a, b signal) int { return cmp.Compare(b.Updated, a.Updated) })
	shown := []map[string]any{}
	for _, sig := range list {
		if !hiveShows(app, sig.Project) || len(shown) == hiveShownMax {
			continue
		}
		at, err := time.Parse("2006-01-02 15:04:05.000Z", sig.Updated)
		if err != nil {
			return nil, err
		}
		item := map[string]any{"key": sig.Key, "kind": sig.Kind, "project": sig.Project, "title": sig.Title, "state": sig.State, "text": sig.Text,
			"at": strings.TrimSuffix(omniV8Ago(at, now), " ago"), "outside": sig.Outside}
		children, err := teamChildren(app, sig.Task, false)
		if err != nil {
			return nil, err
		}
		for _, c := range children { // the last of each: what a person opens
			if isWorkTask(c) {
				item["task"] = c.Id
			} else if actOf(c) != "" && c.GetString("state") == stateOpen {
				item["approval"] = c.Id
			}
		}
		shown = append(shown, item)
	}
	out := map[string]any{"on": t.Enabled, "computer": teamDeviceLabel(app, map[string]string{}, t.Device), "there": t.Device != "" && hiveDesktop(app, t.Owner, t.Device, now) != nil,
		"quiet": slices.Contains(quiet, user.Id), "runs": live, "signals": shown}
	if !owner {
		return out, nil
	}
	out["device"], out["model"], out["reviewer"], out["look_minutes"] = t.Device, t.Model, t.Reviewer, t.LookMinutes
	state, err := hiveStateOf(app, t.Device)
	if err != nil {
		return nil, err
	}
	if state != nil {
		out["state"] = state
	}
	out["computers"], err = hiveComputers(app, user, device.Id, now)
	return out, err
}
