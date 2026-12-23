package megamind

import (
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
// the desktop app or sent through their granted OAuth client (a personal agent),
// reach their sessions as their own: author_kind person, no agent label.
func omniWithLabelFields(app core.App, item, entry map[string]any, reader string) map[string]any {
	if item == nil || item["kind"] == "control" {
		return item
	}
	item["company"] = Tenant(app)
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
	if entry["kind"] == "request_update" {
		// An answer is written by whoever answered, never by the asker the
		// request names in from_owner_name.
		name = ""
		if owner, _ := entry["from_owner_id"].(string); owner != "" {
			if user, err := app.FindRecordById("users", owner); err == nil {
				name = omniOwnerName(user)
			}
		}
	}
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
