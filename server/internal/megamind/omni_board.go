package megamind

import (
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Project board (plan §8a): an append-only log per project that replaces the
// hand-kept board.md, with the same five kinds. claim and done are written by
// the hub from claim and task transitions; decision, blocker and note are
// posted by agents (task op=note) or people.

var omniBoardKinds = []string{"claim", "decision", "blocker", "done", "note"}

// omniEventsBus is the device event stream of this process (set by
// RegisterRoutes), used for overlap and board events.
var omniEventsBus *omniEvents

func omniBoardWrite(app core.App, s omniScope, project, task, kind, text, session, via string) (*core.Record, *omniFailure) {
	if f := omniV7Scan(map[string]any{"text": text, "task": task}, nil); f != nil {
		return nil, f
	}
	col, err := app.FindCollectionByNameOrId("mm_board")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	r := core.NewRecord(col)
	r.Set("project", project)
	r.Set("task", task)
	r.Set("kind", kind)
	r.Set("text", omniV8Trunc(text, 4000))
	r.Set("author_owner", s.user.Id)
	r.Set("author_name", omniOwnerName(s.user))
	r.Set("author_session", session)
	r.Set("via", via)
	r.Set("at", time.Now())
	if err := app.Save(r); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return r, nil
}

func omniBoardItem(app core.App, r *core.Record, now time.Time) map[string]any {
	item := map[string]any{"id": r.Id, "kind": r.GetString("kind"), "text": r.GetString("text"),
		"by": omniHandleOrName(app, r.GetString("author_owner"), r.GetString("author_name")), "at": omniV8Ago(r.GetDateTime("at").Time(), now)}
	if task := r.GetString("task"); task != "" {
		item["task"] = task
	}
	if via := r.GetString("via"); via == "hub" {
		item["via"] = via
	}
	return item
}

// omniBoardEntries is the newest page of one project's board.
func omniBoardEntries(app core.App, project string, limit int, now time.Time) []map[string]any {
	rs, err := app.FindRecordsByFilter("mm_board", "project = {:p}", "-at,-id", limit, 0, dbx.Params{"p": project})
	out := []map[string]any{}
	if err != nil {
		return out
	}
	for _, r := range rs {
		out = append(out, omniBoardItem(app, r, now))
	}
	return out
}

// ------------------------------------------------------------ task tool

func omniV8Task(s omniScope, a map[string]any) (any, *omniFailure) {
	op := omniArgString(a, "op")
	now := time.Now()
	session, f := omniCallerSession(s, a)
	if f != nil {
		return nil, f
	}
	agent, f := omniSession(s, session)
	if f != nil {
		return nil, f
	}
	project := omniArgString(a, "project_id")
	if project == "" && !omniImplicit(agent) {
		project = agent.GetString("project")
	}
	if project == "" {
		f := omniFailHint("invalid_request", "Add project_id (this client has no session project).")
		f.Field, f.Expected = "project_id", "project id (see projects)"
		return nil, f
	}
	if r, err := s.app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": project}); err != nil || !omniRoomVisible(r, s.user.Id) {
		return nil, omniV8ProjectMiss(s, project)
	}
	task := omniArgString(a, "task")
	need := func(field, expected, hint string) *omniFailure {
		f := omniFailHint("invalid_request", hint)
		f.Message = "Missing " + field + " for op " + op + "."
		f.Field, f.Expected = field, expected
		return f
	}
	switch op {
	case "board":
		limit := omniArgInt(a, "limit", 20)
		claims := omniClaimsOf(s.app, "project = {:v}", project, now, s.user.Id)
		out := map[string]any{"project": project, "board": omniBoardEntries(s.app, project, limit, now), "claims": claims}
		if overlaps := omniClaimOverlaps(claims); len(overlaps) > 0 {
			out["overlaps"] = overlaps
		}
		return out, nil
	case "claim":
		raw := omniArgStrings(a, "areas")
		if len(raw) == 0 {
			return nil, need("areas", "array of repo-relative paths, globs or path#symbol", `Add areas, e.g. ["server/auth/"].`)
		}
		areas := []string{}
		for _, area := range raw {
			areas = append(areas, omniNormArea(area))
		}
		mode := omniArgString(a, "mode")
		if mode == "" {
			mode = "exclusive"
		}
		takeover, _ := a["takeover"].(bool)
		return omniClaim(s, agent, project, omniArgString(a, "repo_key"), task, mode, areas, takeover)
	case "release":
		n := omniReleaseClaims(s, session, task, now)
		return map[string]any{"released": n}, nil
	case "note":
		kind, text := omniArgString(a, "kind"), omniArgString(a, "text")
		if kind == "" {
			kind = "note"
		}
		if text == "" {
			return nil, need("text", "text, 1 to 4000 characters", "Add text.")
		}
		r, f := omniBoardWrite(s.app, s, project, task, kind, text, session, omniBoardVia(s))
		if f != nil {
			return nil, f
		}
		omniBoardPublish(s, project)
		return map[string]any{"entry": omniBoardItem(s.app, r, now)}, nil
	case "done":
		text := omniArgString(a, "text")
		if text == "" && task == "" {
			return nil, need("text", "what was finished", "Add text (and task to release its claims).")
		}
		if text == "" {
			text = task + " done"
		}
		r, f := omniBoardWrite(s.app, s, project, task, "done", text, session, omniBoardVia(s))
		if f != nil {
			return nil, f
		}
		released := omniReleaseClaims(s, session, task, now)
		omniBoardPublish(s, project)
		return map[string]any{"entry": omniBoardItem(s.app, r, now), "released": released}, nil
	}
	return nil, omniFail("invalid_request")
}

func omniBoardVia(s omniScope) string {
	if s.device.GetString("source") == "oauth" {
		return "person"
	}
	return "agent"
}

// omniBoardPublish wakes the project's people on a board change; clients
// that do not know the event ignore it.
func omniBoardPublish(s omniScope, project string) {
	if omniEventsBus == nil {
		return
	}
	devices := []string{}
	rs, err := s.app.FindRecordsByFilter("mm_agents", "project = {:p} && closed = false && last_seen >= {:since}", "", 100, 0,
		dbx.Params{"p": project, "since": omniDate(time.Now().Add(-omniActiveWindow))})
	if err == nil {
		for _, r := range rs {
			devices = append(devices, r.GetString("device"))
		}
	}
	omniEventsBus.publish(devices, omniEvent{"board", project})
}
