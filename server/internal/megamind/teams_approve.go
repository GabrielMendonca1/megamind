package megamind

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// What a team may not do by itself (merge, deploy, write to anyone outside) it
// asks for: a command, at a commit, and why. An approval is an ask with place
// "approval" and no recipient, so no session and no computer can answer it: only
// the person whose logins the command will use, signed in with a browser, and
// only by naming the digest of what they were shown. mm then runs exactly that,
// once (node/internal/engine/team_act.go).

const approvalPlace = "approval"

const (
	approvalLife    = 7 * 24 * time.Hour
	approvalPickUp  = 24 * time.Hour // the computer may be asleep when the person approves
	approvalRunning = time.Hour      // mm gives a command 30 minutes
	approvalDiffMax = 200 << 10
	approvalBody    = 2 << 20 // JSON writes a < or a control character as six
)

type approvalIn struct {
	Title   string `json:"title"`
	Why     string `json:"why"`
	Command string `json:"command"`
	Commit  string `json:"commit"`
	Base    string `json:"base"`
	Branch  string `json:"branch"`
	Files   string `json:"files"` // git diff --stat, for the person
	Diff    string `json:"diff"`
	Cut     bool   `json:"cut"`  // the diff was longer than what is here
	Seen    int    `json:"seen"` // of a worker: what it had read when it asked
}

// approvalDigest names what will run. The fields are JSON, so no two different
// approvals write the same bytes.
func approvalDigest(company, project, device, commit, command string) string {
	raw, _ := json.Marshal([]string{company, project, device, commit, command})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// hiddenRune is one a page does not show, or that reorders the text around it.
func hiddenRune(r rune) bool {
	return r != '\n' && r != '\t' && (unicode.IsControl(r) || r == utf8.RuneError || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector))
}

// approvalShown spells out what is hidden in the changes a person reads.
func approvalShown(s string) string {
	if !strings.ContainsFunc(s, hiddenRune) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if r != '\r' && r != utf8.RuneError && hiddenRune(r) { // files of Windows end their lines with \r
			fmt.Fprintf(&b, "[%U]", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func approvalAsk(tx core.App, run *core.Record, in approvalIn, now time.Time) (*core.Record, *omniFailure) {
	switch {
	case !omniArgTitle(in.Title):
		return nil, boardInvalid("title", "text, 1 to 200 characters")
	case !omniArgBody(in.Why):
		return nil, boardInvalid("why", "text, 1 to 8192 bytes")
	case strings.TrimSpace(in.Command) == "" || len(in.Command) > 8192 || !omniNoNUL(in.Command):
		return nil, boardInvalid("command", "a shell command, up to 8192 bytes")
	case strings.ContainsFunc(in.Command, hiddenRune):
		return nil, boardInvalid("command", "a command without invisible characters: a person approves what they see")
	case in.Commit != "" && !gitCommit.MatchString(in.Commit) || in.Base != "" && !gitCommit.MatchString(in.Base):
		return nil, omniFail("invalid_request")
	case len(in.Diff) > approvalDiffMax || len(in.Files) > 32<<10:
		return nil, omniFail("invalid_request")
	}
	if f := omniSecretScan([]any{in.Title, in.Why, in.Command}, nil); f != nil {
		return nil, f
	}
	t, err := teamFind(tx, teamOf(run))
	if err != nil || t == nil || t.Owner != run.GetString("from_person") || t.Project != run.GetString("project") {
		return nil, omniFail("conflict")
	}
	if f := cmp.Or(approvalHeld(tx, t.Project), approvalAccess(t)); f != nil {
		return nil, f
	}
	r, err := itemNew(tx, itemAsk)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	itemSetData(r, "commit", in.Commit)
	if f := workerReviewed(tx, t, r, in.Commit, in.Base); f != nil {
		return nil, f
	}
	itemSetData(run, "seen", in.Seen) // the run may have heard more since it asked
	if stale, err := workerStale(tx, run); err != nil {
		return nil, omniFail("upstream_unavailable")
	} else if stale {
		return nil, &omniFailure{Code: "conflict", Message: "The task was corrected. Read the correction first, then ask if it is still right."}
	}
	task, f := teamChild(tx, r, run)
	if f != nil {
		return nil, f
	}
	digest := approvalDigest(Tenant(tx), t.Project, t.Device, in.Commit, in.Command)
	open, err := teamChildren(tx, task.Id, true)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	for _, c := range open {
		if itemDataString(c, "digest") == digest {
			return c, nil // asked again: one question to the person
		}
	}
	r.Set("place", approvalPlace)
	r.Set("from_person", t.Owner)
	r.Set("project", t.Project)
	r.Set("title", in.Title)
	r.Set("body", in.Why)
	r.Set("state", stateOpen)
	r.Set("updated", now)
	r.Set("expires_at", now.Add(approvalLife))
	itemSetData(r, "team", t.Name, "command", in.Command, "commit", in.Commit, "base", in.Base, "branch", in.Branch, "files", in.Files, "diff", in.Diff, "cut", in.Cut,
		"digest", digest, "device", t.Device)
	if err := tx.Save(r); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	whose := "your approval"
	if approvalShared(t, r) {
		whose = "the approval of an owner of the company"
	}
	text := fmt.Sprintf("%s asks for %s: %s\n%s\nSee exactly what will run and decide: %s/companies/%s/teams", t.called(), whose, in.Title, omniV8Trunc(in.Why, 1000), BaseURL(tx), Tenant(tx))
	if err := approvalTell(tx, task, text, now); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return r, nil
}

// approvalTell says it where people look: in the thread of the task a person
// gave, which may be several teams up.
func approvalTell(tx core.App, task *core.Record, text string, now time.Time) error {
	for i := 0; i <= teamDepthMax; i++ {
		parent := itemDataString(task, "parent")
		if parent == "" {
			break
		}
		up, err := itemFindKind(tx, parent, itemAsk)
		if err != nil {
			break
		}
		task = up
	}
	if err := boardSystem(tx, task, text, now); err != nil {
		return err
	}
	return boardTell(tx, task, boardAuthor{}, text, now, task.GetString("from_session"))
}

// approvalAccess: a worker that only reads asks for nothing to be done, and one of
// the hive neither: what the hive wants done goes through hive_land, whose check
// runs in the box and not with the logins of the computer.
func approvalAccess(t *team) *omniFailure {
	if t.access == accessRead || t.task != nil && isHive(t.task) {
		return omniFailHint("forbidden", "Your work ends with your report. Name in it what should be done.")
	}
	return nil
}

// approvalReviewed reports whether another model accepted this very commit.
func approvalReviewed(app core.App, r *core.Record) string {
	commit := itemDataString(r, "commit")
	if commit == "" {
		return ""
	}
	rows, err := teamItems(app, "items.place = 'board' AND json_extract(items.data, '$.reviewed_commit') = {:c}", dbx.Params{"c": commit})
	if err != nil || len(rows) == 0 {
		return ""
	}
	return itemDataString(rows[0], "reviewed_by")
}

// approvalSeen names what a person sees of an approval: what will run, and if
// something from outside shaped it. Their yes is for that.
func approvalSeen(app core.App, r *core.Record) (digest string, outside bool, err error) {
	digest, outside = itemDataString(r, "digest"), isOutside(r)
	if isLanding(r) {
		outside, err = landingOutside(app, r)
	}
	if outside {
		sum := sha256.Sum256([]byte(digest + " outside"))
		digest = hex.EncodeToString(sum[:])
	}
	return digest, outside, err
}

// approvalDecide is the person's yes or no to one digest.
func approvalDecide(tx core.App, user *core.Record, id, digest string, yes bool, now time.Time) *omniFailure {
	r, err := itemFindKind(tx, id, itemAsk)
	if err != nil || r.GetString("place") != approvalPlace {
		if !memberIsOwner(tx, user) {
			return omniFail("forbidden") // says nothing of what there is
		}
		return omniLookupMiss(tx, "request", id)
	}
	t, err := teamFind(tx, teamOf(r))
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	owner := memberIsOwner(tx, user)
	// The command runs on that person's computer, with their logins. The hive's
	// computer is the company's: any owner decides what runs there.
	if shared := approvalShared(t, r); shared && (!owner || !boardSees(tx, r, user.Id)) {
		return &omniFailure{Code: "forbidden", Message: "Only an owner of the company decides what the hive's computer does."}
	} else if !shared && (r.GetString("from_person") != user.Id || !owner && (t == nil || t.task == nil || !boardWriter(tx, user.Id))) { // workers are of whoever started them
		return &omniFailure{Code: "forbidden", Message: "Only the owner whose computer runs this team decides."}
	}
	answered := func() error {
		_, err := tx.DB().NewQuery("UPDATE signals SET state = 'working', text = '', updated = {:now} WHERE task = {:t} AND state = 'waiting'").Bind(dbx.Params{"t": itemDataString(r, "parent"), "now": omniDate(now)}).Execute()
		return err
	}
	if !yes {
		// A landing can begin without a yes, so a no still counts until it pushes.
		landing := isLanding(r) && !itemTerminal(r.GetString("state")) && itemDataString(r, "phase") != phasePushing
		if r.GetString("state") != stateOpen && !landing {
			return &omniFailure{Code: "conflict", Message: "This was already decided."}
		}
		if err := errors.Join(answered(), approvalClose(tx, r, stateDeclined, "A person said no.", now)); err != nil {
			return omniFail("upstream_unavailable")
		}
		return teamsStepped(tx, now)
	}
	if r.GetString("state") != stateOpen || omniExpired(r, "expires_at") || t == nil || !t.Enabled || t.Owner != r.GetString("from_person") || t.Device != itemDataString(r, "device") {
		return &omniFailure{Code: "conflict", Message: "This can no longer be approved: it was decided, it expired, or the team changed."}
	}
	seen, outside, err := approvalSeen(tx, r)
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if digest != seen || itemDataString(r, "digest") != actDigest(tx, r) {
		return &omniFailure{Code: "conflict", Message: "This is not the version you saw. Look at it again."}
	}
	switch {
	case actOf(r) == actRule:
		if f := landRuleShown(r).check(); f != nil {
			return f
		}
		if err := errors.Join(answered(), landRuleAccept(tx, user, r, now)); err != nil {
			return omniFail("upstream_unavailable")
		}
		return teamsStepped(tx, now)
	case isLanding(r):
		if f := landHeld(tx, r); f != nil {
			return f
		}
		itemSetData(r, "approved_outside", outside)
	default:
		if f := cmp.Or(approvalHeld(tx, r.GetString("project")), workerReviewed(tx, t, r, itemDataString(r, "commit"), itemDataString(r, "base"))); f != nil {
			return f
		}
	}
	itemSetData(r, "approved_by", user.Id, "approved_name", omniOwnerName(user), "approved_at", omniDate(now))
	if isLanding(r) { // landingsStep gives it to mm when no other landing of the project runs
		r.Set("state", stateAccepted)
		r.Set("updated", now)
		if err := errors.Join(answered(), tx.Save(r)); err != nil {
			return omniFail("upstream_unavailable")
		}
		return teamsStepped(tx, now)
	}
	if err := actQueue(tx, t, r, now); err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

// approvalShared: it runs on the hive's computer.
func approvalShared(t *team, r *core.Record) bool {
	return isHive(r) || t != nil && (t.hive() || t.task != nil && (isHive(t.task) || itemDataString(t.task, "run_owner") != ""))
}

func approvalEnd(tx core.App, r *core.Record, state, result string, now time.Time) error {
	r.Set("state", state)
	r.Set("result", result)
	r.Set("updated", now)
	return tx.Save(r)
}

// approvalClose is approvalEnd that wakes the hive when it asked.
func approvalClose(tx core.App, r *core.Record, state, result string, now time.Time) error {
	if err := approvalEnd(tx, r, state, result, now); err != nil {
		return err
	}
	if isLanding(r) || actOf(r) == actRule {
		return hiveNudge(tx, itemDataString(r, "parent"))
	}
	return nil
}

// approvalReport is what mm says about an approved command: started, then how
// it ended.
func approvalReport(tx core.App, r *core.Record, in actIn, now time.Time) *omniFailure {
	state, exit, output := in.State, in.Exit, in.Output
	if state == "changes" && isLanding(r) {
		_, f := landingReport(tx, r, in, "", now)
		return f
	}
	if itemTerminal(r.GetString("state")) || r.GetString("state") == stateOpen {
		return &omniFailure{Code: "conflict", Message: "This approval is not running."}
	}
	if output = strings.ToValidUTF8(strings.ReplaceAll(output, "\x00", ""), "?"); omniSecretScan(output, nil) != nil {
		output = "[Withheld by Megamind: the output contains a credential.]"
	}
	output = omniV8Trunc(output, 6000)
	if isLanding(r) {
		if known, f := landingReport(tx, r, in, output, now); known {
			return f
		}
		return omniFail("invalid_request")
	}
	var err error
	switch state {
	case "started":
		if r.GetString("state") != stateAccepted {
			return &omniFailure{Code: "conflict", Message: "This already started."}
		}
		if t, err := teamFind(tx, teamOf(r)); err != nil {
			return omniFail("upstream_unavailable")
		} else if t != nil && t.task != nil && !workMay(tx, t.task) {
			return omniFail("forbidden")
		}
		r.Set("state", stateInProgress)
		r.Set("updated", now)
		err = tx.Save(r)
	case "done":
		err = approvalClose(tx, r, stateDone, "The command ran and ended well.\n"+output, now)
	case "failed":
		if exit < 0 && strings.HasPrefix(output, "It never ran: ") { // mm says so (team_act.go), not the command
			err = approvalClose(tx, r, stateFailed, output, now)
			break
		}
		err = approvalClose(tx, r, stateFailed, fmt.Sprintf("The command ran and ended with an error (exit status %d).\n%s", exit, output), now)
	case "unknown":
		err = approvalClose(tx, r, stateFailed, approvalUnknown, now)
	default:
		return omniFail("invalid_request")
	}
	if err == nil && actOf(r) == actBranch && itemTerminal(r.GetString("state")) {
		err = branchReport(tx, r, now)
	}
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	return teamsStepped(tx, now)
}

const approvalUnknown = "Nobody knows how this ended: the computer stopped in the middle of it. Look at the result before asking again."

// approvalsSweep closes what no computer will answer any more.
func approvalsSweep(tx core.App, now time.Time) error {
	rows, err := teamItems(tx, "items.place = 'approval' AND items.state IN ('open','accepted','in_progress')", dbx.Params{})
	if err != nil {
		return err
	}
	for _, r := range rows {
		state, result := "", ""
		switch r.GetString("state") {
		case stateOpen:
			if omniExpired(r, "expires_at") {
				state, result = stateExpired, "Nobody decided in 7 days."
			}
		case stateInProgress:
			if now.Sub(r.GetDateTime("updated").Time()) > approvalRunning && itemDataString(r, "phase") != phasePushing { // it is on main or not: mm looks
				state, result = stateFailed, approvalUnknown
				if isLanding(r) {
					result = "It did not land: the computer stopped before it pushed."
				}
			}
		case stateAccepted:
			if isLanding(r) && itemDataString(r, "cmd") == "" {
				continue // it waits for another landing
			}
			cmd, err := tx.FindRecordById(omniCommands, cmp.Or(itemDataString(r, "cmd"), itemDataString(r, "act"))) // act: before the hive
			switch {
			case err != nil || cmd.GetString("status") == "failed" || cmd.GetString("status") == "queued" && omniExpired(cmd, "expires_at"):
				state, result = stateFailed, "It was approved but never ran: the computer did not take it."
				if err == nil {
					if code := omniArgString(omniCommandJSON(cmd, "result"), "error_code"); code != "" {
						result += " (" + code + ")"
					}
				}
			case cmd.GetString("status") != "queued" && now.Sub(cmd.GetDateTime("created").Time()) > approvalPickUp:
				state, result = stateFailed, approvalUnknown
			}
		}
		if state != "" {
			if err := approvalClose(tx, r, state, result, now); err != nil {
				return err
			}
			if actOf(r) == actBranch {
				if err := branchReport(tx, r, now); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
