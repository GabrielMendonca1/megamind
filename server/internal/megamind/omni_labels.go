package megamind

import (
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// omniWithLabelFields adds the flat fields a client builds an item's label
// from, for every kind delivered by read: who sent it (author_kind person,
// agent or system; the person's name; the agent's label and session), the
// company, project_id, kind, and for requests the title and reply_awaited.
// The client prints only these; a field the hub cannot tell is omitted.
//
// reader is the person whose session reads the item. Their own words, typed in
// the desktop app or sent through their granted OAuth client (Claude Duet),
// reach their sessions as their own: author_kind person, no agent label.
func omniWithLabelFields(app core.App, item, entry map[string]any, reader string) map[string]any {
	if item == nil || item["kind"] == "control" {
		return item
	}
	item["company"] = Tenant()
	from, _ := item["from"].(map[string]any)
	kind := omniArgString(from, "kind")
	session := omniArgString(from, "session_id")
	label := omniArgString(from, "label")
	authorKind := "agent"
	switch kind {
	case "human", "person":
		authorKind = "person"
	case "system":
		authorKind = "system"
	}
	name := omniArgString(entry, "from_owner_name")
	if name == "" && authorKind == "person" {
		name = omniArgString(from, "label")
		label = ""
	}
	if session != "" {
		if agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session}); err == nil {
			if omniChatIsDesktop(agent) {
				// Typed by the person in the desktop app.
				authorKind, label = "person", ""
			}
			if reader != "" && agent.GetString("owner") == reader && omniOwnerVoice(app, agent) {
				authorKind, label = "person", ""
				delete(item, "from_label")
				if from != nil {
					copied := make(map[string]any, len(from))
					for k, v := range from {
						copied[k] = v
					}
					delete(copied, "label")
					copied["kind"] = "person"
					item["from"] = copied
				}
			}
			if name == "" {
				if owner, err := app.FindRecordById("users", agent.GetString("owner")); err == nil {
					name = omniOwnerName(owner)
				}
			}
		}
	}
	if name == "" {
		name = omniArgString(from, "handle")
	}
	item["author_kind"] = authorKind
	if name != "" {
		item["author_name"] = name
	}
	if authorKind == "agent" && label != "" {
		item["author_label"] = label
	}
	if session != "" && authorKind != "system" {
		item["author_session"] = session
	}
	project := omniArgString(item, "project")
	if project == "" {
		project = omniArgString(entry, "project_id")
	}
	if project == "" {
		project = omniArgString(from, "project_id")
	}
	if !omniUnscopedProject(project) {
		item["project_id"] = project
	}
	if ask, ok := item["ask"].(map[string]any); ok {
		if title := omniArgString(ask, "title"); title != "" {
			item["title"] = title
		}
		if item["kind"] == "ask" {
			status := omniArgString(ask, "status")
			item["reply_awaited"] = status == "" || status == "sent" || status == "accepted" || status == "in_progress"
		}
	}
	if item["kind"] == "task" {
		if task, ok := item["task"].(map[string]any); ok {
			if title := omniArgString(task, "title"); title != "" {
				item["title"] = title
			}
		}
	}
	return item
}

// omniHeldForProjects lists, for the person who owns a session, the items
// addressed to that person about a project in which none of their sessions
// is live. They stay held in the person's inbox until a session opens in
// that project; read returns them under "held" so every other session can
// show the person a one-line notice without putting them in its context.
func omniHeldForProjects(app core.App, owner string, now time.Time) []map[string]any {
	if owner == "" {
		return nil
	}
	p := dbx.Params{"person_owner": owner}
	omniPersonPresenceParams(p, now)
	noSession := func(row string) string {
		return omniOwnerKnowsProjectSQL(row, "{:person_owner}") + " AND NOT EXISTS (SELECT 1 FROM mm_agents a WHERE a.owner = {:person_owner} AND " + omniPersonLive + " AND a.project = " + row + ".project)"
	}
	var rows []struct {
		Kind    string `db:"kind"`
		ID      string `db:"id"`
		Project string `db:"project"`
		Title   string `db:"title"`
		From    string `db:"from_name"`
	}
	err := app.DB().NewQuery(`SELECT * FROM (
 SELECT 'request' AS kind, r.id AS id, r.project AS project, r.title AS title, r.from_owner_name AS from_name, r.created AS created FROM mm_requests r
  WHERE r.to_kind = 'actor' AND r.to_value = {:person_owner} AND r.acked_at = '' AND r.board_state = '' AND r.status IN ('sent','accepted')
  AND r.project NOT IN ('', 'unscoped') AND r.created > {:person_hold_cutoff} AND ` + noSession("r") + `
 UNION ALL
 SELECT 'message', m.id, m.project, '', m.from_owner_name, m.created FROM mm_messages m
  WHERE m.to_kind = 'actor' AND m.to_value = {:person_owner} AND m.acked_at = '' AND ` + omniUnthreadedDirectSQL("m") + `
  AND m.project NOT IN ('', 'unscoped') AND m.created > {:person_hold_cutoff} AND ` + noSession("m") + `
) ORDER BY created DESC LIMIT 5`).Bind(p).All(&rows)
	if err != nil {
		app.Logger().Warn("omni held notices failed", "error", err)
		return nil
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		item := map[string]any{"kind": r.Kind, "id": r.ID, "project_id": r.Project, "company": Tenant()}
		if r.Title != "" {
			item["title"] = r.Title
		}
		if r.From != "" {
			item["author_name"] = r.From
		}
		out = append(out, item)
	}
	return out
}

// omniWriteCarriesSecret is the server-side secret check every client gets
// (Pi, Claude Code, Codex, Gemini, a connector): any write tool whose
// arguments carry a credential is refused before it runs, whatever the
// client scanned or not. Delivery receipts (read cursors, acknowledge) carry
// only hub-issued values and are not scanned.
func omniWriteCarriesSecret(name string, args map[string]any) bool {
	switch name {
	case "read", "acknowledge", "attachment_upload":
		return false
	}
	return omniV7SecretValue(args)
}
