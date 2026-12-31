package megamind

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

// The ways into the company board (company_board.go): the routes of the App
// and the MCP tools of agents.

func registerCompanyBoard(app core.App, g *router.RouterGroup[*core.RequestEvent]) {
	g.GET("/board", boardListRoute)
	g.GET("/board/{id}", boardThreadRoute)
	g.PUT("/board/offers", boardOffersRoute)
	boardBind(app)
}

const (
	boardLimit    = 20
	boardLimitMax = 50
)

// GET /board?project=&state=open|taken|done|note&limit=&cursor=
func boardListRoute(e *core.RequestEvent) error {
	user, _, f := omniPrincipal(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	q := e.Request.URL.Query()
	limit := boardLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return omniWriteError(e, boardInvalid("limit", "1 to 50"))
		}
		limit = min(n, boardLimitMax)
	}
	project := q.Get("project")
	if project != "" {
		if _, f := omniVisibleProject(e.App, user, project); f != nil {
			return omniWriteError(e, f)
		}
	}
	items, next, err := boardList(e.App, user.Id, project, q.Get("state"), q.Get("cursor"), limit)
	if err != nil {
		return omniDBError(e, err)
	}
	var cursor any
	if next != "" {
		cursor = next
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items, "next_cursor": cursor})
}

// GET /board/{id}: one post and its thread.
func boardThreadRoute(e *core.RequestEvent) error {
	user, _, f := omniPrincipal(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	post, f := boardFind(e.App, e.Request.PathValue("id"), user.Id)
	if f != nil {
		return omniWriteError(e, f)
	}
	out, err := boardThread(e.App, post, user.Id)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(http.StatusOK, out)
}

// boardSendRoute is POST /send to "board": JSON, or the args of an upload with
// its files. Without session_id the person wrote it.
func boardSendRoute(e *core.RequestEvent, user, device *core.Record, raw []byte, files []*omniChatAttachment) error {
	var in boardInput
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
		return omniError(e, "invalid_request")
	}
	if in.team = teamAddress(e.App, in.To); in.team == "" && !boardAddress(in.To) {
		return omniError(e, "invalid_request")
	}
	in.Ask = in.Ask || in.team != ""
	if in.Body == "" {
		in.Body = omniChatPlaceholderBody(omniChatAttachmentNames(files))
	}
	if f := omniSecretScan(nil, files); f != nil {
		return omniWriteError(e, f)
	}
	var out map[string]any
	err := e.App.RunInTransaction(func(tx core.App) error {
		f := checkDeviceWrite(tx, user, device)
		if f != nil {
			return f
		}
		who := boardAuthor{user: user, device: device}
		if in.SessionID != "" {
			if who.agent, f = omniSession(omniScope{app: tx, user: user, device: device}, in.SessionID); f != nil {
				return f
			}
		}
		entry, post, replayed, f := boardSubmit(tx, who, in, files)
		if f != nil {
			return f
		}
		view, err := boardThread(tx, post, user.Id)
		if err != nil {
			return err
		}
		out = map[string]any{"id": entry.Id, "post": view["post"], "replayed": replayed}
		return nil
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(http.StatusOK, out)
}

// boardPersonUpdate is POST /me/requests/{id}/reply on a board task. Anybody
// who may write takes or ends an open one; a taken one is ended by its
// taker's person or by the poster, and only the poster cancels.
func boardPersonUpdate(tx core.App, r *core.Record, status, result string, user, device *core.Record) *omniFailure {
	now := time.Now()
	if !boardWriter(tx, user.Id) {
		return omniFail("forbidden")
	}
	if !boardSees(tx, r, user.Id) {
		return boardMiss(tx, r.Id)
	}
	who := boardAuthor{user: user, device: device}
	poster := r.GetString("from_person") == user.Id
	switch status {
	case "accepted", "in_progress":
		_, f := boardTake(tx, r.Id, who, status, now)
		return f
	case "cancelled":
		if !poster {
			return &omniFailure{Code: "forbidden", Message: "Only who posted a task cancels it."}
		}
		if result != "" {
			return boardInvalid("result", "none: a cancelled task has no result")
		}
		return boardEndedByPerson(tx, r, who, stateCancelled, "", now)
	case "done", "failed":
		if isWorkTask(r) {
			return workTaskFailure()
		}
		if isTeamTask(r) {
			return teamTaskFailure(r)
		}
		fresh, err := boardFresh(tx, r, now)
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		if boardTaken(fresh) && !poster && itemDataString(fresh, "taken_by") != user.Id {
			return boardTakenFailure(tx, fresh, user.Id)
		}
		return boardEndedByPerson(tx, fresh, who, status, result, now)
	}
	return boardNotAsked()
}

// boardEndedByPerson is boardEnd by somebody who is not the team it was for.
func boardEndedByPerson(tx core.App, r *core.Record, who boardAuthor, state, result string, now time.Time) *omniFailure {
	if f := boardEnd(tx, r, who, state, result, now); f != nil {
		return f
	}
	if err := hiveEnded(tx, r, who, now); err != nil {
		return omniFail("upstream_unavailable")
	}
	if !isTeamTask(r) && !isWorkTask(r) {
		return nil
	}
	if isWorkTask(r) && isHive(r) {
		if err := hiveStopped(tx, r, omniOwnerName(who.user), now); err != nil {
			return omniFail("upstream_unavailable")
		}
	}
	if err := teamEnded(tx, r, now); err != nil {
		return omniFail("upstream_unavailable")
	}
	return nil
}

func boardNotAsked() *omniFailure {
	return omniFailHint("invalid_request", "A board task is for whoever takes it: leave it, or take it with accepted.")
}

// --- MCP ---

// boardAddress reports the address of the board.
func boardAddress(to string) bool { return strings.EqualFold(strings.TrimSpace(to), boardPlace) }

// boardAgent is the calling session as an author.
func boardAgent(s omniScope) (boardAuthor, *omniFailure) {
	session := must(omniCallerSession(s))
	agent, f := omniSession(s, session)
	return boardAuthor{user: s.user, device: s.device, agent: agent}, f
}

// boardReplyTo is the post a reply_to of the tools leads to: a post, an entry
// of its thread, or what the hub told the session about it.
func boardReplyTo(app core.App, id string) string {
	r, err := itemFind(app, id)
	if err != nil {
		return ""
	}
	if r.GetString("place") == boardPlace && boardIs(r) {
		return r.Id
	}
	if itemDataBool(r, "board") {
		return r.GetString("reply_to")
	}
	return ""
}

// boardToolSend is send_message (and delegate_task, with title) to the board.
func boardToolSend(s omniScope, a map[string]any, title string, ask bool) (*core.Record, *core.Record, bool, *omniFailure) {
	if a["attachments"] != nil || a["attachment_ids"] != nil {
		return nil, nil, false, omniFailHint("invalid_request", "Files go to the board from the App.")
	}
	who := must(boardAgent(s))
	in := boardInput{To: omniArgString(a, "to"), Body: omniArgString(a, "body"), Title: title, Ask: ask, Project: omniArgString(a, "project"),
		ReplyTo: omniArgString(a, "reply_to"), RequestID: s.callID("board", a), team: teamAddress(s.app, omniArgString(a, "to"))}
	in.Ask = in.Ask || in.team != "" && in.ReplyTo == ""
	return boardSubmit(s.app, who, in, nil)
}

func boardToolMessage(s omniScope, a map[string]any) (any, *omniFailure) {
	in := sendInputOf(a)
	if post := boardReplyTo(s.app, omniArgString(a, "reply_to")); post != "" {
		a = maps.Clone(a)
		a["reply_to"] = post
	}
	entry, post, replayed, f := boardToolSend(s, a, in.title, in.ask)
	if f != nil {
		return nil, f
	}
	out := map[string]any{"id": entry.Id, "to": map[string]any{"kind": "board", "label": boardPlace}, "post": post.Id,
		"woke": []map[string]any{}, "held": false, "delivery": map[string]any{"state": "posted"}, "replayed": replayed}
	if entry.GetString("kind") == itemAsk {
		out["kind"] = "request"
	}
	if to := itemDataString(entry, "to"); to != "" {
		out["to"] = map[string]any{"kind": "worker", "id": to, "label": itemDataString(entry, "to_title")}
	}
	return out, nil
}

func boardToolDelegate(s omniScope, a map[string]any) (any, *omniFailure) {
	_, post, _, f := boardToolSend(s, a, omniArgString(a, "title"), true)
	if f != nil {
		return nil, f
	}
	return omniV8RequestState(s.app, post, s.user.Id), nil
}

// boardToolUpdate is reply_request on a board task. A session takes a task
// first and then reports it: that is how a late answer of one that lost the
// task is told from the answer of the one that has it.
func boardToolUpdate(s omniScope, agent *core.Record, id, status, result string) (any, *omniFailure) {
	who, now := boardAuthor{user: s.user, device: s.device, agent: agent}, time.Now()
	r := must(boardFind(s.app, id, s.user.Id))
	if agent.GetBool("hidden") || !boardWriter(s.app, s.user.Id) {
		return nil, omniFail("forbidden")
	}
	switch status {
	case "accepted", "in_progress":
		r = must(boardTake(s.app, r.Id, who, status, now))
		out := must(boardThread(s.app, r, s.user.Id))
		// What others learned about the project saves the taker the same way.
		if project := r.GetString("project"); project != "" {
			notes, _, err := boardList(s.app, s.user.Id, project, "note", "", 5)
			if err != nil {
				return nil, omniFail("upstream_unavailable")
			}
			out["notes"] = boardBrief(notes)
		}
		maps.Copy(out, omniRequestItem(s.app, r, s.user.Id))
		return out, nil
	case "cancelled":
		if r.GetString("from_person") != s.user.Id {
			return nil, &omniFailure{Code: "forbidden", Message: "Only who posted a task cancels it."}
		}
	case "done", "failed":
		if strings.TrimSpace(result) == "" {
			return nil, boardInvalid("result", "what came out, with its evidence (a PR, a commit, a file)")
		}
		if isWorkTask(r) {
			return nil, workTaskFailure()
		}
		if isTeamTask(r) {
			return nil, teamTaskFailure(r)
		}
		if !itemTerminal(r.GetString("state")) && r.GetString("assignee") != who.session() {
			if boardTaken(r) {
				return nil, boardTakenFailure(s.app, r, s.user.Id)
			}
			return nil, &omniFailure{Code: "conflict", Message: "This session does not have the task (it opens again when its taker is gone for 10 minutes).",
				Hint: "Take it with reply_request accepted, then send the result."}
		}
	default:
		return nil, boardNotAsked()
	}
	check(boardEndedByPerson(s.app, r, who, status, result, now))
	return omniRequestItem(s.app, r, s.user.Id), nil
}

// boardBrief cuts the texts of a list; post reads one whole.
func boardBrief(items []map[string]any) []map[string]any {
	for _, item := range items {
		for _, k := range []string{"body", "result"} {
			if text, ok := item[k].(string); ok {
				item[k] = omniV8Trunc(text, 500)
			}
		}
	}
	return items
}

// boardToolRead is read_board: one thread (post), a project's board, or the
// company's.
func boardToolRead(s omniScope, a map[string]any) (any, *omniFailure) {
	session, _ := omniCallerSession(s)
	sight := must(teamSees(s.app, session, s.user.Id))
	if id := omniArgString(a, "post"); id != "" {
		post := must(boardFind(s.app, id, sight.viewer))
		if !sight.sees(post.GetString("project")) {
			return nil, boardMiss(s.app, id)
		}
		if sight.clean && isOutside(post) {
			return nil, &omniFailure{Code: "forbidden", Message: "This began with something from outside. What you do lands without a person, so you do not read it."}
		}
		out := must(boardThreadFor(s.app, post, sight.viewer, sight.run))
		if run := sight.run; run != nil && itemDataString(run, "work") == post.Id {
			out["workers"] = must(workersNow(s.app, post, itemDataString(run, "task"), false, time.Now()))
		}
		return out, nil
	}
	project := omniArgString(a, "project")
	if !sight.sees(project) {
		return nil, omniLookupMiss(s.app, "project", project)
	}
	limit := min(omniArgInt(a, "limit", boardLimit), boardLimitMax)
	out := map[string]any{}
	if project != "" {
		out = must(omniProjectBoard(s, a))
		if notes, ok := out["board"].([]map[string]any); ok && sight.clean {
			out["board"] = slices.DeleteFunc(notes, func(note map[string]any) bool { return note["outside"] == true })
			delete(out, "overlaps") // from all claims
			out["claims"] = slices.DeleteFunc(must(boardClaims(s, sight, time.Now())), func(claim map[string]any) bool { return claim["project"] != project })
		}
	} else {
		out["claims"] = must(boardClaims(s, sight, time.Now()))
		if teams := must(teamsBrief(s.app, "", sight)); len(teams) > 0 {
			out["teams"] = teams
		}
	}
	for key, state := range map[string]string{"open": "open", "taken": "taken", "notes": "note"} {
		if project != "" && state == "note" {
			continue
		}
		items, next, err := boardList(s.app, sight.viewer, project, state, "", limit)
		if err != nil {
			var f *omniFailure
			if errors.As(err, &f) {
				return nil, f
			}
			return nil, omniFail("upstream_unavailable")
		}
		items = slices.DeleteFunc(items, func(item map[string]any) bool {
			p, _ := item["project"].(string)
			return !sight.sees(p) || sight.clean && item["outside"] == true
		})
		out[key] = boardBrief(items)
		if next != "" && state != "note" {
			out["more_"+key] = true
		}
	}
	return out, nil
}

// boardClaims are the area claims of every project the caller sees.
func boardClaims(s omniScope, sight teamSight, now time.Time) ([]map[string]any, error) {
	rows := must(omniLiveClaims(s.app, "id != ''", dbx.Params{}, now))
	rows = slices.DeleteFunc(rows, func(row omniClaimRow) bool {
		return !sight.sees(row.record.GetString("project")) || sight.clean && isOutside(row.record)
	})
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		item := omniClaimItem(s.app, row, now, s.user.Id)
		item["project"] = row.record.GetString("project")
		out = append(out, item)
	}
	return out, nil
}
