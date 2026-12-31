package megamind

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Landing (docs/design/hive.md): mm puts the reviewed commit of a work of the
// hive on main, or takes it back. It is an approval with data.act: it waits for
// an owner (open), or begins without one (accepted) when the project has a rule
// that says main does not go live by itself and nothing came from outside.
//
// The gates (landHeld) are asked when it is made, when an owner says yes, when mm
// starts and right before the push. Whatever closes approvals closes it in the
// same transaction, until mm said that it pushes: from then on it may be on main,
// and only mm can say how it ended. A landing is one commit, and it is taken back
// only while it is the newest one: main is never undone over somebody else's work.

const (
	actLand   = "land"
	actRevert = "revert"
	actRule   = "rule"   // how a project is checked: nothing runs, the owner's yes writes it
	actBranch = "branch" // the accepted commit of a person's work goes to a branch at GitHub
)

// actOf is what an approval does besides running a command, or "".
func actOf(r *core.Record) string {
	if act := itemDataString(r, "act"); slices.Contains([]string{actLand, actRevert, actRule, actBranch}, act) {
		return act // before the hive it was the id of the command
	}
	return ""
}

func isLanding(r *core.Record) bool { act := actOf(r); return act == actLand || act == actRevert }

// landingOpenSQL: a landing that can still be closed.
const landingOpenSQL = `(json_extract(items.data, '$.act') IN ('land','revert') AND (items.state IN ('open','accepted') OR items.state = 'in_progress' AND COALESCE(json_extract(items.data, '$.phase'), '') != 'pushing'))`

const phasePushing = "pushing"

type landRule struct {
	Project string `db:"project"`
	Branch  string `db:"branch"`
	Command string `db:"command"`
	Web     bool   `db:"web"`
	Live    bool   `db:"live"` // main goes to the users by itself
	By      string `db:"by"`
	Updated string `db:"updated"`
}

// check holds a rule to what mm can run and a person can see (validLanding in
// node/internal/engine/land.go).
func (rule landRule) check() *omniFailure {
	if strings.TrimSpace(rule.Command) == "" || !omniNoNUL(rule.Command) || strings.ContainsFunc(rule.Command, hiddenRune) {
		return boardInvalid("command", "a command without invisible characters: a person accepts what they see")
	}
	if first, rest, _ := strings.Cut(rule.Command, "\n"); rule.Web && (strings.TrimSpace(first) == "" || strings.TrimSpace(rest) == "") {
		return boardInvalid("command", "with web, two lines or more: only the first has the network")
	}
	return nil
}

// landRuleShown is the rule that r asks an owner for.
func landRuleShown(r *core.Record) landRule {
	d := itemData(r)
	return landRule{Project: r.GetString("project"), Branch: omniArgString(d, "branch"), Command: omniArgString(d, "command"), Web: d["web"] == true, Live: d["live"] == true}
}

// landRuleOf is how the project is checked, or nil.
func landRuleOf(app core.App, project string) (*landRule, error) {
	var rule landRule
	err := app.DB().NewQuery("SELECT * FROM land_rules WHERE project = {:p}").Bind(dbx.Params{"p": project}).One(&rule)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &rule, err
}

// actArgs are what a command of an act tells mm, without the digest.
func actArgs(r *core.Record) map[string]any {
	d := itemData(r)
	args := map[string]any{"id": r.Id, "team": omniArgString(d, "team"), "project": r.GetString("project"), "commit": omniArgString(d, "commit"), "branch": omniArgString(d, "branch"), "command": omniArgString(d, "command")}
	if act := actOf(r); act != "" {
		args["title"] = omniArgString(d, "title") // for the commit, not in the digest
		args["act"], args["web"], args["live"], args["rev"] = act, d["web"] == true, d["live"] == true, omniArgInt(d, "rev", 0)
		args["before"], args["landed"] = omniArgString(d, "undo_before"), omniArgString(d, "undo_landed")
	}
	return args
}

// actDigest names all of what will happen, so that a yes is for exactly that.
func actDigest(app core.App, r *core.Record) string {
	a, device := actArgs(r), itemDataString(r, "device")
	if actOf(r) == "" {
		return approvalDigest(Tenant(app), r.GetString("project"), device, a["commit"].(string), a["command"].(string))
	}
	list := []string{Tenant(app), r.GetString("project"), device}
	for _, k := range []string{"commit", "command", "act", "branch", "web", "rev", "before", "landed", "live"} {
		list = append(list, fmt.Sprint(a[k]))
	}
	raw, _ := json.Marshal(list)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// actQueue gives an accepted approval to the computer that carries it out.
func actQueue(tx core.App, t *team, r *core.Record, now time.Time) error {
	cmd, err := newRecord(tx, omniCommands)
	if err != nil {
		return err
	}
	args := actArgs(r)
	args["digest"] = itemDataString(r, "digest")
	cmd.Set("actor", t.Owner)
	cmd.Set("device", t.Device)
	cmd.Set("kind", "open")
	cmd.Set("args", map[string]any{"team_act": args})
	cmd.Set("status", "queued")
	cmd.Set("created", now)
	cmd.Set("available_at", now)
	cmd.Set("expires_at", now.Add(approvalPickUp))
	if err := tx.Save(cmd); err != nil {
		return err
	}
	r.Set("state", stateAccepted)
	r.Set("updated", now)
	r.Set("expires_at", now.Add(approvalPickUp+2*approvalRunning)) // approvalsSweep says it sooner and better
	itemSetData(r, "cmd", cmd.Id)
	return tx.Save(r)
}

func landConflict(message string) *omniFailure {
	return &omniFailure{Code: "conflict", Message: message}
}

// landingOutside: something from outside shaped what this puts on main or takes
// back: the landing, its work, the task of that work, the task that asks, or the
// landing it undoes. It is asked of what is stored now, never of what was true
// when the landing was asked for.
func landingOutside(app core.App, r *core.Record) (bool, error) {
	if isOutside(r) {
		return true, nil
	}
	d := itemData(r)
	work, err := itemFindKind(app, omniArgString(d, "work"), itemAsk)
	if err != nil {
		return false, err
	}
	return outsideAny(app, work.Id, itemDataString(work, "parent"), omniArgString(d, "parent"), omniArgString(d, "undoes"))
}

// landHeld says why this may not land now. It looks only at what is stored.
func landHeld(tx core.App, r *core.Record) *omniFailure {
	d := itemData(r)
	if why := omniArgString(d, "halted"); why != "" {
		return landConflict(why)
	}
	project, act := r.GetString("project"), actOf(r)
	t, err := teamFind(tx, omniArgString(d, "team"))
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if t == nil || !t.hive() || !t.Enabled || t.Device != omniArgString(d, "device") || !boardWriter(tx, t.Owner) || !hiveSees(tx, project) {
		return landConflict("The hive is off, or it changed since.")
	}
	if f := approvalHeld(tx, project); f != nil {
		return f
	}
	work, err := itemFindKind(tx, omniArgString(d, "work"), itemAsk)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if workInt(work, "rev") != omniArgInt(d, "rev", 0) {
		return landConflict("The task was corrected since.")
	}
	rule, err := landRuleOf(tx, project)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if checked := d["checked"] == true; checked != (rule != nil) || checked && (rule.Command != omniArgString(d, "command") || act == actLand && rule.Branch != omniArgString(d, "branch") || rule.Web != (d["web"] == true) || rule.Live != (d["live"] == true)) {
		return landConflict("How the project is checked changed since.")
	}
	outside, err := landingOutside(tx, r)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	// A yes is for what they were shown: not for what became outside after it.
	yes := omniArgString(d, "approved_by") != ""
	if r.GetString("state") != stateOpen && (!yes && (outside || rule == nil || rule.Live) || outside && d["approved_outside"] != true) {
		return landConflict("A person has to say yes to this.")
	}
	if act == actRevert {
		land, err := itemFindKind(tx, omniArgString(d, "undoes"), itemAsk)
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		if land.GetString("state") != stateDone || itemDataString(land, "undone") != "" {
			return landConflict("This is not on the branch, or it was taken back already.")
		}
		return nil
	}
	if itemTerminal(work.GetString("state")) || itemDataBool(work, "paused") { // nobody could correct it any more
		return landConflict("The work ended or was stopped.")
	}
	if landed, err := landings(tx, "json_extract(items.data, '$.work') = {:w} AND json_extract(items.data, '$.act') = 'land' AND items.state = 'done'", dbx.Params{"w": work.Id}); err != nil {
		return omniFail("upstream_unavailable")
	} else if len(landed) > 0 { // it began at an older main: the merge would bring back what others took away since
		return &omniFailure{Code: "conflict", Message: "This work landed already, and a work lands once.", Hint: "Start another work: it begins at main as it is now."}
	}
	commit := omniArgString(d, "commit")
	word, err := landingWord(tx, work, omniArgString(d, "parent"))
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	workers, err := workersOf(tx, work.Id, false)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if commit == "" || commit != itemDataString(work, "commit") || !slices.ContainsFunc(workers, func(w *core.Record) bool {
		return w.GetString("state") == stateDone && itemDataString(w, "reviewed_commit") == commit && workInt(w, "rev") >= workInt(work, "rev") && omniDate(w.GetDateTime("created").Time()) > word
	}) {
		f := landConflict("Nobody reviewed this commit for what the task asks now.")
		f.Hint = "Start a change worker in the work: it begins at the accepted commit, follows what a person said last, and is reviewed again."
		return f
	}
	return nil
}

// landingWord is when a person last said something about the task of the work, or
// about the one that asks for its landing.
func landingWord(app core.App, work *core.Record, asks string) (word string, err error) {
	for _, id := range []string{itemDataString(work, "parent"), asks} {
		task, err := hiveTask(app, id)
		if err != nil {
			return "", err
		}
		word = max(word, itemDataString(task, "word"))
	}
	return word, nil
}

// landings are the approvals of a work or project with one of the acts.
func landings(app core.App, where string, p dbx.Params) ([]*core.Record, error) {
	return teamItems(app, "items.place = 'approval' AND json_extract(items.data, '$.act') IN ('land','revert') AND "+where, p)
}

// landingMake asks for a landing of a work, or for taking undo back.
func landingMake(tx core.App, t *team, task, work, undo *core.Record, run, why, branch string, now time.Time) (*core.Record, *omniFailure) {
	made, err := landings(tx, "json_extract(items.data, '$.work') = {:w}", dbx.Params{"w": work.Id})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	word, err := landingWord(tx, work, task.Id)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	act, commit, rev := actLand, itemDataString(work, "commit"), workInt(work, "rev")
	if undo != nil {
		act, commit, branch = actRevert, itemDataString(undo, "landed"), itemDataString(undo, "branch")
	}
	failed := 0
	for _, r := range slices.Backward(made) {
		if actOf(r) != act || itemDataString(r, "commit") != commit {
			continue
		}
		since := omniDate(r.GetDateTime("updated").Time()) > word // else a person spoke after it
		if failed += btoi(since && r.GetString("state") == stateFailed); failed == hiveTries {
			return nil, landConflict(fmt.Sprintf("This commit did not land %d times. It needs another commit, or a person.", failed))
		}
		switch state := r.GetString("state"); {
		case !itemTerminal(state):
			return r, nil // asked again: one landing
		case since && state == stateDeclined && workInt(r, "rev") == rev:
			return nil, landConflict("A person said no to this. It needs another commit, or their word.")
		}
	}
	rule, err := landRuleOf(tx, work.GetString("project"))
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	r, err := itemNew(tx, itemAsk)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	r.Set("place", approvalPlace)
	r.Set("from_person", t.Owner)
	r.Set("project", work.GetString("project"))
	r.Set("body", why)
	r.Set("updated", now)
	itemSetData(r, "title", boardTitle(work), "act", act, "team", t.Name, "device", t.Device, "parent", task.Id, "run_id", run, "work", work.Id, "commit", commit, "rev", rev, "hive", cmp.Or(itemDataString(task, "hive"), "person"),
		"branch", cmp.Or(branch, "main"), "live", true)
	if rule != nil {
		itemSetData(r, "checked", true, "command", rule.Command, "web", rule.Web, "live", rule.Live)
		if undo == nil { // what landed is taken back where it is
			itemSetData(r, "branch", rule.Branch)
		}
	}
	r.Set("title", omniTruncateRunes("Put on "+itemDataString(r, "branch")+": "+boardTitle(work), 200))
	if undo != nil {
		r.Set("title", omniTruncateRunes("Take back from "+itemDataString(r, "branch")+": "+boardTitle(work), 200))
		itemSetData(r, "undoes", undo.Id, "undo_before", itemDataString(undo, "before"), "undo_landed", commit)
	}
	r.Set("state", stateOpen)
	r.Set("expires_at", now.Add(approvalLife))
	if f := landHeld(tx, r); f != nil {
		return nil, f
	}
	outside, err := landingOutside(tx, r)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	itemSetData(r, "outside", outside)
	if rule != nil && !rule.Live && !outside {
		r.Set("state", stateAccepted) // landingsStep gives it to mm when no other landing of the project runs
	}
	itemSetData(r, "digest", actDigest(tx, r))
	if err := tx.Save(r); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if r.GetString("state") == stateOpen {
		reason := "an owner has to say yes: " + cmp.Or(map[bool]string{true: "it began with something from outside"}[outside], map[bool]string{true: "nothing says how the project is checked, so nothing checked it"}[rule == nil], "main goes live by itself")
		if err := boardSystemOf(tx, task, r.GetString("project"), fmt.Sprintf("%q waits, %s. Decide: %s/companies/%s/teams or mm approve", r.GetString("title"), reason, BaseURL(tx), Tenant(tx)), now); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
	}
	return r, nil
}

// landingsStep gives mm each landing that may begin, one at a time in a project.
func landingsStep(tx core.App, now time.Time) error {
	list, err := landings(tx, "items.state = 'accepted' AND json_extract(items.data, '$.cmd') IS NULL", dbx.Params{})
	if err != nil {
		return err
	}
	for _, r := range list {
		running, err := landings(tx, "items.project = {:p} AND json_extract(items.data, '$.device') = {:d} AND items.state IN ('accepted','in_progress') AND json_extract(items.data, '$.cmd') IS NOT NULL", dbx.Params{"p": r.GetString("project"), "d": itemDataString(r, "device")})
		if err != nil {
			return err
		}
		if len(running) > 0 {
			continue
		}
		if f := landHeld(tx, r); f != nil {
			if f.Code == "upstream_unavailable" {
				return f
			}
			if err := approvalClose(tx, r, stateCancelled, f.Message, now); err != nil {
				return err
			}
			continue
		}
		t, err := teamFind(tx, teamOf(r))
		if err != nil {
			return err
		}
		if err := actQueue(tx, t, r, now); err != nil {
			return err
		}
	}
	return nil
}

// landingsStop closes the landings of the hive that have not begun to push.
func landingsStop(tx core.App, now time.Time) error {
	const why = "The hive was stopped before this landed."
	list, err := teamItems(tx, "items.place = 'approval' AND "+landingOpenSQL, dbx.Params{})
	for _, r := range list {
		err = errors.Join(err, approvalClose(tx, r, stateCancelled, why, now))
	}
	return errors.Join(err, landingsHalt(tx, "1 = 1", dbx.Params{}, why))
}

// landingsHalt: a push that began cannot be called back. If GitHub refuses it
// because main moved, it is not tried again.
func landingsHalt(tx core.App, where string, p dbx.Params, why string) error {
	list, err := landings(tx, "items.state = 'in_progress' AND json_extract(items.data, '$.phase') = 'pushing' AND "+where, p)
	for _, r := range list {
		itemSetData(r, "halted", why)
		err = errors.Join(err, tx.Save(r))
	}
	return err
}

type actIn struct {
	State  string `json:"state"`
	Exit   int    `json:"exit"`
	Output string `json:"output"`
	// Of a landing.
	Before string `json:"before"`
	Landed string `json:"landed"`
	Files  string `json:"files"`
	Diff   string `json:"diff"`
	Cut    bool   `json:"cut"`
}

// landingReport is what mm says about a landing. known is false for what it says
// as of every other command.
func landingReport(tx core.App, r *core.Record, in actIn, output string, now time.Time) (known bool, f *omniFailure) {
	pushing := r.GetString("state") == stateInProgress && itemDataString(r, "phase") == phasePushing
	save := func() (bool, *omniFailure) {
		r.Set("updated", now)
		if err := tx.Save(r); err != nil {
			return true, omniFail("upstream_unavailable")
		}
		return true, nil
	}
	over := func(state, result string) (bool, *omniFailure) {
		if err := approvalClose(tx, r, state, result, now); err != nil {
			return true, omniFail("upstream_unavailable")
		}
		return true, teamsStepped(tx, now)
	}
	switch in.State {
	case "changes":
		if r.GetString("state") != stateOpen {
			return true, landConflict("Nobody has to look at this any more.")
		}
		if len(in.Diff) > approvalDiffMax || len(in.Files) > 32<<10 {
			return true, omniFail("invalid_request")
		}
		itemSetData(r, "files", in.Files, "diff", in.Diff, "cut", in.Cut)
		return save()
	case "started", phasePushing, "checking":
		if in.State == "started" && (r.GetString("state") != stateAccepted || itemDataString(r, "cmd") == "") || in.State == phasePushing && r.GetString("state") != stateInProgress || in.State == "checking" && !pushing {
			return true, landConflict("This landing is not there.")
		}
		if in.State == phasePushing && (!gitCommit.MatchString(in.Before) || !gitCommit.MatchString(in.Landed)) {
			return true, omniFail("invalid_request")
		}
		if undone := itemDataString(r, "undo_landed"); in.State == phasePushing && actOf(r) == actRevert && in.Before != undone {
			const why = "Something else is on the branch since, so this was not taken back: that would undo somebody else's work."
			if err := approvalClose(tx, r, stateFailed, why, now); err != nil {
				return true, omniFail("upstream_unavailable")
			}
			return true, cmp.Or(teamsStepped(tx, now), omniFailCommit(landConflict(why)))
		}
		if f := landHeld(tx, r); f != nil {
			if f.Code == "upstream_unavailable" {
				return true, f
			}
			if err := approvalClose(tx, r, stateCancelled, "It did not land. "+f.Message, now); err != nil {
				return true, omniFail("upstream_unavailable")
			}
			if f := teamsStepped(tx, now); f != nil {
				return true, f
			}
			return true, omniFailCommit(landConflict(f.Message))
		}
		r.Set("state", stateInProgress)
		itemSetData(r, "phase", nil, "before", nil, "landed", nil)
		if in.State == phasePushing {
			itemSetData(r, "phase", phasePushing, "before", in.Before, "landed", in.Landed)
			r.Set("expires_at", now.AddDate(10, 0, 0)) // it is on main or not, and only mm can look
		}
		return save()
	case "done":
		if !pushing {
			return true, landConflict("mm did not say that it pushes this.")
		}
		landed := itemDataString(r, "landed")
		if err := approvalClose(tx, r, stateDone, fmt.Sprintf("It is on %s now, as commit %s.\n%s", itemDataString(r, "branch"), landed, output), now); err != nil {
			return true, omniFail("upstream_unavailable")
		}
		if err := landingDone(tx, r, now); err != nil {
			return true, omniFail("upstream_unavailable")
		}
		return true, teamsStepped(tx, now)
	case "failed":
		if r.GetString("state") != stateInProgress {
			return true, landConflict("This landing is not running.")
		}
		return over(stateFailed, "It did not land. Nothing of it is on "+itemDataString(r, "branch")+".\n"+output)
	case "unknown":
		if pushing {
			return true, landConflict("Look at the branch: this commit is on it, or it is not.")
		}
		return over(stateFailed, "It did not land: the computer stopped before it pushed.")
	}
	return false, nil
}

// landingDone: what is on main now may already be known to be broken, when the
// check of GitHub was heard first.
func landingDone(tx core.App, r *core.Record, now time.Time) error {
	if actOf(r) == actRevert {
		land, err := itemFindKind(tx, itemDataString(r, "undoes"), itemAsk)
		if err != nil {
			return err
		}
		itemSetData(land, "undone", r.Id)
		return tx.Save(land)
	}
	broke, err := signalsAt(tx, itemDataString(r, "landed"))
	if err != nil || len(broke) == 0 {
		return err
	}
	_, err = landingBroke(tx, broke[0], now)
	return err
}

// signalsAt are the checks of GitHub that failed at commit.
func signalsAt(app core.App, commit string) ([]signal, error) {
	return signals(app, "kind = 'github_check' AND key LIKE {:k}", dbx.Params{"k": "%:check:" + commit})
}

// landingBroke: a check of GitHub failed at a commit the hive landed. The server
// takes it back by itself, unless main was red before, and the hive goes on in the
// task it came from. A check that fails at what was put back is the same problem,
// with the works it had.
func landingBroke(tx core.App, sig signal, now time.Time) (known bool, err error) {
	commit := sig.Key[strings.LastIndex(sig.Key, ":")+1:]
	// Not by project: two of them can have one repository.
	list, err := landings(tx, "json_extract(items.data, '$.landed') = {:c} AND items.state IN ('done','in_progress')", dbx.Params{"c": commit})
	if err != nil || len(list) == 0 {
		return false, err
	}
	land := list[0]
	task, err := hiveTask(tx, itemDataString(land, "parent"))
	if err != nil {
		return false, err
	}
	rest, err := hiveRest(tx, task)
	if err != nil {
		return false, err
	}
	old := task.Id
	sig.Task, sig.Outside = old, sig.Outside || isOutside(land) || isOutside(task)
	if itemTerminal(task.GetString("state")) {
		if task, err = hiveWake(tx, sig, now); err != nil {
			return false, err
		}
	}
	// What it was landed for is open again, with the works it had. When a person has
	// to say something first, that goes for this too.
	state, why := signalWorking, ""
	if rest == hiveRests {
		state, why = signalWaiting, "A check of GitHub failed at what had landed for this, while it waited for a person."
	}
	if _, err := tx.DB().NewQuery("UPDATE signals SET task = {:t}, text = CASE WHEN {:why} = '' OR state = 'waiting' THEN text ELSE {:why} END, state = {:s}, updated = {:now} WHERE key = {:k} OR task = {:old} AND state != 'dropped'").
		Bind(dbx.Params{"t": task.Id, "s": state, "why": why, "k": sig.Key, "old": old, "now": omniDate(now)}).Execute(); err != nil {
		return false, err
	}
	if err := hiveTriesKept(tx, old, task.Id); err != nil {
		return false, err
	}
	if sig.Outside {
		if err := outsideSet(tx, task.Id); err != nil {
			return false, err
		}
	}
	text := "A check of GitHub failed at " + commit + ", which the hive had put on " + itemDataString(land, "branch") + "."
	if actOf(land) == actRevert {
		text = "A check of GitHub fails at " + commit + " too: that is main after the landing was taken back."
	} else if land.GetString("state") == stateDone { // else when mm says that it is there
		work, err := itemFindKind(tx, itemDataString(land, "work"), itemAsk)
		if err != nil {
			return false, err
		}
		t, err := hiveFind(tx)
		if err != nil {
			return false, err
		}
		if t == nil {
			return true, nil
		}
		before, err := signalsAt(tx, itemDataString(land, "before"))
		if err != nil {
			return false, err
		}
		if len(before) > 0 {
			text += " A check had failed before that landing too, so Megamind did not take it back. See with hive_github if the landing broke something: then hive_land with undo takes it back. Else go on with another work."
		} else if undo, f := landingMake(tx, t, task, work, land, "", text, "", now); f != nil {
			text += " Megamind could not take it back by itself: " + f.Message
		} else if undo.GetString("state") == stateOpen {
			text += " Taking it back waits for an owner."
		} else {
			text += " Megamind takes it back."
		}
	}
	if err := boardSystem(tx, task, text, now); err != nil {
		return false, err
	}
	return true, hiveNudge(tx, task.Id)
}

// landRuleAsk proposes how a project is checked. Only an owner makes it a rule.
func landRuleAsk(tx core.App, h *hiveCall, rule landRule, why string, now time.Time) (*core.Record, *omniFailure) {
	if f := rule.check(); f != nil {
		return nil, f
	}
	old, err := landRuleOf(tx, rule.Project)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if rule.Branch == "" && old != nil {
		rule.Branch = old.Branch
	}
	rule.Branch = cmp.Or(rule.Branch, "main")
	if old != nil && old.Command == rule.Command && old.Branch == rule.Branch && old.Web == rule.Web && old.Live == rule.Live {
		return nil, landConflict("The project is checked like this already.")
	}
	r, f := (*core.Record)(nil), (*omniFailure)(nil)
	if r, err = itemNew(tx, itemAsk); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if _, f = teamChild(tx, r, h.run); f != nil {
		return nil, f
	}
	r.Set("place", approvalPlace)
	r.Set("from_person", h.team.Owner)
	r.Set("project", rule.Project)
	r.Set("title", "Check "+rule.Project+" like this before the hive lands there")
	r.Set("body", why)
	r.Set("state", stateOpen)
	r.Set("updated", now)
	r.Set("expires_at", now.Add(approvalLife))
	h.mark(r)
	itemSetData(r, "act", actRule, "team", h.team.Name, "device", h.team.Device, "branch", rule.Branch, "command", rule.Command, "web", rule.Web, "live", rule.Live)
	itemSetData(r, "digest", actDigest(tx, r))
	asked, err := teamItems(tx, "items.place = 'approval' AND items.state = 'open' AND items.project = {:p} AND json_extract(items.data, '$.act') = 'rule'", dbx.Params{"p": rule.Project})
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	for _, other := range asked {
		if itemDataString(other, "digest") == itemDataString(r, "digest") {
			return other, nil
		}
		if err := approvalEnd(tx, other, stateCancelled, "The hive proposed another check.", now); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if by := itemDataString(other, "parent"); by != h.task.Id { // who proposed it knows
			if err := hiveNudge(tx, by); err != nil {
				return nil, omniFail("upstream_unavailable")
			}
		}
	}
	if err := tx.Save(r); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return r, nil
}

// landRuleAccept writes the rule an owner said yes to.
func landRuleAccept(tx core.App, user, r *core.Record, now time.Time) error {
	rule := landRuleShown(r)
	if _, err := tx.DB().NewQuery(`INSERT INTO land_rules (project, branch, command, web, live, by, updated) VALUES ({:p}, {:b}, {:c}, {:web}, {:live}, {:by}, {:now})
 ON CONFLICT (project) DO UPDATE SET branch = excluded.branch, command = excluded.command, web = excluded.web, live = excluded.live, by = excluded.by, updated = excluded.updated`).
		Bind(dbx.Params{"p": rule.Project, "b": rule.Branch, "c": rule.Command, "web": rule.Web, "live": rule.Live, "by": user.Id, "now": omniDate(now)}).Execute(); err != nil {
		return err
	}
	itemSetData(r, "approved_by", user.Id, "approved_name", omniOwnerName(user), "approved_at", omniDate(now))
	if err := approvalClose(tx, r, stateDone, "An owner accepted it. The project is checked like this now.", now); err != nil {
		return err
	}
	return landRuleMoved(tx, rule.Project, now)
}

// landRuleRemove: from then on every landing there waits for a person.
func landRuleRemove(tx core.App, project string, now time.Time) error {
	if _, err := tx.DB().NewQuery("DELETE FROM land_rules WHERE project = {:p}").Bind(dbx.Params{"p": project}).Execute(); err != nil {
		return err
	}
	if err := landRuleMoved(tx, project, now); err != nil {
		return err
	}
	return teamsStep(tx, now)
}

// landRuleMoved closes the landings that were asked for under the rule before, and
// wakes who asked.
func landRuleMoved(tx core.App, project string, now time.Time) error {
	_, err := approvalsClose(tx, "items.project = {:p} AND json_extract(items.data, '$.act') IN ('land','revert')", dbx.Params{"p": project}, "How the project is checked changed after this was asked. Ask again if it is still right.", now)
	return err
}

// branchPush puts the accepted commit of a person's work at GitHub: it was made
// on the hive's computer, and theirs does not have it.
func branchPush(tx core.App, t *team, w *core.Record, now time.Time) error {
	r, err := itemNew(tx, itemAsk)
	if err != nil {
		return err
	}
	r.Id = core.GenerateDefaultRandomId() // the command names it
	r.Set("place", approvalPlace)
	r.Set("from_person", t.Owner)
	r.Set("project", t.Project)
	r.Set("title", omniTruncateRunes("Accepted commit to GitHub: "+boardTitle(t.task), 200))
	itemSetData(r, "act", actBranch, "team", t.Name, "device", t.Device, "parent", t.task.Id, "commit", itemDataString(w, "commit"), "branch", "megamind/"+t.task.Id)
	itemSetData(r, "digest", actDigest(tx, r))
	return actQueue(tx, t, r, now)
}

// branchReport tells the person where the commit is, or that it is not there.
func branchReport(tx core.App, r *core.Record, now time.Time) error {
	task, err := itemFindKind(tx, itemDataString(r, "parent"), itemAsk)
	if err != nil {
		return err
	}
	branch := itemDataString(r, "branch")
	if r.GetString("state") != stateDone {
		return workTell(tx, task, "has an accepted commit that did not reach GitHub, "+strconv.Quote(branch)+". It is only on the hive's computer.\n"+omniV8Trunc(itemResult(r), 1500), now)
	}
	itemSetData(task, "github_branch", branch, "github_commit", itemDataString(r, "commit"))
	if err := tx.Save(task); err != nil {
		return err
	}
	return workTell(tx, task, fmt.Sprintf("has its accepted commit %.12s at GitHub, on the branch %s.", itemDataString(r, "commit"), branch), now)
}
