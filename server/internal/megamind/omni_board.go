package megamind

import (
	"cmp"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Project board (plan §8a): an append-only log per project that replaces the
// hand-kept board.md, with the same five kinds. claim and done are written by
// the hub from claim and task transitions; decision, blocker and note are
// posted by agents (task op=note) or people.

// omniBoardWrite posts one entry (a note item) to a project's board.
func omniBoardWrite(app core.App, s omniScope, project, task, kind, text, session, via string) (*core.Record, *omniFailure) {
	if f := omniSecretScan(map[string]any{"text": text, "task": task}, nil); f != nil {
		return nil, f
	}
	r, err := itemNew(app, itemNote)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	r.Set("project", project)
	r.Set("title", task)
	r.Set("body", omniV8Trunc(text, 4000))
	r.Set("from_person", s.user.Id)
	r.Set("from_session", session)
	itemSetData(r, "note", kind, "from_name", omniOwnerName(s.user), "via", via)
	if err := app.Save(r); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	eventsWake(s.app)
	return r, nil
}

func omniBoardItem(app core.App, r *core.Record, now time.Time) map[string]any {
	item := map[string]any{"id": r.Id, "kind": itemDataString(r, "note"), "text": r.GetString("body"),
		"by": omniHandleOrName(app, r.GetString("from_person"), itemDataString(r, "from_name")), "at": omniV8Ago(r.GetDateTime("created").Time(), now)}
	if task := r.GetString("title"); task != "" {
		item["task"] = task
	}
	if via := itemDataString(r, "via"); via == "hub" {
		item["via"] = via
	}
	return item
}

// omniBoardEntries is the newest page of one project's board.
func omniBoardEntries(app core.App, project string, limit int, now time.Time) []map[string]any {
	rs, err := app.FindRecordsByFilter(omniItems, "kind = 'note' && project = {:p} && thread = ''", "-created,-id", limit, 0, dbx.Params{"p": project})
	out := []map[string]any{}
	if err != nil {
		return out
	}
	for _, r := range rs {
		out = append(out, omniBoardItem(app, r, now))
	}
	return out
}

// ------------------------------------------------------------ the tools

// omniProjectCaller is the calling session of a board tool and the project it
// is about: the one named, or the session's.
func omniProjectCaller(s omniScope, a map[string]any) (*core.Record, string, *omniFailure) {
	session, f := omniCallerSession(s)
	if f != nil {
		return nil, "", f
	}
	agent, f := omniSession(s, session)
	if f != nil {
		return nil, "", f
	}
	project := omniArgString(a, "project")
	if project == "" && !omniImplicit(agent) {
		project = agent.GetString("project")
	}
	if project == "" {
		f := omniFailHint("invalid_request", "Add project_id (this client has no session project).")
		f.Field, f.Expected = "project_id", "project id (see projects)"
		return nil, "", f
	}
	if r, err := s.app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": project}); err != nil || !omniRoomVisible(r, s.user.Id) {
		return nil, "", omniV8ProjectMiss(s, project)
	}
	return agent, project, nil
}

// omniProjectBoard is the notes and claims of one project.
func omniProjectBoard(s omniScope, a map[string]any) (map[string]any, *omniFailure) {
	_, project, f := omniProjectCaller(s, a)
	if f != nil {
		return nil, f
	}
	now := time.Now()
	claims := omniClaimsOf(s.app, "project = {:v}", project, now, s.user.Id)
	out := map[string]any{"project": project, "board": omniBoardEntries(s.app, project, omniArgInt(a, "limit", 20), now), "claims": claims}
	if overlaps := omniClaimOverlaps(claims); len(overlaps) > 0 {
		out["overlaps"] = overlaps
	}
	return out, nil
}

func omniToolClaim(s omniScope, a map[string]any) (any, *omniFailure) {
	agent, project, f := omniProjectCaller(s, a)
	if f != nil {
		return nil, f
	}
	areas := []string{}
	for _, area := range omniArgStrings(a, "areas") {
		areas = append(areas, omniNormArea(area))
	}
	return omniClaim(s, agent, project, omniArgString(a, "repo_key"), omniArgString(a, "task"), cmp.Or(omniArgString(a, "mode"), "exclusive"), areas, a["takeover"] == true)
}

// omniToolRelease ends the claims of a task; done also says so on the board.
func omniToolRelease(s omniScope, a map[string]any) (any, *omniFailure) {
	agent, project, f := omniProjectCaller(s, a)
	if f != nil {
		return nil, f
	}
	now, session, task := time.Now(), agent.GetString("session_id"), omniArgString(a, "task")
	if a["done"] != true {
		return map[string]any{"released": omniReleaseClaims(s, session, task, now)}, nil
	}
	r, f := omniBoardWrite(s.app, s, project, task, "done", cmp.Or(omniArgString(a, "note"), task+" done"), session, omniBoardVia(s))
	if f != nil {
		return nil, f
	}
	released := omniReleaseClaims(s, session, task, now)
	boardChanged(s.app, r)
	return map[string]any{"entry": omniBoardItem(s.app, r, now), "released": released}, nil
}

func omniToolNote(s omniScope, a map[string]any) (any, *omniFailure) {
	agent, project, f := omniProjectCaller(s, a)
	if f != nil {
		return nil, f
	}
	r, f := omniBoardWrite(s.app, s, project, omniArgString(a, "task"), omniArgString(a, "kind"), omniArgString(a, "text"), agent.GetString("session_id"), omniBoardVia(s))
	if f != nil {
		return nil, f
	}
	boardChanged(s.app, r)
	return map[string]any{"entry": omniBoardItem(s.app, r, time.Now())}, nil
}

func omniBoardVia(s omniScope) string {
	if s.device.GetString("source") == "oauth" {
		return "person"
	}
	return "agent"
}
